// Package tracing wires OpenTelemetry HTTP exporter and returns a shutdown func.
package tracing

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// noop is the shutdown function returned whenever Setup does NOT install a real
// provider: for the empty-endpoint no-op and for every error return. It is never
// nil, so a caller that unconditionally defers the shutdown func — as
// runner.Run does at runner/runner.go, `defer func() { _ = shutdownTracer(...) }()`
// with no nil check — cannot nil-panic during graceful shutdown. Returning nil
// alongside an error here was a latent crash that no endpoint value triggers
// today (both error sites below are unreachable with the pinned deps), but a
// future dep bump that made either fire would panic every service on a clean
// shutdown; the non-nil contract removes that class rather than guarding one
// call site.
func noop(context.Context) error { return nil }

// Setup installs the global TracerProvider and returns a shutdown function.
// If endpoint is empty, a no-op provider is used and shutdown is a noop. The
// returned shutdown func is never nil, even on error (see noop).
func Setup(ctx context.Context, serviceName, endpoint string) (func(context.Context) error, error) {
	if endpoint == "" {
		return noop, nil
	}

	// Validate the operator-supplied endpoint BEFORE handing it to the exporter.
	// otlptracehttp.WithEndpointURL swallows a URL parse failure into OTel's own
	// internal logger (never the service logger) and still installs a provider,
	// so without this check a typo'd OTEL_EXPORTER_OTLP_ENDPOINT yields a batcher
	// that never exports a single span while Setup reports success — the service
	// runs untraced while believing it is traced. Empty is a deliberate, declared
	// no-op (handled above); "set but unusable" is the one case that was neither
	// no-op-by-design nor reported, so it is the case this makes loud.
	if err := validateEndpoint(endpoint); err != nil {
		return noop, err
	}

	exp, err := otlptrace.New(ctx, otlptracehttp.NewClient(
		otlptracehttp.WithEndpointURL(endpoint+"/v1/traces"),
		otlptracehttp.WithInsecure(),
	))
	if err != nil {
		return noop, err
	}

	res, err := resource.Merge(
		resource.Default(),
		resource.NewWithAttributes(
			semconv.SchemaURL,
			semconv.ServiceName(serviceName),
		),
	)
	if err != nil {
		return noop, err
	}

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp, sdktrace.WithBatchTimeout(5*time.Second)),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(1.0))),
	)
	otel.SetTracerProvider(tp)

	return tp.Shutdown, nil
}

// validateEndpoint rejects a non-empty OTel endpoint the HTTP exporter cannot
// use. It parses the exact string the exporter will build — endpoint+"/v1/traces"
// through net/url, the same parser otlptracehttp.WithEndpointURL uses — so any
// value that fails the real consumer's parse fails here too and the predicate
// cannot drift from the consumer. url.Parse alone is too weak: it accepts
// scheme-less and host-less strings ("localhost:4318", "not-a-url") that parse
// without error yet give the exporter no transport, so a usable endpoint is
// additionally required to carry an http/https scheme and a host. The error
// names the operator-facing variable and the raw value so a misconfiguration is
// actionable from the service log, not buried in OTel internals.
func validateEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint + "/v1/traces")
	if err != nil {
		return fmt.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT %q is not a valid URL: %w", endpoint, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT %q must use an http or https scheme, got %q", endpoint, u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT %q must include a host", endpoint)
	}
	return nil
}
