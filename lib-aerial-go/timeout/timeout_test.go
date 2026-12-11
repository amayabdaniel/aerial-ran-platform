package timeout

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMiddlewarePassesAFastHandlerThrough(t *testing.T) {
	h := Middleware(time.Second, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Handler", "yes")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"1"}`))
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/x", nil))

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
	if rec.Body.String() != `{"id":"1"}` {
		t.Errorf("body = %q, want the handler's body", rec.Body.String())
	}
	if rec.Header().Get("X-Handler") != "yes" {
		t.Error("the handler's own headers were dropped on the success path")
	}
}

// The half that makes the documented timeout true for code that ignores ctx.
func TestMiddlewareAnswers504WhenTheHandlerIgnoresTheDeadline(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	h := Middleware(20*time.Millisecond, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release // deliberately ignores r.Context()
		w.WriteHeader(http.StatusOK)
	}))
	// Bounded on another goroutine: if the middleware stops answering on expiry
	// this request blocks forever, and a hang is a package-level timeout panic
	// rather than a failure that names the defect.
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/slow", nil))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the middleware never answered: the deadline is not being enforced")
	}

	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "deadline_exceeded") {
		t.Errorf("body = %q, want the service's JSON error shape", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("Content-Type = %q on the 504", ct)
	}
}

// The race a buffering timeout exists to prevent: the handler goroutine is still
// alive after the 504 and will eventually write. Those writes must be dropped,
// not appended to a response that has already been sent.
func TestMiddlewareDropsAHandlerWriteThatLandsAfterTheTimeout(t *testing.T) {
	var wrote sync.WaitGroup
	wrote.Add(1)
	started := make(chan struct{})

	h := Middleware(10*time.Millisecond, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		defer wrote.Done()
		close(started)
		time.Sleep(80 * time.Millisecond)
		w.Header().Set("X-Too-Late", "yes")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("late body"))
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/slow", nil))
	<-started
	wrote.Wait() // let the late write actually happen

	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "late body") {
		t.Errorf("the late write was appended to the timed-out response: %q", rec.Body.String())
	}
	if rec.Header().Get("X-Too-Late") != "" {
		t.Error("the late handler's header reached the client")
	}
}

// Mechanism 1: a handler that honours ctx unwinds on its own, and respond.DBError
// already maps DeadlineExceeded to 504 — so this is the path most real handlers
// take, and it must actually carry a deadline.
func TestMiddlewarePutsADeadlineOnTheRequestContext(t *testing.T) {
	var (
		hadDeadline bool
		within      bool
	)
	h := Middleware(50*time.Millisecond, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dl, ok := r.Context().Deadline()
		hadDeadline = ok
		within = ok && time.Until(dl) <= 50*time.Millisecond
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/x", nil))

	if !hadDeadline {
		t.Fatal("the request context carries no deadline: a ctx-respecting handler would never unwind")
	}
	if !within {
		t.Error("the deadline is further out than the configured budget")
	}
}

// An exempt route must reach the handler with the ORIGINAL ResponseWriter, or a
// WebSocket upgrade (which needs http.Hijacker) fails.
func TestMiddlewareExemptRouteGetsTheRealResponseWriter(t *testing.T) {
	var gotHijacker bool
	h := Middleware(time.Millisecond, ExactPaths("/v1/messages/stream"))(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, gotHijacker = w.(http.Hijacker)
			w.WriteHeader(http.StatusSwitchingProtocols)
		}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(hijackable{rec}, httptest.NewRequest(http.MethodGet, "/v1/messages/stream", nil))

	if !gotHijacker {
		t.Fatal("an exempt route was wrapped: the upgrade would fail")
	}
	if rec.Code != http.StatusSwitchingProtocols {
		t.Errorf("status = %d, want 101", rec.Code)
	}
}

// And the complement: a bounded route is wrapped, which is what makes the 504
// possible. Asserted so the exemption cannot quietly become unconditional.
func TestMiddlewareBoundedRouteIsWrapped(t *testing.T) {
	var gotHijacker bool
	h := Middleware(time.Second, ExactPaths("/v1/messages/stream"))(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, gotHijacker = w.(http.Hijacker)
			w.WriteHeader(http.StatusOK)
		}))
	h.ServeHTTP(hijackable{httptest.NewRecorder()}, httptest.NewRequest(http.MethodGet, "/v1/messages/inbox", nil))

	if gotHijacker {
		t.Fatal("a bounded route reached the handler unwrapped: no 504 is possible on it")
	}
}

