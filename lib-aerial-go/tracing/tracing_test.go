package tracing

import (
	"context"
	"strings"
	"testing"
)

// TestSetup_RejectsUnparseableEndpoint pins the live defect (unit a): a non-empty
// but unusable OTEL endpoint must surface an error rather than installing a
// provider that silently never exports. The assertion is specific -- the error
// must name the operator-facing variable AND echo the raw value -- so a future
// change that returns some other error (or err != nil from a different cause)
// cannot pass vacuously. It also pins unit (b): on this error path the returned
// shutdown func must be non-nil and callable, because runner.Run defers it
// unconditionally; a nil func there panics on graceful shutdown. We assert the
// behaviour (callable, returns nil), not the identity, so it survives a refactor
// that returns a different no-op.
func TestSetup_RejectsUnparseableEndpoint(t *testing.T) {
	const bad = "ht!tp://%%bad"
	fn, err := Setup(context.Background(), "probe", bad)
	if err == nil {
		t.Fatalf("Setup(%q) returned nil error: an unusable endpoint installed a provider that never exports", bad)
	}
	if !strings.Contains(err.Error(), "OTEL_EXPORTER_OTLP_ENDPOINT") {
		t.Errorf("error does not name the operator variable: %v", err)
	}
	if !strings.Contains(err.Error(), bad) {
		t.Errorf("error does not echo the raw rejected value %q: %v", bad, err)
	}
	if fn == nil {
		t.Fatalf("Setup returned a nil shutdown func on the error path: runner's unconditional defer would nil-panic on shutdown")
	}
	if cerr := fn(context.Background()); cerr != nil {
		t.Errorf("shutdown func returned on the error path is not a clean no-op: %v", cerr)
	}
}

// TestSetup_EmptyEndpointIsNoop proves the deliberate disabled state is unchanged:
// empty endpoint -> no error, non-nil callable no-op shutdown. This is the
// deliberately-green sibling: the validation added for a set-but-unusable value
// must not touch the unset case.
func TestSetup_EmptyEndpointIsNoop(t *testing.T) {
	fn, err := Setup(context.Background(), "probe", "")
	if err != nil {
		t.Fatalf("Setup(\"\") must be a no-op, got error: %v", err)
	}
	if fn == nil {
		t.Fatalf("Setup(\"\") returned a nil shutdown func")
	}
	if cerr := fn(context.Background()); cerr != nil {
		t.Errorf("no-op shutdown returned non-nil: %v", cerr)
	}
}

// TestValidateEndpoint exercises the predicate directly in both directions. The
// accept rows (full http/https URLs) are the ones that catch an over-strict
// parser -- they are the real configured shape (http://otel-collector:4318). The
// reject rows cover the two classes url.Parse alone would wave through
// (scheme-less, host-less) plus the hard parse failure.
func TestValidateEndpoint(t *testing.T) {
	accept := []string{
		"http://otel-collector:4318",
		"http://localhost:4318",
		"https://otel.example.com:4318",
	}
	for _, e := range accept {
		if err := validateEndpoint(e); err != nil {
			t.Errorf("validateEndpoint(%q) rejected a usable endpoint: %v", e, err)
		}
	}

	reject := []string{
		"ht!tp://%%bad",  // hard url.Parse failure
		"localhost:4318", // scheme-less: url.Parse accepts, exporter cannot use
		"not-a-url",      // no scheme, no host
		"//otel:4318",    // host present but no scheme (isolates the scheme guard)
		"http:",          // valid scheme but no host (isolates the host guard)
	}
	for _, e := range reject {
		if err := validateEndpoint(e); err == nil {
			t.Errorf("validateEndpoint(%q) accepted an unusable endpoint", e)
		}
	}
}
