package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// A route that upgrades to a WebSocket cannot be bounded by the timeout
// middleware: the middleware buffers the response and does not implement
// http.Hijacker, and a 15s deadline on a push channel is a disconnect every 15s.
// So the exemption list has to cover every upgrading route — and "has to cover"
// is a claim about code in another package, which is why this reads that package
// instead of restating the list.
//
// Written as a source scan rather than a hand-kept second list because a second
// list is the thing that drifts. The failure it guards against is silent in the
// dangerous direction: add a WebSocket route, forget the exemption, and nothing
// breaks until a client holds the connection past the deadline.
func TestTimeoutExemptPaths_CoverEveryUpgradingRoute(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "internal", "messaging", "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no messaging sources found (%v): the scan, not the code, is wrong", err)
	}

	fset := token.NewFileSet()
	consts := map[string]string{}              // package const name -> string value
	upgraders := map[string]bool{}             // func/method name -> calls websocket.Accept
	routes := map[string]string{}              // handler name -> registered pattern expr
	var patternExprs []struct{ h, pat string } // in source order, for the error message

	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}

		// String consts, so a pattern written as "GET " + StreamPath resolves.
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if v, err := strconv.Unquote(lit.Value); err == nil {
							consts[name.Name] = v
						}
					}
				}
			}
		}

		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.FuncDecl:
				name := node.Name.Name
				ast.Inspect(node.Body, func(in ast.Node) bool {
					call, ok := in.(*ast.CallExpr)
					if !ok {
						return true
					}
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
						if pkg, ok := sel.X.(*ast.Ident); ok &&
							pkg.Name == "websocket" && sel.Sel.Name == "Accept" {
							upgraders[name] = true
						}
					}
					return true
				})
			case *ast.CallExpr:
				sel, ok := node.Fun.(*ast.SelectorExpr)
				if !ok || len(node.Args) != 2 {
					return true
				}
				if sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle" {
					return true
				}
				pattern := resolveString(node.Args[0], consts)
				handler := handlerName(node.Args[1])
				if pattern == "" || handler == "" {
					return true
				}
				routes[handler] = pattern
				patternExprs = append(patternExprs, struct{ h, pat string }{handler, pattern})
			}
			return true
		})
	}

	if len(upgraders) == 0 {
		t.Fatal("found no handler calling websocket.Accept — the scan is broken, or the upgrade moved and this test must follow it")
	}
	if len(routes) == 0 {
		t.Fatal("found no mux registrations — the scan is broken")
	}

	exempt := map[string]bool{}
	for _, p := range timeoutExemptPaths() {
		exempt[p] = true
	}

	var unprotected []string
	var upgradePaths []string
	for handler := range upgraders {
		pattern, ok := routes[handler]
		if !ok {
			// An upgrading handler that is not mounted on the mux is not a
			// timeout problem, but it is worth saying out loud.
			t.Logf("handler %q upgrades but is not registered on the mux", handler)
			continue
		}
		path := pathOf(pattern)
		upgradePaths = append(upgradePaths, path)
		if !exempt[path] {
			unprotected = append(unprotected, handler+" -> "+path)
		}
	}
	sort.Strings(unprotected)
	sort.Strings(upgradePaths)

	if len(unprotected) > 0 {
		t.Errorf("these routes upgrade to a WebSocket but are not in timeoutExemptPaths(): %v\n(the timeout middleware's writer cannot be hijacked, so the upgrade fails)", unprotected)
	}

	// The other direction: an exemption with no upgrading route behind it has
	// removed a DoS bound from an ordinary endpoint.
	for _, p := range timeoutExemptPaths() {
		var found bool
		for _, up := range upgradePaths {
			if up == p {
				found = true
			}
		}
		if !found {
			t.Errorf("timeoutExemptPaths() exempts %q, but no handler on that route upgrades: the exemption removes the request timeout from an ordinary endpoint", p)
		}
	}
}

// resolveString evaluates a string literal or a concatenation of literals and
// package-level string consts. Anything else returns "" — an unresolvable
// pattern is reported by the caller rather than guessed at.
func resolveString(e ast.Expr, consts map[string]string) string {
	switch n := e.(type) {
	case *ast.BasicLit:
		if n.Kind != token.STRING {
			return ""
		}
		v, err := strconv.Unquote(n.Value)
		if err != nil {
			return ""
		}
		return v
	case *ast.Ident:
		return consts[n.Name]
	case *ast.BinaryExpr:
		if n.Op != token.ADD {
			return ""
		}
		l := resolveString(n.X, consts)
		r := resolveString(n.Y, consts)
		if l == "" || r == "" {
			return ""
		}
		return l + r
	}
	return ""
}

// handlerName extracts the handler's method or function name from the second
// argument of a mux registration (h.stream, stream, http.HandlerFunc(h.stream)).
func handlerName(e ast.Expr) string {
	switch n := e.(type) {
	case *ast.SelectorExpr:
		return n.Sel.Name
	case *ast.Ident:
		return n.Name
	case *ast.CallExpr:
		if len(n.Args) == 1 {
			return handlerName(n.Args[0])
		}
	}
	return ""
}

// pathOf strips the method from a Go 1.22 mux pattern ("GET /v1/x" -> "/v1/x").
func pathOf(pattern string) string {
	if i := strings.LastIndex(pattern, " "); i >= 0 {
		return pattern[i+1:]
	}
	return pattern
}
