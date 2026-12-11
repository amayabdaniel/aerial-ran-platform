// svc-aerial-messaging — user-to-user messaging on NATS JetStream + WS push.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"

	"github.com/amayabdaniel/aerial-ran-platform/lib-aerial-go/env"
	jwtlib "github.com/amayabdaniel/aerial-ran-platform/lib-aerial-go/jwt"
	"github.com/amayabdaniel/aerial-ran-platform/lib-aerial-go/runner"
	"github.com/amayabdaniel/aerial-ran-platform/svc-aerial-messaging/internal/messaging"
	"github.com/jackc/pgx/v5/pgxpool"
)

// timeoutExemptPaths is the set of routes that must not be bounded by the
// per-request timeout. A function rather than a literal inside the Opts so a test
// can compare it against the routes that genuinely upgrade — an exemption list
// that drifts from the routes is the silent kind of wrong: the route keeps
// working until the day the timeout starts closing it.
func timeoutExemptPaths() []string {
	return []string{messaging.StreamPath}
}

func main() {
	natsURL := env.Or("NATS_URL", "nats://localhost:14222")
	// allowedOrigins is the single source of trusted web origins for this
	// service. It feeds BOTH the CORS middleware allowlist (CORSOrigins below)
	// and the WebSocket Origin allowlist that guards against cross-site
	// WebSocket hijacking (OriginHostsFromCSV in Mount). Reading ALLOWED_ORIGINS
	// exactly once keeps those two allowlists from silently drifting apart.
	allowedOrigins := env.Or("ALLOWED_ORIGINS", "http://localhost:3000,http://localhost:8080")
	runner.Run(runner.Opts{
		ServiceName:  "svc-aerial-messaging",
		Port:         env.Or("PORT", "8087"),
		DatabaseURL:  env.Or("DATABASE_URL", "postgres://aerial_admin:aerial_dev_pass_change_me@localhost:15432/aerial?sslmode=disable&search_path=messaging"),
		JWTSecret:    env.Or("JWT_SECRET", "dev-secret-change-in-production-32ch"),
		JWTIssuer:    env.Or("JWT_ISSUER", jwtlib.DefaultIssuer),
		JWTAudience:  env.Or("JWT_AUDIENCE", jwtlib.DefaultAudience),
		OTelEndpoint: env.Or("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		CORSOrigins:  allowedOrigins,
		// The stream route upgrades to a WebSocket and is meant to stay open, so
		// it must not be bounded by the per-request timeout: the timeout
		// middleware buffers the response and cannot be hijacked, and a 15s
		// deadline on a push channel is a disconnect every 15s. Declared as an
		// exact path, and pinned against the routes that genuinely upgrade by
		// TestTimeoutExemptPaths_CoverEveryUpgradingRoute.
		TimeoutExemptPaths: timeoutExemptPaths(),
		Mount: func(ctx context.Context, mux *http.ServeMux, pool *pgxpool.Pool, _ *jwtlib.Issuer) {
			svc, err := messaging.New(ctx, pool, natsURL)
			if err != nil {
				// Exit non-zero so Kubernetes restarts the pod until NATS is
				// reachable. Returning here would leave a half-mounted server
				// that passes health checks but 404s on /v1/messages.
				slog.Error("messaging init failed; exiting so the pod restarts", "err", err)
				os.Exit(1)
			}
			messaging.NewHandler(svc, messaging.OriginHostsFromCSV(allowedOrigins)...).Mount(mux)
		},
	})
}
