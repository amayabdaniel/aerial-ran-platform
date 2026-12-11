package runner

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// These two tests read ../../CLAUDE.md, which is OUTSIDE this module. Go's test
// cache keys on files read from within the module, so `go test ./runner/` can
// answer `ok (cached)` after CLAUDE.md changes and never look at the new text.
// `make test-unit` runs every module with `-race -count=1`, which is what makes
// these reliable; a bare `go test` run of this package is not a check on the doc.
//
// They exist because CLAUDE.md's middleware chain named three middlewares that
// were absent from the entire repo (secure, ratelimit, timeout) and placed
// tracing in a chain it was never part of, and its lib-aerial-go package list
// named six directories that did not exist. Nothing in the build or the tests
// could notice: a doc is not compiled.

func repoFile(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join("..", "..", name)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// normalizeMW reduces a chain token to a comparable form: case, separators and
// the optional-marker brackets the doc used around [auth] carry no meaning here.
func normalizeMW(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Trim(s, "[]")
	return strings.NewReplacer("_", "", "-", "", " ", "").Replace(s)
}

func TestCLAUDEMD_MiddlewareChainMatchesTheCode(t *testing.T) {
	doc := repoFile(t, "CLAUDE.md")

	// The chain line is the one arrow-separated line that mentions recover.
	var line string
	for _, l := range strings.Split(doc, "\n") {
		if strings.Contains(l, "→") && strings.Contains(strings.ToLower(l), "recover") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatal("no middleware chain line found in CLAUDE.md — if the chain moved, this test must move with it")
	}

	var documented []string
	for _, tok := range strings.Split(line, "→") {
		n := normalizeMW(tok)
		if n == "" || n == "handler" {
			continue
		}
		documented = append(documented, n)
	}

	var code []string
	for _, mw := range ChainOrder() {
		code = append(code, normalizeMW(mw))
	}

	if len(documented) != len(code) {
		t.Fatalf("CLAUDE.md documents %d middlewares %v, Handler applies %d %v",
			len(documented), documented, len(code), code)
	}
	for i := range code {
		if documented[i] != code[i] {
			t.Errorf("position %d: CLAUDE.md says %q, ChainOrder says %q\n  doc:  %v\n  code: %v",
				i, documented[i], code[i], documented, code)
		}
	}
}

func TestCLAUDEMD_LibPackageListMatchesTheDirectory(t *testing.T) {
	doc := repoFile(t, "CLAUDE.md")

	re := regexp.MustCompile(`Shared library: ` + "`" + `lib-aerial-go` + "`" + ` \(([^)]*)\)`)
	m := re.FindStringSubmatch(doc)
	if m == nil {
		t.Fatal(`no "Shared library: ` + "`lib-aerial-go`" + ` (...)" line found in CLAUDE.md`)
	}

	documented := map[string]bool{}
	for _, p := range strings.Split(m[1], ",") {
		if p = strings.TrimSpace(p); p != "" {
			documented[p] = true
		}
	}

	entries, err := os.ReadDir("..")
	if err != nil {
		t.Fatalf("read lib-aerial-go dir: %v", err)
	}
	actual := map[string]bool{}
	for _, e := range entries {
		// A package directory: a directory with at least one .go file, which
		// excludes testdata and any future non-Go asset directory.
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		files, err := filepath.Glob(filepath.Join("..", e.Name(), "*.go"))
		if err != nil || len(files) == 0 {
			continue
		}
		actual[e.Name()] = true
	}
	if len(actual) == 0 {
		t.Fatal("found no package directories in lib-aerial-go — the walker is wrong, not the doc")
	}

	// Both directions. A name in the doc that is not on disk is the defect that
	// was here (six of them); a package on disk that the doc omits is how the
	// list rots next.
	var phantom, missing []string
	for name := range documented {
		if !actual[name] {
			phantom = append(phantom, name)
		}
	}
	for name := range actual {
		// runner is the package these tests live in; it is a real package and
		// must be listed like any other.
		if !documented[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(phantom)
	sort.Strings(missing)

	if len(phantom) > 0 {
		t.Errorf("CLAUDE.md names lib-aerial-go packages that do not exist: %v", phantom)
	}
	if len(missing) > 0 {
		t.Errorf("lib-aerial-go packages missing from CLAUDE.md: %v", missing)
	}
}
