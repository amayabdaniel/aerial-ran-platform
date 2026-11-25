package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/amayabdaniel/aerial-ran-platform/lib-aerial-go/bodylimit"
	jwtlib "github.com/amayabdaniel/aerial-ran-platform/lib-aerial-go/jwt"
)

// signedTTL issues a token through the given issuer and returns the lifetime
// baked into the token itself (exp − iat), read back after a real verify rather
// than trusting the issuer's return value.
func signedTTL(t *testing.T, iss *jwtlib.Issuer) time.Duration {
	t.Helper()
	tok, _, err := iss.Sign(jwtlib.Claims{UserID: "u"})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	c, err := iss.Verify(tok)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if c.ExpiresAt == nil || c.IssuedAt == nil {
		t.Fatalf("token missing exp/iat claims")
	}
	return c.ExpiresAt.Sub(c.IssuedAt.Time)
}

// TestAccessTokenTTLEquivalence is the gate on this consolidation. Before the
// refactor, iam built its issuer directly from cfg.AccessTokenTTL; after it,
// runner owns issuer construction via buildIssuer(Opts). This proves a token
// issued through the consolidated path carries the SAME lifetime as the
// pre-consolidation path did for the same config — the actual exp−iat claim,
// not merely that a token exists. The TTL is deliberately a non-default value:
// at 15m a hardcoded-15m regression would be invisible.
func TestAccessTokenTTLEquivalence(t *testing.T) {
	const cfgTTL = 37 * time.Minute
	const secret, iss, aud = "0123456789abcdef", "aerial-ran-platform", "aerial-clients"

	// Pre-consolidation path: iam's own jwtlib.New(secret, iss, aud, cfg.AccessTokenTTL).
	before := jwtlib.New(secret, iss, aud, cfgTTL)
	// Post-consolidation path: runner's buildIssuer from Opts.
	after := buildIssuer(Opts{JWTSecret: secret, JWTIssuer: iss, JWTAudience: aud, AccessTokenTTL: cfgTTL})

	beforeTTL := signedTTL(t, before)
	afterTTL := signedTTL(t, after)

	if afterTTL != cfgTTL {
		t.Fatalf("consolidated token TTL = %v, want configured %v — TTL not threaded through Opts", afterTTL, cfgTTL)
	}
	if afterTTL != beforeTTL {
		t.Fatalf("consolidated TTL %v != pre-consolidation TTL %v for identical config", afterTTL, beforeTTL)
	}
}

// TestAccessTTLDefaultsTo15m pins that a service which does not set
// AccessTokenTTL (billing, provision, ran-control, esim, subscriber) keeps the
// historical 15m, so the consolidation does not change their behavior.
func TestAccessTTLDefaultsTo15m(t *testing.T) {
	if got := accessTTL(Opts{}); got != 15*time.Minute {
		t.Fatalf("default access TTL = %v, want 15m", got)
	}
	if got := accessTTL(Opts{AccessTokenTTL: 20 * time.Minute}); got != 20*time.Minute {
		t.Fatalf("explicit access TTL = %v, want 20m", got)
	}
}

// TestAuthSkipPaths diffs the effective auth-skip set rather than eyeballing the
// literals. A verify-only service exposes exactly the three always-public
// endpoints; iam's set is those three plus its four public /v1/auth/* endpoints,
// seven in total and in order — the exact set iam hand-rolled before.
func TestAuthSkipPaths(t *testing.T) {
	base := authSkipPaths(Opts{})
	wantBase := []string{"/metrics", "/v1/health", "/v1/ready"}
	if !slices.Equal(base, wantBase) {
		t.Fatalf("base skip set = %v, want %v", base, wantBase)
	}

	iamExtra := []string{"/v1/auth/signup", "/v1/auth/login", "/v1/auth/refresh", "/v1/auth/logout"}
	iam := authSkipPaths(Opts{AuthSkipPaths: iamExtra})
	wantIAM := []string{
		"/metrics", "/v1/health", "/v1/ready",
		"/v1/auth/signup", "/v1/auth/login", "/v1/auth/refresh", "/v1/auth/logout",
	}
	if !slices.Equal(iam, wantIAM) {
		t.Fatalf("iam skip set = %v, want %v", iam, wantIAM)
	}
	if len(iam) != 7 {
		t.Fatalf("iam skip set has %d paths, want exactly 7", len(iam))
	}
}

// TestValidateSecretFloor is the gate on the JWT-secret length floor. Three
// services (esim, iam, subscriber) enforced len(JWT_SECRET) >= 16 in their own
// config.Load; billing, provision, ran-control and messaging read JWT_SECRET
// inline and enforced nothing, so a short key signed real HS256 tokens there
// undetected. The floor now lives at the single runner seam all seven boot
// through. A 15-char key must be rejected, a 16-char key accepted, and a 32-char
// key (the length of the dev default every service ships with) must clear it so
// every service boots unchanged.
//
// This exercises validateSecret directly. That Run itself refuses to boot on a
// short secret — it calls validateSecret before buildIssuer and os.Exit(1)s on
// error — is verified by reading Run, not by this test: Run blocks on a live
// server and calls os.Exit, so it is not reachable in a unit test. What is under
// test here is the floor's logic, not the Run wiring.
//
// The accepted cases assert by LENGTH, not by the literal dev secret, so this
// test survives the rotation of that secret (one of Daniel's open rotation items)
// without a behavioural reason to edit it.
func TestValidateSecretFloor(t *testing.T) {
	if err := validateSecret(strings.Repeat("x", minJWTSecretLen-1)); err == nil {
		t.Fatalf("15-char secret: want rejection, got nil — a short HS256 key would sign real tokens")
	}
	if err := validateSecret(""); err == nil {
		t.Fatalf("empty secret: want rejection, got nil")
	}
	if err := validateSecret(strings.Repeat("x", minJWTSecretLen)); err != nil {
		t.Fatalf("16-char secret: want accepted, got %v", err)
	}
	if err := validateSecret(strings.Repeat("x", 32)); err != nil {
		t.Fatalf("32-char secret: want accepted so all seven services boot, got %v", err)
	}
}

