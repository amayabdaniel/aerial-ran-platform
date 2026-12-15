// Package secure sets the response headers that keep a browser from treating a
// JSON control-plane API as something it can render, frame or sniff.
//
// CLAUDE.md listed `secure` in the middleware chain and in lib-aerial-go's
// package list. Neither existed: the chain was
// recover → metrics → cors → httplog → auth → bodyLimit, and this directory was
// absent. Since the services are called from browsers (the CORS allowlist exists
// for exactly that), the absence was reachable — a JSON error body rendered as
// HTML, or an API response framed by another origin, needs only a response
// without these headers.
package secure

import "net/http"

// Header values, named so a test can assert on the contract rather than on a
// string literal copied from the implementation.
const (
	// ContentTypeOptions stops a browser from overriding the declared
	// Content-Type. Every response here is application/json; sniffing one into
	// text/html is what turns a reflected value in an error body into script.
	ContentTypeOptions = "nosniff"

	// FrameOptions refuses framing. These endpoints render nothing, so there is
	// no legitimate frame; refusing it removes clickjacking as a question.
	FrameOptions = "DENY"

	// ReferrerPolicy keeps request URLs — which carry ids and, on some paths,
	// tokens in query strings — out of the Referer header on any navigation away.
	ReferrerPolicy = "no-referrer"

	// ContentSecurityPolicy is the API form: load nothing, be framed by nobody.
	// A JSON API has no scripts, styles or images of its own, so the restrictive
	// value is also the complete one.
	ContentSecurityPolicy = "default-src 'none'; frame-ancestors 'none'"

	// StrictTransportSecurity is two years with subdomains. Set ONLY on a
	// request that actually arrived over TLS — see Middleware.
	StrictTransportSecurity = "max-age=63072000; includeSubDomains"
)

// Middleware sets the headers before the next handler runs, so they are present
// on every response the chain can produce — including a 500 written by the
// recover middleware and a 429 or 504 written by a middleware below this one.
// Headers are only committed on the first Write, so setting them here covers a
// handler that writes its own status.
//
// HSTS is deliberately conditional on r.TLS. In the k8s deployment TLS
// terminates at the nginx gateway, so r.TLS is nil on every request a service
// sees and HSTS must be set by the gateway. The tempting alternative — trusting
// X-Forwarded-Proto — would let any client that can reach a service pin HSTS for
// the host by sending one header, and would also advertise HSTS from a plain-HTTP
// dev stack where it cannot be honoured. A header this code cannot verify is one
// it should not send.
func Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("X-Content-Type-Options", ContentTypeOptions)
			h.Set("X-Frame-Options", FrameOptions)
			h.Set("Referrer-Policy", ReferrerPolicy)
			h.Set("Content-Security-Policy", ContentSecurityPolicy)
			if r.TLS != nil {
				h.Set("Strict-Transport-Security", StrictTransportSecurity)
			}
			next.ServeHTTP(w, r)
		})
	}
}
