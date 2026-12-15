// Package timeout bounds how long a single request may occupy a handler.
//
// CLAUDE.md documented "Timeout 15 s" as part of the middleware chain and listed
// a `timeout` package in lib-aerial-go. Neither existed. The services did set
// http.Server read/write timeouts, which bound the socket, not the handler: a
// handler blocked on a lock, a dependency with no deadline, or a query against a
// table lock holds its goroutine and its pgx connection for as long as it likes,
// and the pool is the shared resource that runs out first.
//
// Two mechanisms, because either alone is incomplete:
//
//  1. The request context carries a deadline, so every call that honours ctx —
//     pgx, NATS, outbound HTTP — unwinds on its own. respond.DBError already maps
//     context.DeadlineExceeded to 504, so those paths produce the right status
//     without any change.
//  2. If the handler has still written nothing when the deadline passes, the
//     middleware answers 504 itself. Without this, a handler that ignores ctx
//     would make the documented timeout a claim about well-behaved code only.
package timeout

import (
	"bytes"
	"context"
	"net/http"
	"sync"
	"time"
)

// Default is the per-request budget. 15s matches what CLAUDE.md has claimed all
// along and sits under the gateway's own timeout, so the service answers first
// and the 504 carries a service-shaped JSON body.
const Default = 15 * time.Second

// ExemptFunc reports whether a request must not be bounded. Long-lived
// connections are the real case: svc-aerial-messaging's GET /v1/messages/stream
// upgrades to a WebSocket and is meant to stay open.
//
// Exemption is not a convenience — a non-exempt request runs against a buffering
// ResponseWriter that deliberately does NOT implement http.Hijacker, so a
// hijacking handler on a bounded path fails. That is the safe direction (it
// fails loudly at the upgrade rather than writing concurrently with a 504), but
// it means a new streaming route must be declared exempt, and
// TestExemptPaths_MatchTheRealStreamingRoutes is where that is pinned.
type ExemptFunc func(*http.Request) bool

// ExactPaths builds an ExemptFunc matching r.URL.Path exactly.
//
// Exact, not prefix or suffix: a prefix match on "/v1/messages" would exempt
// "/v1/messages" and "/v1/messages/inbox" too, and a suffix match on "/stream"
// would exempt any future route ending in that word in any service. The
// exemption removes a DoS bound, so its matcher is the one place where being
// slightly too generous costs something.
func ExactPaths(paths ...string) ExemptFunc {
	if len(paths) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		set[p] = struct{}{}
	}
	return func(r *http.Request) bool {
		_, ok := set[r.URL.Path]
		return ok
	}
}

// Middleware bounds each request to d. A non-positive d disables it, so a caller
// that has not configured a timeout gets the previous behaviour rather than a
// zero-duration deadline that fails every request instantly.
func Middleware(d time.Duration, exempt ExemptFunc) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if d <= 0 || (exempt != nil && exempt(r)) {
				next.ServeHTTP(w, r)
				return
			}

			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()

			tw := &bufferedWriter{inner: w, header: http.Header{}}
			done := make(chan struct{})
			panicked := make(chan any, 1)

			go func() {
				defer func() {
					if p := recover(); p != nil {
						// Re-panicked on the request goroutine below so the
						// recover middleware (outermost in the chain) sees it.
						// A panic in this goroutine would otherwise take the
						// whole process down, which is what the recover
						// middleware exists to prevent.
						panicked <- p
						return
					}
					close(done)
				}()
				next.ServeHTTP(tw, r.WithContext(ctx))
			}()

			select {
			case p := <-panicked:
				panic(p)
			case <-done:
				tw.commit()
			case <-ctx.Done():
				// The handler goroutine keeps running — Go cannot cancel it —
				// but every write it makes from here on is dropped, so it can
				// never interleave with this response.
				tw.timedOut()
			}
		})
	}
}

// bufferedWriter holds the handler's status, headers and body until the request
// either finishes or times out, so the two can never both write.
//
// It does not implement http.Hijacker or http.Flusher. Streaming and upgrades
// are incompatible with "either the handler's response or a 504, never both", so
// a route that needs them is exempt rather than silently half-supported.
type bufferedWriter struct {
	inner  http.ResponseWriter
	header http.Header

	mu      sync.Mutex
	status  int
	body    bytes.Buffer
	expired bool
	sent    bool
}

func (b *bufferedWriter) Header() http.Header { return b.header }

func (b *bufferedWriter) WriteHeader(status int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.expired || b.status != 0 {
		return
	}
	b.status = status
}

func (b *bufferedWriter) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.expired {
		// Reported as written so the handler does not treat the drop as an I/O
		// error and log or retry: the request is already answered.
		return len(p), nil
	}
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}

// commit copies the buffered response to the real writer.
func (b *bufferedWriter) commit() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.expired || b.sent {
		return
	}
	b.sent = true
	dst := b.inner.Header()
	for k, v := range b.header {
		dst[k] = v
	}
	if b.status == 0 {
		b.status = http.StatusOK
	}
	b.inner.WriteHeader(b.status)
	_, _ = b.inner.Write(b.body.Bytes())
}

// timedOut answers 504 and makes every later handler write a no-op.
func (b *bufferedWriter) timedOut() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sent {
		return
	}
	b.expired = true
	b.sent = true
	// The handler's own headers are dropped: they described a response that is
	// not being sent. Headers set by middleware ABOVE this one (secure, cors)
	// were written straight to the real ResponseWriter and are unaffected.
	b.inner.Header().Set("Content-Type", "application/json; charset=utf-8")
	b.inner.WriteHeader(http.StatusGatewayTimeout)
	_, _ = b.inner.Write([]byte(`{"code":"deadline_exceeded","message":"request timed out"}`))
}
