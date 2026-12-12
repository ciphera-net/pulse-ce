package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strconv"
	"strings"
	"testing"
)

// "Connect to Pulse" in the WordPress plugin (an internal note): main()
// cannot run without Postgres and ClickHouse, so this reads main.go, as the other mount tests do.
//
//   - The surface is mounted exactly once, by its own function, and not inside the MCP surface: mcp-disabled must not
//     stop it (B1). Its routes, their chains and its kill switch are internal/api's TestWordPressConnectSurfaceIsOneFlag.
//   - A site's connections (B8) are registered once each, on the protected group (the session, the team, CSRF and the
//     demo-site fence come with it), behind integrations.manage as their first handler.
//   - The purge of revoked connections (B7) is started.
func TestWordPressConnectIsMountedOnceWithItsGuards(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	mounts := 0
	registered := map[string][]string{} // "METHOD path" -> "<group> <first handler>"
	purger := false
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fn := types.ExprString(call.Fun); {
		case fn == "api.MountWordPressConnect":
			mounts++
		case fn == "retention.NewSiteConnectionsPurger":
			purger = true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		path, err := strconv.Unquote(lit.Value)
		if err != nil || !strings.HasPrefix(path, "/sites/:id/connections") {
			return true
		}
		key := sel.Sel.Name + " " + path
		registered[key] = append(registered[key], types.ExprString(sel.X)+" "+types.ExprString(call.Args[1]))
		return true
	})
	if mounts != 1 {
		t.Errorf("api.MountWordPressConnect is called %d times in main.go, want once", mounts)
	}
	if !purger {
		t.Error("main.go does not start retention.NewSiteConnectionsPurger: revoked connections would never be deleted")
	}
	const want = "protected requirePerm(permissions.IntegrationsManage)"
	for _, route := range []string{"GET /sites/:id/connections", "DELETE /sites/:id/connections/:connection_id"} {
		if got := registered[route]; len(got) != 1 || got[0] != want {
			t.Errorf("%s is registered as %q; want exactly one registration, %q", route, got, want)
		}
	}
	if len(registered) != 2 {
		t.Errorf("site connection routes registered: %v", registered)
	}
}
