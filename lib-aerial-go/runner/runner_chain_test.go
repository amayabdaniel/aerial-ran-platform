package runner

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/amayabdaniel/aerial-ran-platform/lib-aerial-go/bodylimit"
	"github.com/amayabdaniel/aerial-ran-platform/lib-aerial-go/secure"
	"github.com/amayabdaniel/aerial-ran-platform/lib-aerial-go/timeout"
)

// These tests drive the real chain Run installs. A unit test of each middleware
// proves the middleware works; it cannot prove the middleware is in the chain,
// which is the defect this change fixes — `secure` and `timeout` were documented
// as part of the chain and did not exist anywhere in the repo.

// Header assertions below read rec.Result().Header — the snapshot the client
// would receive — rather than rec.Header(), which is the recorder's live map and
// would be satisfied by a middleware that set its headers too late to matter.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func passthroughAuth(next http.Handler) http.Handler { return next }

func TestChain_SecureHeadersReachAnOrdinaryResponse(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := Handler(quietLogger(), "svc-test", "*", passthroughAuth, mux)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Result().Header.Get("X-Content-Type-Options"); got != secure.ContentTypeOptions {
		t.Errorf("X-Content-Type-Options = %q: secure is not in the chain", got)
	}
	if got := rec.Result().Header.Get("Content-Security-Policy"); got != secure.ContentSecurityPolicy {
		t.Errorf("Content-Security-Policy = %q", got)
	}
}

// The ordering claim in Handler's doc comment, as a behaviour: secure sits above
// recover's write, so a panicked request still carries the headers. If secure
// were placed below the handler's own middleware, the 500 would go out bare.
func TestChain_SecureHeadersReachARecoveredPanic(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/boom", func(http.ResponseWriter, *http.Request) {
		panic("handler exploded")
	})
	h := Handler(quietLogger(), "svc-test", "*", passthroughAuth, mux)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/boom", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 from the recover middleware", rec.Code)
	}
	// NOT X-Content-Type-Options: net/http's own http.Error sets that header
	// itself, so asserting on it here passed with the secure middleware removed
	// from the chain entirely — a green test measuring the standard library.
	// X-Frame-Options and the CSP have no other source.
	if got := rec.Result().Header.Get("X-Frame-Options"); got != secure.FrameOptions {
		t.Errorf("a recovered 500 went out without X-Frame-Options (%q)", got)
	}
	if got := rec.Result().Header.Get("Content-Security-Policy"); got != secure.ContentSecurityPolicy {
		t.Errorf("a recovered 500 went out without a CSP (%q)", got)
	}
	// The panic response must also speak the platform's error envelope: it is the
	// response a client is most likely to meet and least likely to have a special
	// parser for.
	if ct := rec.Result().Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("recovered 500 Content-Type = %q, want application/json", ct)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"code"`) || !strings.Contains(body, `"message"`) {
		t.Errorf("recovered 500 body = %q, want the {code,message} envelope respond.Error writes", body)
	}
}

// A panic from under the timeout middleware starts on a different goroutine. If
// it did not reach recover, this test would crash the whole test binary rather
// than fail — which is itself the signal.
func TestChain_PanicUnderTheTimeoutMiddlewareStillReachesRecover(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/boom", func(http.ResponseWriter, *http.Request) {
		panic("deep explosion")
	})
	h := HandlerWithTimeout(quietLogger(), "svc-test", "*", passthroughAuth, time.Second, nil, mux)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/boom", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}

func TestChain_SlowHandlerGets504WithSecurityHeaders(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/slow", func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	})
	h := HandlerWithTimeout(quietLogger(), "svc-test", "*", passthroughAuth, 20*time.Millisecond, nil, mux)

	// Served on another goroutine with a bound: with no timeout middleware in the
	// chain this request never returns, and a test that hangs reports a package
	// timeout panic instead of naming the middleware that went missing.
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/slow", nil))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the request never returned: nothing in the chain is bounding it")
	}

	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504: timeout is not in the chain", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "deadline_exceeded") {
		t.Errorf("504 body = %q", rec.Body.String())
	}
	// The headers were written to the real ResponseWriter above the timeout's
	// buffer, so dropping the handler's response must not drop them.
	if got := rec.Result().Header.Get("X-Frame-Options"); got != secure.FrameOptions {
		t.Errorf("the 504 went out without security headers (%q)", got)
	}
}

// The pre-existing guarantee, re-asserted here because this change reordered the
// chain around it: auth → bodyLimit still ends at a 413 for an oversized body.
func TestChain_BodyLimitStillEnforced(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/big", func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	h := Handler(quietLogger(), "svc-test", "*", passthroughAuth, mux)

	rec := httptest.NewRecorder()
	body := strings.NewReader(strings.Repeat("a", int(bodylimit.DefaultMaxBytes)+1<<10))
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/big", body))

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
}

func TestChain_ExemptPathIsNotBounded(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/messages/stream", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Context().Deadline(); ok {
			t.Error("an exempt route got a deadline")
		}
		w.WriteHeader(http.StatusOK)
	})
	h := HandlerWithTimeout(quietLogger(), "svc-test", "*", passthroughAuth,
		time.Second, timeout.ExactPaths("/v1/messages/stream"), mux)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/messages/stream", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
}

// Handler delegates to HandlerWithTimeout so there is one chain. If it stopped
// doing so, Handler could lose a middleware while every test above (which mostly
// uses Handler) kept passing against the other one.
func TestChain_HandlerUsesTheDefaultBudget(t *testing.T) {
	var seen time.Duration
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/x", func(w http.ResponseWriter, r *http.Request) {
		if dl, ok := r.Context().Deadline(); ok {
			seen = time.Until(dl)
		}
		w.WriteHeader(http.StatusOK)
	})
	h := Handler(quietLogger(), "svc-test", "*", passthroughAuth, mux)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/x", nil))

	if seen == 0 {
		t.Fatal("Handler set no deadline: it is not the same chain as HandlerWithTimeout")
	}
	if seen > timeout.Default || seen < timeout.Default-time.Second {
		t.Errorf("deadline ≈ %v, want ≈ %v", seen, timeout.Default)
	}
}
