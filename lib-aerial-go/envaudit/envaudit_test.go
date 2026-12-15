// Package envaudit holds a repo-hygiene guard (test-only) that keeps
// .env.example honest: every ALLCAPS knob it declares must either have a
// consumer somewhere in tracked code/config, or be listed as an explicit
// exception with a written reason. It lives in lib-aerial-go because the
// workspace has no root module to host a repo-wide test; the package ships no
// build output and no API, only this test.
//
// Why this exists: the IAM_PORT/SUBSCRIBER_PORT/... knobs sat in .env.example
// read by nothing — ports are actually assigned by PORT (per-service Go default)
// and scripts/run-svcs.sh — so editing them rebound nothing. This guard fails if
// such a knob is re-added without a reader, and distinguishes that from the
// legitimately-unwired knobs (future integrations, SDK-read vars) which must be
// excepted by name with a reason rather than silently tolerated.
package envaudit

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// exceptions are env names declared in .env.example that intentionally have no
// tracked consumer yet. Each MUST carry a reason. Two honest classes belong
// here: (1) a var the OTel SDK reads directly from the process environment, so
// no source literal references it; (2) placeholders for integrations declared in
// the roadmap but not yet wired. A knob that is merely unused-and-forgotten does
// NOT belong here — it belongs deleted. The removed *_PORT knobs were the latter:
// not "not yet wired" but contradicted by a real mechanism (PORT + run-svcs.sh).
var exceptions = map[string]string{
	"OTEL_RESOURCE_ATTRIBUTES": "read directly by the OpenTelemetry SDK from the environment; no source literal references it",
	"NATS_USER":                "optional NATS auth; dev uses none, not yet wired into any service",
	"NATS_PASSWORD":            "optional NATS auth; dev uses none, not yet wired into any service",
	"HMAC_SIGNING_KEY":         "optional HMAC request signing; NOT IMPLEMENTED -- no hmacauth package exists and no service reads this",
	"HMAC_SKEW":                "optional HMAC request-signing clock skew; NOT IMPLEMENTED -- see HMAC_SIGNING_KEY",
	"EMNIFY_USERNAME":          "eSIM fallback provider (Phase 2); EMnify adapter not yet implemented",
	"EMNIFY_PASSWORD":          "eSIM fallback provider (Phase 2); EMnify adapter not yet implemented",
	"EMNIFY_BASE_URL":          "eSIM fallback provider (Phase 2); EMnify adapter not yet implemented",
	"OPEN5GS_WEBUI_URL":        "Open5GS WebUI location for operators; not read by any control-plane service",
	"AERIAL_LICENSE_KEY":       "NVIDIA Aerial L1 (Phase 3, GPU bare metal); not reachable from the control plane yet",
	"DCGM_EXPORTER_URL":        "GPU DCGM telemetry (Phase 3); exporter not yet integrated",
	"FLEXRIC_NEARRT_E42_ADDR":  "FlexRIC Near-RT RIC xApp (Phase 1+); E42 client not yet implemented",
	"FLEXRIC_NEARRT_E42_PORT":  "FlexRIC Near-RT RIC xApp (Phase 1+); E42 client not yet implemented",
	"APNS_KEY_ID":              "iOS push (mobile, later); APNs client not yet implemented",
	"APNS_TEAM_ID":             "iOS push (mobile, later); APNs client not yet implemented",
	"APNS_BUNDLE_ID":           "iOS push (mobile, later); APNs client not yet implemented",
	"APNS_PRIVATE_KEY_PATH":    "iOS push (mobile, later); APNs client not yet implemented",
	"FCM_PROJECT_ID":           "Android push (mobile, later); FCM client not yet implemented",
	"FCM_SERVICE_ACCOUNT_PATH": "Android push (mobile, later); FCM client not yet implemented",
}

// auditResult classifies every declared knob against its consumers and the
// exception set.
type auditResult struct {
	undocumented []string // declared, no consumer, not excepted -> the IAM_PORT class, FAIL
	deadExcept   []string // excepted but no longer declared -> stale exception, FAIL
	wiredExcept  []string // excepted but now HAS a consumer -> promote it, FAIL
}