// TestHandlerEnforcesBodyLimit drives the real assembled chain and proves the
// 4 MiB request-body cap is in it. This is the runner-level guard for the body
// limit; the three cmd/server tests are the same assertion per service. Dropping
// bodylimit.Middleware from Handler makes this fail.
func TestHandlerEnforcesBodyLimit(t *testing.T) {
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	passthroughAuth := func(h http.Handler) http.Handler { return h }

	mux := http.NewServeMux()
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	stack := Handler(discard, "svc-test", "", passthroughAuth, mux)

	underRec := httptest.NewRecorder()
	stack.ServeHTTP(underRec, httptest.NewRequest(http.MethodPost, "/echo",
		bytes.NewReader(bytes.Repeat([]byte("a"), 1<<10))))
	if underRec.Code != http.StatusOK {
		t.Fatalf("under-limit request: want 200, got %d", underRec.Code)
	}

	overRec := httptest.NewRecorder()
	stack.ServeHTTP(overRec, httptest.NewRequest(http.MethodPost, "/echo",
		bytes.NewReader(bytes.Repeat([]byte("a"), int(bodylimit.DefaultMaxBytes)+1<<10))))
	if overRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-limit request: want 413, got %d — body limit not enforced", overRec.Code)
	}
}

// TestRunRefusesShortSecret pins the CALL SITE, where TestValidateSecretFloor pins
// only the helper. That test proves validateSecret rejects a short key; nothing proved
// Run actually CALLS it on the boot path. Deleting the `if err := validateSecret(
// opts.JWTSecret)` block in Run leaves validateSecret and TestValidateSecretFloor intact,
// compiles (Go does not flag an unused function), and the whole repo stays green — the
// single seam that covers all seven services can be removed undetected. That is the
// parse-test-is-not-wiring-test gap applied to this guard: the prose in Run's and the
// floor test's comments ("Run calls validateSecret before buildIssuer and os.Exit(1)s")
// is a note describing a guard, not a guard.
//
// Run calls os.Exit(1) on a sub-floor secret, which no in-process test can survive, so
// this uses the standard subprocess seam: the parent re-execs this same test binary with
// RUNNER_PREFLIGHT_CRASH=1; the child calls Run with a property-sized short secret
// (minJWTSecretLen-1, never the rotation-queue dev literal) and Run refuses to boot.
//
// The parent asserts the child exited 1 AND logged "invalid JWT_SECRET". The log line,
// not the exit code, is what attributes the exit to the preflight: exit code 1 is also
// reachable by Run's pgxpool and listen failure paths, so a code-only assertion would be
// satisfied by the wrong exit. The deliberately invalid DatabaseURL (bad port) is never
// reached while the call site exists — validateSecret fires first — but under the
// call-site-deleted mutation it makes pgxpool.New fail synchronously, so the child still
// exits 1 yet without "invalid JWT_SECRET": the code assertion passes and the log
// assertion is the one that goes red. Proven by that mutation; see the commit body.
//
// Does NOT cover: ordering relative to tracing/pgxpool/listen; the error text beyond the
// "invalid JWT_SECRET" log key; the three config-package Load() floors (their own guards,
// and TestValidateSecretFloor remains the helper's). It covers exactly that Run, as
// compiled, refuses a sub-floor secret at boot — the wiring TestValidateSecretFloor
// cannot see.
func TestRunRefusesShortSecret(t *testing.T) {
	if os.Getenv("RUNNER_PREFLIGHT_CRASH") == "1" {
		// Child process: Run must os.Exit(1) at the preflight, before any I/O.
		Run(Opts{
			ServiceName: "preflight-test",
			Port:        "0",
			DatabaseURL: "postgres://u@h:notaport/db", // bad port; only reached if the call site is gone
			JWTSecret:   strings.Repeat("x", minJWTSecretLen-1),
			JWTIssuer:   "preflight-test",
			JWTAudience: "preflight-test",
		})
		return // unreached while the call site in Run exists
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunRefusesShortSecret$")
	cmd.Env = append(os.Environ(), "RUNNER_PREFLIGHT_CRASH=1")
	out, err := cmd.CombinedOutput()

	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("Run returned without exiting on a %d-char secret; err=%v\nchild output:\n%s",
			minJWTSecretLen-1, err, out)
	}
	if ee.ExitCode() != 1 {
		t.Fatalf("child exit code = %d, want 1 (Run should os.Exit(1) on a short secret)\nchild output:\n%s",
			ee.ExitCode(), out)
	}
	if !bytes.Contains(out, []byte("invalid JWT_SECRET")) {
		t.Fatalf("child exited 1 but not via the JWT_SECRET preflight: want \"invalid JWT_SECRET\" in its log, got:\n%s", out)
	}
}
