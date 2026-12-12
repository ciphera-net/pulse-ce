package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strconv"
	"testing"
)

// The app's site look-up says what adding an address would do for a team (whether a site holds it, whether the team
// is at its limit), so only someone who may add a site may ask it. Its guards are the mount's, and the handler's own
// tests never pass through the mount: the session, the team, CSRF and the JSON body come with the protected group,
// and the permission is the route's first handler. This reads main.go, as the demo fence's replay does, and holds the
// look-up to exactly the registration of POST /sites: the same group, the same permission.
func TestSiteLookupInTheAppIsMountedBehindTheGuardsOfCreate(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	// path -> every registration of POST <path>, as "<the group> <its first handler>"
	registered := map[string][]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "POST" {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		path, err := strconv.Unquote(lit.Value)
		if err != nil || (path != "/sites" && path != "/sites/lookup") {
			return true
		}
		registered[path] = append(registered[path], types.ExprString(sel.X)+" "+types.ExprString(call.Args[1]))
		return true
	})
	const want = "protected requirePerm(permissions.SitesCreate)"
	for _, path := range []string{"/sites", "/sites/lookup"} {
		if got := registered[path]; len(got) != 1 || got[0] != want {
			t.Errorf("POST %s is registered as %q; want exactly one registration, %q", path, got, want)
		}
	}
}
