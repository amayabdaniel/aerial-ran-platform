// Package recover provides a middleware that traps panics and returns 500.
package recover

import (
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/amayabdaniel/aerial-ran-platform/lib-aerial-go/respond"
)

// Middleware returns a panic-recovery middleware.
func Middleware(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rv := recover(); rv != nil {
					logger.Error("panic",
						"value", rv,
						"path", r.URL.Path,
						"stack", string(debug.Stack()),
					)
					// respond.Error, not http.Error: http.Error forces
					// Content-Type: text/plain, so this JSON body went out
					// mislabelled, and its shape ({"error":...}) did not match
					// the {"code","message"} envelope every other error in the
					// platform uses -- a client with one error parser could not
					// read the one response it is most likely to hit.
					//
					// http.Error also set X-Content-Type-Options: nosniff by
					// itself, which is why dropping it is safe only now: the
					// secure middleware sets that header on every response in
					// the chain, panic path included.
					respond.Error(w, http.StatusInternalServerError, "internal", "internal server error")
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}
