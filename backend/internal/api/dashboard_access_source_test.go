package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// dashboardSourceFiles is EVERY non-test .go file in this package.
//
// 🔑 It used to be a hardcoded five-entry list, which made this guard exactly the kind of
// check its own doc comment warns about: "the IDOR handler test can only cover the
// handlers someone remembered to list". A new handler file — visitors.go was the one that
// exposed this — could use verifySiteAccess and the scan would never look at it, reporting
// green while a public site's per-visitor trails were readable cross-tenant.
//
// Reading the directory means the next new file is covered on the day it is written, by
// nobody having to remember anything.
func dashboardSourceFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	var files []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files = append(files, name)
	}
	if len(files) < 20 {
		t.Fatalf("only found %d source files in %s — the scan is not seeing the package", len(files), mustAbs(t))
	}
	sort.Strings(files)
	return files
}

func mustAbs(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(".")
	if err != nil {
		return "."
	}
	return p
}

// TestOnlyShareHandlersUseVerifySiteAccess is the mutation-proof statement of the F3
// fix: on the dashboard read path, verifySiteAccess (which grants a public site to any
// authenticated caller via the is_public fall-through) may appear in EXACTLY the four
// anonymous share handlers, and everything else must be member-strict via
// verifySiteOwnership.
//
// The IDOR handler test can only cover the handlers someone remembered to list; this
// scans the source, so reverting ANY of the 31 switched handlers to verifySiteAccess —
// or adding a new read handler that uses it outside the four — fails here, and so does
// a new handler added next by someone who never read this file. It is the same
// "make the property unrepresentable, don't maintain a list" discipline the shared
// ParseFilters refusal already uses.
//
// 30-08-2026: the FILE list is now read from the directory too (dashboardSourceFiles).
// It was five hardcoded names, so the guard had the very hole it exists to close —
// a handler in a sixth file was invisible to it.
func TestOnlyShareHandlersUseVerifySiteAccess(t *testing.T) {
	// The handlers that legitimately back the anonymous share surface — one
	// per entry of PublicSharePaths, and growing this list carries the same
	// burden as growing that one (its 🔴 header: a privacy decision, not a
	// routing one).
	allowed := map[string]bool{
		"GetStatsHandler":      true,
		"GetRealtimeHandler":   true,
		"GetDailyStatsHandler": true,
		"GetDashboardHandler":  true,
		// 02-09-2026, the fifth route: the page-preview's anonymous twin. The
		// capture is a screenshot of the site's own public page — it describes
		// the site, never a visitor (full reasoning on
		// PublicShareRoutes.PagePreview and the handler itself).
		"PublicPagePreviewHandler": true,
	}

	files := dashboardSourceFiles(t)

	var offenders []string
	fset := token.NewFileSet()
	for _, file := range files {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			uses := false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "verifySiteAccess" {
					uses = true
				}
				return true
			})
			if uses && !allowed[fn.Name.Name] {
				offenders = append(offenders, file+":"+fn.Name.Name)
			}
		}
	}

	if len(offenders) > 0 {
		sort.Strings(offenders)
		t.Errorf("verifySiteAccess (the is_public fall-through) is used outside the four share handlers — a public site's data is readable cross-tenant from these:\n  %v\nSwitch them to verifySiteOwnership, or if one genuinely belongs on the anonymous share surface, add it to `allowed` and to PublicSharePaths deliberately.", offenders)
	}
}

// TestAllFourShareHandlersStillUseVerifySiteAccess is the other half: the four share
// handlers MUST keep verifySiteAccess, or the anonymous share page (and the public
// share link) loses its is_public grant and 403s for legitimate anonymous viewers.
func TestAllFourShareHandlersStillUseVerifySiteAccess(t *testing.T) {
	want := []string{"GetDailyStatsHandler", "GetDashboardHandler", "GetRealtimeHandler", "GetStatsHandler"}

	found := map[string]bool{}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "stats.go", nil, 0)
	if err != nil {
		t.Fatalf("parse stats.go: %v", err)
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "verifySiteAccess" {
					found[fn.Name.Name] = true
				}
			}
			return true
		})
	}
	for _, name := range want {
		if !found[name] {
			t.Errorf("%s no longer calls verifySiteAccess — the anonymous share surface loses its is_public grant and will 403 legitimate viewers", name)
		}
	}
}
