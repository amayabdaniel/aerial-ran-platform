package secure

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMiddlewareSetsTheAPIHeaders(t *testing.T) {
	h := Middleware()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))

	want := map[string]string{
		"X-Content-Type-Options":  ContentTypeOptions,
		"X-Frame-Options":         FrameOptions,
		"Referrer-Policy":         ReferrerPolicy,
		"Content-Security-Policy": ContentSecurityPolicy,
	}
	// rec.Result().Header, not rec.Header(): the recorder's Header() is the live
	// map, so a middleware that set its headers AFTER the handler wrote would
	// still satisfy an assertion against it. Result() returns the snapshot taken
	// at WriteHeader, which is what a client would actually receive.
	for k, v := range want {
		if got := rec.Result().Header.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

// Headers are set before the handler runs, so a handler that writes its own
// status and body still carries them. A middleware that set headers after
// next.ServeHTTP would silently set nothing at all.
func TestMiddlewareHeadersSurviveAHandlerThatWritesFirst(t *testing.T) {
	h := Middleware()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte(`{"ok":false}`))
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/x", nil))

	if rec.Code != http.StatusTeapot {
		t.Fatalf("status = %d, want 418 — the middleware must not take over the response", rec.Code)
	}
	if rec.Result().Header.Get("X-Content-Type-Options") != ContentTypeOptions {
		t.Error("nosniff missing on a response the handler wrote itself")
	}
}

// HSTS over plain HTTP is either unhonourable (dev) or a pin an attacker can set
// (a spoofed X-Forwarded-Proto). The condition is r.TLS, nothing else.
func TestMiddlewareSendsHSTSOnlyOverTLS(t *testing.T) {
	h := Middleware()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	plain := httptest.NewRecorder()
	h.ServeHTTP(plain, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	if got := plain.Result().Header.Get("Strict-Transport-Security"); got != "" {
		t.Errorf("HSTS on a plain-HTTP request: %q", got)
	}

	// A forged header must not be enough.
	forged := httptest.NewRecorder()
	fr := httptest.NewRequest(http.MethodGet, "/v1/health", nil)
	fr.Header.Set("X-Forwarded-Proto", "https")
	h.ServeHTTP(forged, fr)
	if got := forged.Result().Header.Get("Strict-Transport-Security"); got != "" {
		t.Errorf("HSTS set from a client-supplied X-Forwarded-Proto: %q", got)
	}

	tlsRec := httptest.NewRecorder()
	tr := httptest.NewRequest(http.MethodGet, "/v1/health", nil)
	tr.TLS = &tls.ConnectionState{}
	h.ServeHTTP(tlsRec, tr)
	if got := tlsRec.Result().Header.Get("Strict-Transport-Security"); got != StrictTransportSecurity {
		t.Errorf("HSTS over TLS = %q, want %q", got, StrictTransportSecurity)
	}
}
