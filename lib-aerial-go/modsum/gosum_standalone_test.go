// Package modsum holds a repo-wide guard over the per-module go.sum files.
//
// Every command this repo runs against Go code except two passes
// GOWORK=$(ROOT)/go.work: `make test-unit`, `make test-integration`, `make
// lint`, and four of the five jobs in .github/workflows/ci.yml. The two that
// do not are the ones that matter most:
//
//   - infra/dockerfiles/Dockerfile.svc sets `ENV ... GOWORK=off` and builds
//     ./cmd/server from a context holding only lib-aerial-go and the one
//     service. This is how `make k8s-up` produces every image — the path
//     CLAUDE.md calls "the production-shaped path and what Phase 3 will
//     extend".
//   - .github/workflows/ci.yml's integration job runs `GOWORK=off go test
//     -tags integration` (the Makefile's test-integration target uses the
//     workspace, so the two runners disagree about this).
//
// On 2026-12-18, reproducing the Dockerfile's module resolution exactly,
// **five of the seven service images could not be built**: iam, billing,
// messaging, subscriber and ran-control all failed with
//
//	missing go.sum entry for go.mod file; to add it:
//	        go mod download google.golang.org/protobuf
//
// esim and provision built fine, which is why it was not obvious — the two
// that worked are the two whose go.sum had most recently been regenerated.
//
// The mechanism: a go.sum entry has two lines per module, the zip hash
// (`<mod> <ver> h1:`) and the go.mod hash (`<mod> <ver>/go.mod h1:`). Go needs
// the second to read a dependency's own go.mod during version resolution. The
// dependency bumps had added the zip hashes and not the go.mod ones, and
// go.work.sum carried the missing halves — all 55 of its entries are `/go.mod`
// hashes and nothing else, which is precisely a record of what the per-module
// files lack. Every workspace-based command therefore passed.
//
// This test reads files outside its own module. `go test` does not invalidate
// its cache for those, so a stale `ok (cached)` is possible; the Makefile's
// test-unit target already passes -count=1, which is what makes this honest.
package modsum

import (
	"bufio"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// repoRoot walks up from this test file until it finds .env.example, matching
// lib-aerial-go/envaudit's convention.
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

// modules returns every directory under root holding a go.mod, found rather
// than listed: the Makefile's SERVICES variable is a list and a new service
// added without touching it would silently escape this guard.
func modules(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read %s: %v", root, err)
	}
	var mods []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, e.Name(), "go.mod")); err == nil {
			mods = append(mods, e.Name())
		}
	}
	if len(mods) < 2 {
		t.Fatalf("found %d modules under %s; the discovery walk is broken, not the repo", len(mods), root)
	}
	return mods
}

// requires parses the module paths and versions named by go.mod's require
// directives, both the single-line and the block form, direct and indirect.
func requires(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path) // #nosec G304 -- path is built from the repo walk above
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()

	out := map[string]string{}
	inBlock := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if i := strings.Index(line, "//"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		switch {
		case line == "require (":
			inBlock = true
			continue
		case inBlock && line == ")":
			inBlock = false
			continue
		case strings.HasPrefix(line, "require "):
			line = strings.TrimSpace(strings.TrimPrefix(line, "require "))
		case !inBlock:
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.HasPrefix(fields[1], "v") {
			continue
		}
		out[fields[0]] = fields[1]
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan %s: %v", path, err)
	}
	return out
}

// goModHashes returns the set of "<module> <version>" whose go.mod hash is
// recorded in go.sum. The zip hash is deliberately not collected: it was
// present for every module in the broken state, so a check that accepted it
// would have passed.
func goModHashes(t *testing.T, path string) map[string]bool {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- path is built from the repo walk above
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	out := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		ver, ok := strings.CutSuffix(fields[1], "/go.mod")
		if !ok {
			continue
		}
		out[fields[0]+" "+ver] = true
	}
	return out
}

// Every module required by a go.mod must have its go.mod hash in that same
// module's go.sum, with no help from go.work.sum. This is the invariant a
// GOWORK=off build needs, and it is the one that was false for five services.
func TestGoSumCarriesEveryRequiredGoModHash(t *testing.T) {
	root := repoRoot(t)
	mods := modules(t, root)

	checked := 0
	for _, mod := range mods {
		modDir := filepath.Join(root, mod)
		reqs := requires(t, filepath.Join(modDir, "go.mod"))
		if len(reqs) == 0 {
			t.Errorf("%s/go.mod declares no requires; the parser is wrong or the module is empty", mod)
			continue
		}
		have := goModHashes(t, filepath.Join(modDir, "go.sum"))

		var missing []string
		for path, ver := range reqs {
			// A replace directive pointing at a sibling directory needs no
			// hash; those are resolved from disk.
			if strings.HasPrefix(path, "github.com/amayabdaniel/aerial-ran-platform/") {
				continue
			}
			if !have[path+" "+ver] {
				missing = append(missing, path+" "+ver)
			}
			checked++
		}
		if len(missing) > 0 {
			t.Errorf("%s/go.sum is missing %d go.mod hash(es); `cd %s && GOWORK=off go mod download` adds them.\n"+
				"Until then `GOWORK=off go build ./cmd/server` fails, which is how Dockerfile.svc builds every image.\n"+
				"First few: %s", mod, len(missing), mod, strings.Join(missing[:min(3, len(missing))], ", "))
		}
	}

	// Discovery floor: if the require parser silently matched nothing, every
	// module above would pass with an empty set to check.
	if checked < 100 {
		t.Errorf("only %d (module, version) pairs were checked across %d modules; the require parser is not reading go.mod", checked, len(mods))
	}
}

// go.work.sum must not be the thing holding the build together. Any go.mod
// hash it carries that a module requiring that version lacks is a module that
// cannot be built standalone — which is the state this guard was written for,
// stated from the other direction so that a future bump landing only in
// go.work.sum fails here too.
func TestGoWorkSumIsNotLoadBearing(t *testing.T) {
	root := repoRoot(t)
	workSum := filepath.Join(root, "go.work.sum")
	if _, err := os.Stat(workSum); err != nil {
		t.Skip("no go.work.sum")
	}
	work := goModHashes(t, workSum)
	if len(work) == 0 {
		t.Skip("go.work.sum carries no go.mod hashes")
	}

	for _, mod := range modules(t, root) {
		modDir := filepath.Join(root, mod)
		reqs := requires(t, filepath.Join(modDir, "go.mod"))
		have := goModHashes(t, filepath.Join(modDir, "go.sum"))
		for path, ver := range reqs {
			key := path + " " + ver
			if work[key] && !have[key] {
				t.Errorf("%s requires %s and only go.work.sum has its go.mod hash; the workspace is covering for %s/go.sum", mod, key, mod)
			}
		}
	}
}
