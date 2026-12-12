package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// * testdata/audit_actions.txt is every action string literal this package
// * passes to InsertAuditLog (or one of its own wrappers) today — the set
// * PULSE-73's dashboard label map must cover. This test AST-scans the
// * package's own source for those calls and fails when what it finds
// * differs from the file, so a new action a handler starts writing cannot
// * go unlabelled without this test naming the gap.
// *
// * Whoever adds or removes a line here must add or remove the matching
// * label in the dashboard's action-label map (pulse-frontend,
// * lib/audit/actions.ts or wherever PULSE-73 lands it) in the SAME change —
// * this file only proves the two sides of PULSE-69/PULSE-73 haven't drifted
// * apart; it cannot see the frontend to prove the label itself exists.

// auditActionCallArgIndex names every function in this package that ends up
// writing an org_audit_log row, and the zero-based position of its action
// argument. InsertAuditLog is the sink everything else here calls,
// transitively; the other four are this package's own wrappers, tracked
// because a caller hands some of them a literal action string rather than
// the wrapper hardcoding one itself.
var auditActionCallArgIndex = map[string]int{
	"InsertAuditLog":            4, // ctx, orgID, actorID, actorEmail, action, resourceType, payload
	"auditGrant":                3, // ctx, gs, g, action, actorID, extra
	"writeGoalAudit":            2, // c, db, action, siteID, goalID, name
	"writeFunnelAudit":          2, // c, db, action, siteID, funnelID, name
	"writeSavedFilterAudit":     2, // c, db, action, siteID, savedFilterID, name
	"writeDashboardLayoutAudit": 2, // c, db, action, siteID
	"auditBillingAction":        4, // c, ctx, db, orgID, action, target, details
	"auditReport":               3, // c, db, site, action, payload
	"auditSiteConnection":       4, // ctx, db, orgID, actor, action, meta
}

func TestAuditActionsMatchTestdata(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not resolve this test file's own path")
	}
	dir := filepath.Dir(thisFile)

	found := map[string]bool{}
	fset := token.NewFileSet()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(dir, name)
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				name, ok := calledFuncName(call.Fun)
				if !ok {
					return true
				}
				idx, tracked := auditActionCallArgIndex[name]
				if !tracked || idx >= len(call.Args) {
					return true
				}
				for _, lit := range resolveAuditActionArg(call.Args[idx], fn.Body) {
					found[lit] = true
				}
				return true
			})
		}
	}

	want := readNonEmptyLines(t, filepath.Join(dir, "testdata", "audit_actions.txt"))

	got := make([]string, 0, len(found))
	for a := range found {
		got = append(got, a)
	}
	sort.Strings(got)

	if !equalStringSlices(got, want) {
		t.Errorf("actions this package writes to org_audit_log do not match testdata/audit_actions.txt.\n"+
			"got  (%d): %v\nwant (%d): %v\n"+
			"Update testdata/audit_actions.txt AND the dashboard's action-label map (PULSE-73) in the same change.",
			len(got), got, len(want), want)
	}
}

// calledFuncName returns the plain name of a call target — X.Name() as
// "Name", or Name() as "Name" — or false for anything else (a literal
// function value, an index expression, ...), which is never one of the
// tracked names anyway.
func calledFuncName(fun ast.Expr) (string, bool) {
	switch e := fun.(type) {
	case *ast.Ident:
		return e.Name, true
	case *ast.SelectorExpr:
		return e.Sel.Name, true
	default:
		return "", false
	}
}

// resolveAuditActionArg returns every string literal a tracked call's action
// argument could hold: the literal itself, or — for a bare identifier —
// every literal assigned to a variable of that name anywhere in the
// enclosing function body (the shape every create/disable-vs-enable and
// cancel-immediately-vs-at-period-end branch in this package uses). Anything
// else — a struct field such as an internal audit request's own Action, a
// function call, ... — is a dynamic value this test cannot enumerate and
// correctly does not try to: that action set is owned by the external
// caller, not this package's source.
func resolveAuditActionArg(arg ast.Expr, scope *ast.BlockStmt) []string {
	switch e := arg.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return nil
		}
		if v, err := strconv.Unquote(e.Value); err == nil {
			return []string{v}
		}
		return nil
	case *ast.Ident:
		var vals []string
		ast.Inspect(scope, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, lhs := range assign.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok || id.Name != e.Name || i >= len(assign.Rhs) {
					continue
				}
				lit, ok := assign.Rhs[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				if v, err := strconv.Unquote(lit.Value); err == nil {
					vals = append(vals, v)
				}
			}
			return true
		})
		return vals
	default:
		return nil
	}
}

func readNonEmptyLines(t *testing.T, path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var lines []string
	for _, l := range strings.Split(string(raw), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