// auditEnvKnobs is the pure core, separated from file/git IO so its logic is
// table-tested deterministically. hasConsumer reports whether a name is read by
// at least one tracked file.
func auditEnvKnobs(declared []string, hasConsumer func(string) bool, except map[string]string) auditResult {
	declaredSet := make(map[string]bool, len(declared))
	var res auditResult
	for _, n := range declared {
		declaredSet[n] = true
		_, excepted := except[n]
		switch {
		case hasConsumer(n):
			if excepted {
				res.wiredExcept = append(res.wiredExcept, n)
			}
		case excepted:
			// zero consumer + explicitly excepted = the intended state.
		default:
			res.undocumented = append(res.undocumented, n)
		}
	}
	for n := range except {
		if !declaredSet[n] {
			res.deadExcept = append(res.deadExcept, n)
		}
	}
	sort.Strings(res.undocumented)
	sort.Strings(res.deadExcept)
	sort.Strings(res.wiredExcept)
	return res
}

// problems renders one actionable message per violation. The text names the
// knob and says what to do, so a failure is self-explaining in CI output.
func (r auditResult) problems() []string {
	var p []string
	for _, n := range r.undocumented {
		p = append(p, fmt.Sprintf("env knob %q is declared in .env.example but no tracked file consumes it — wire a reader, or add it to the exceptions map with a reason", n))
	}
	for _, n := range r.deadExcept {
		p = append(p, fmt.Sprintf("exception %q is no longer declared in .env.example — remove the stale entry from the exceptions map", n))
	}
	for _, n := range r.wiredExcept {
		p = append(p, fmt.Sprintf("env knob %q now has a consumer but is still an exception — remove it from the exceptions map", n))
	}
	return p
}

// TestAuditEnvKnobs_Logic red-verifies the classifier against seeded inputs in
// all directions, and asserts the message TEXT, not just the rc.
func TestAuditEnvKnobs_Logic(t *testing.T) {
	except := map[string]string{
		"FUTURE_THING": "planned, not wired",
		"STALE_THING":  "was planned; no longer declared", // not in declared -> deadExcept
	}
	declared := []string{"HAS_READER", "SEEDED_NOCONSUMER", "FUTURE_THING", "WIRED_BUT_EXCEPTED"}
	consumers := map[string]bool{"HAS_READER": true, "WIRED_BUT_EXCEPTED": true}
	// WIRED_BUT_EXCEPTED has a consumer but is NOT in except -> it is simply fine;
	// to exercise wiredExcept we add it to except too:
	except["WIRED_BUT_EXCEPTED"] = "mistakenly excepted though it has a reader"

	res := auditEnvKnobs(declared, func(n string) bool { return consumers[n] }, except)

	if got := strings.Join(res.undocumented, ","); got != "SEEDED_NOCONSUMER" {
		t.Errorf("undocumented = %q, want exactly SEEDED_NOCONSUMER (HAS_READER consumed, FUTURE_THING excepted)", got)
	}
	if got := strings.Join(res.deadExcept, ","); got != "STALE_THING" {
		t.Errorf("deadExcept = %q, want STALE_THING", got)
	}
	if got := strings.Join(res.wiredExcept, ","); got != "WIRED_BUT_EXCEPTED" {
		t.Errorf("wiredExcept = %q, want WIRED_BUT_EXCEPTED", got)
	}

	probs := strings.Join(res.problems(), "\n")
	for _, want := range []string{
		`"SEEDED_NOCONSUMER" is declared in .env.example but no tracked file consumes it`,
		`exceptions map with a reason`,
		`"STALE_THING" is no longer declared`,
		`"WIRED_BUT_EXCEPTED" now has a consumer but is still an exception`,
	} {
		if !strings.Contains(probs, want) {
			t.Errorf("problems() missing expected text %q\ngot:\n%s", want, probs)
		}
	}
}