// The exemption removes a DoS bound, so its matcher must not be generous.
func TestExactPaths_MatchesNothingButTheExactPath(t *testing.T) {
	exempt := ExactPaths("/v1/messages/stream")
	for path, want := range map[string]bool{
		"/v1/messages/stream":        true,
		"/v1/messages":               false,
		"/v1/messages/inbox":         false,
		"/v1/messages/stream/extra":  false,
		"/v1/messages/streaming":     false,
		"/prefix/v1/messages/stream": false,
		"/stream":                    false,
		"":                           false,
	} {
		r := httptest.NewRequest(http.MethodGet, "http://x"+orSlash(path), nil)
		r.URL.Path = path
		if got := exempt(r); got != want {
			t.Errorf("ExactPaths(%q) on %q = %v, want %v", "/v1/messages/stream", path, got, want)
		}
	}
}

func TestExactPaths_NoPathsMeansNoExemptFunc(t *testing.T) {
	if ExactPaths() != nil {
		t.Error("ExactPaths() with no paths must be nil so Middleware takes the cheap path")
	}
}

// A panic below this middleware happens on a goroutine. If it were not handed
// back to the request goroutine, the recover middleware above could not see it
// and the process would die.
func TestMiddlewareRepanicsOnTheRequestGoroutine(t *testing.T) {
	h := Middleware(time.Second, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))

	recovered := func() (p any) {
		defer func() { p = recover() }()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/x", nil))
		return nil
	}()

	if recovered != "boom" {
		t.Fatalf("recovered = %v, want the handler's panic to reach the caller", recovered)
	}
}

// A caller that has not configured a budget gets the previous behaviour, not a
// zero deadline that fails every request.
func TestMiddlewareNonPositiveBudgetDisablesIt(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		var gotHijacker bool
		h := Middleware(d, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, gotHijacker = w.(http.Hijacker)
			if _, ok := r.Context().Deadline(); ok {
				t.Errorf("budget %v: a deadline was set anyway", d)
			}
			w.WriteHeader(http.StatusOK)
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(hijackable{rec}, httptest.NewRequest(http.MethodGet, "/v1/x", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("budget %v: status = %d, want 200", d, rec.Code)
		}
		if !gotHijacker {
			t.Errorf("budget %v: the response writer was wrapped with the timeout disabled", d)
		}
	}
}

func TestDefaultIs15Seconds(t *testing.T) {
	if Default != 15*time.Second {
		t.Fatalf("Default = %v, want 15s (the figure CLAUDE.md documents)", Default)
	}
}

func orSlash(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

// hijackable stands in for a real connection's ResponseWriter, which implements
// http.Hijacker. httptest.ResponseRecorder does not, so without this the
// "exempt route keeps its hijacker" assertion would be vacuous.
type hijackable struct{ *httptest.ResponseRecorder }

func (hijackable) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, http.ErrNotSupported
}

// White-box: after the deadline, a handler that keeps writing must not keep
// filling the buffer. Nothing it writes can reach the client (commit never runs
// once timedOut has marked the response sent), so the user-visible test above
// stays green either way — but a handler streaming megabytes into a buffer that
// will be discarded is a memory leak for as long as it runs, and that is what the
// expired check in Write actually prevents.
func TestBufferedWriter_DropsLateWritesInsteadOfBuffering(t *testing.T) {
	bw := &bufferedWriter{inner: httptest.NewRecorder(), header: http.Header{}}

	if _, err := bw.Write([]byte("before")); err != nil {
		t.Fatalf("write before timeout: %v", err)
	}
	bw.mu.Lock()
	before := bw.body.Len()
	bw.mu.Unlock()

	bw.timedOut()

	n, err := bw.Write(make([]byte, 1<<20))
	if err != nil {
		t.Fatalf("a late write must not surface an error to the handler: %v", err)
	}
	if n != 1<<20 {
		t.Errorf("late write reported %d bytes, want the full length so the handler does not retry", n)
	}

	bw.mu.Lock()
	buffered := bw.body.Len()
	bw.mu.Unlock()
	if buffered != before {
		t.Errorf("buffer grew from %d to %d bytes after the timeout: late writes are being accumulated for a response that will never be sent", before, buffered)
	}
}
