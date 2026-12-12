package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strconv"
	"testing"
)

// The two routes that change a site's address until its first visit are for whoever may edit that site. Their guards
// are the mount's, and the handlers' own tests never pass through the mount: the session, the team, CSRF, the JSON
// body and the demo site's fence come with the protected group, and the permission (with the role's grant for this
// site, which RequirePermission reads from the :id of the path) is each route's first handler. This reads main.go
// and holds both to exactly that: one registration each, on the protected group, behind sites.edit.
func TestSiteAddressRoutesAreMountedBehindTheRightToEditTheSite(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	want := map[string]string{
		"POST /sites/:id/address/lookup": "protected requirePerm(permissions.SitesEdit)",
		"PUT /sites/:id/address":         "protected requirePerm(permissions.SitesEdit)",
	}
	// "<METHOD> <path>" -> every registration of it, as "<the group> <its first handler>"
	registered := map[string][]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		path, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		key := sel.Sel.Name + " " + path
		if _, watched := want[key]; watched {
			registered[key] = append(registered[key], types.ExprString(sel.X)+" "+types.ExprString(call.Args[1]))
		}
		return true
	})
	for key, guard := range want {
		if got := registered[key]; len(got) != 1 || got[0] != guard {
			t.Errorf("%s is registered as %q; want exactly one registration, %q", key, got, guard)
		}
	}
}