// TestEnvExampleKnobsHaveConsumers is the live guard against the real repo.
func TestEnvExampleKnobsHaveConsumers(t *testing.T) {
	root := repoRoot(t)

	// Control the instrument before trusting its zeros/ones: it must SEE a knob
	// known to have many consumers and NOT see a name that appears nowhere. A
	// git-grep that is broken (always-empty or always-matching) is caught here
	// rather than passing the whole guard vacuously.
	if !gitGrepHasConsumer(t, root, "JWT_SECRET") {
		t.Fatal("instrument blind: JWT_SECRET has many consumers but git grep reported none")
	}
	// The negative control is generated at runtime, never written as a literal:
	// a hardcoded sentinel becomes a false positive the moment this test file is
	// tracked, because git grep then finds the sentinel in the test's own source.
	if absent := randomAbsentName(t); gitGrepHasConsumer(t, root, absent) {
		t.Fatalf("instrument false-positive: %q appears nowhere but was reported as consumed", absent)
	}

	declared := parseEnvExample(t, filepath.Join(root, ".env.example"))
	if len(declared) < 20 {
		t.Fatalf("parsed only %d knobs from .env.example — parser or path is broken, refusing a vacuous pass", len(declared))
	}

	res := auditEnvKnobs(declared, func(n string) bool { return gitGrepHasConsumer(t, root, n) }, exceptions)
	for _, p := range res.problems() {
		t.Error(p)
	}
}

// repoRoot walks up from this test file until it finds .env.example.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, ".env.example")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find repo root (.env.example) walking up from the test file")
		}
		dir = parent
	}
}

var envNameRe = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)=`)

// parseEnvExample returns the ALLCAPS names declared in the file.
func parseEnvExample(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var names []string
	for _, line := range strings.Split(string(b), "\n") {
		if m := envNameRe.FindStringSubmatch(line); m != nil {
			names = append(names, m[1])
		}
	}
	return names
}

// gitGrepHasConsumer reports whether name is referenced (whole word) by at least
// one tracked file other than the env templates and prose docs. It uses git
// grep -w (git's own word flag — NOT a `\b` regex, which git's engine does not
// support) so it only searches tracked files, which excludes the gitignored
// local .env and compiled binaries automatically. A git-grep exit code of 1 is a
// genuine no-match; any other failure means the instrument is broken and the
// test fails loud rather than reading the error as a zero.
func gitGrepHasConsumer(t *testing.T, root, name string) bool {
	t.Helper()
	args := []string{"grep", "-lw", name, "--",
		".",
		":(exclude).env.example",
		":(exclude)infra/k8s/platform/secrets.env.example",
		":(exclude)*.md",
		":(exclude)docs/",
		":(exclude)web/",
	}
	// Exclude this guard's OWN package directory. Every knob name the test cites
	// — the exceptions map keys, comments, control names — is a tracked literal
	// here; without this exclude a name mentioned only in the test whitens itself
	// (the orphan-exception hole: delete the exception and the knob still passes).
	// Computed relative to root so it follows the package if it moves.
	if self := selfDirRel(root); self != "" {
		args = append(args, ":(exclude)"+self)
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return false // clean "no match"
		}
		t.Fatalf("git grep for %q did not run cleanly (not a no-match): %v", name, err)
	}
	return len(strings.TrimSpace(string(out))) > 0
}

// selfDirRel is this test package's directory, relative to root, for a git
// pathspec that excludes the guard's own source from the consumer search.
func selfDirRel(root string) string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return ""
	}
	rel, err := filepath.Rel(root, filepath.Dir(file))
	if err != nil {
		return ""
	}
	return rel
}

// randomAbsentName returns a name that cannot exist anywhere in the tree,
// generated at runtime so it is never a source literal this test could match.
func randomAbsentName(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("crypto/rand: %v", err)
	}
	return "ZZ_ABSENT_" + strings.ToUpper(hex.EncodeToString(b))
}
