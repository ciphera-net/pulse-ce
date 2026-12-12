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

// The setup link email's route and its guard, which are the mount's: the handler's own tests never pass through it.
// This reads main.go and paid.go (the route is an email, so a paid feature of the self-hosted editions since the
// pre-launch batch of 10-12-2026: paid.go mounts it, on the group main.go hands it) and holds the route to exactly one
// registration, on the protected group (the session, the team, CSRF, the JSON content type and the demo site's fence
// come with it), with sites.edit as its first handler: the right the setup screen needs to act on a site ("Check now",
// the platform pick), which RequirePermission checks together with a site-scoped role's grant for the :id of the path.
// Its last handler is SetupLinkEmailHandler, handed the dashboard's origin (cfg.FrontendURL), never PULSE_APP_URL,
// which is the API host. And main.go hands paid.go the protected group itself.
//
// MUST FAIL ON: the route without sites.edit (or with another permission), a second registration of it, another group,
// another handler or another origin for the link.
func TestSetupLinkRouteIsMountedWithItsGuard(t *testing.T) {
	fset := token.NewFileSet()
	const path = "/sites/:id/setup-link"
	var registrations []string
	handedTheGroup := 0
	for _, name := range []string{"main.go", "paid.go"} {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && name == "main.go" &&
				types.ExprString(call.Fun) == "paid.mountSetupLinkEmail" && len(call.Args) > 0 &&
				types.ExprString(call.Args[0]) == "protected" {
				handedTheGroup++
			}
			return true
		})
		registrations = append(registrations, setupLinkRegistrations(f, path)...)
	}
	const want = "POST protected requirePerm(permissions.SitesEdit) | api.SetupLinkEmailHandler(db, rdb, cfg.FrontendURL)"
	if len(registrations) != 1 || registrations[0] != want {
		t.Errorf("%s is registered as %q; want exactly one registration, %q", path, registrations, want)
	}
	if handedTheGroup != 1 {
		t.Errorf("main.go calls paid.mountSetupLinkEmail(protected, ...) %d times; want once, with the protected group",
			handedTheGroup)
	}
}

// setupLinkRegistrations is every call in f that registers path, as "METHOD group | handlers".
func setupLinkRegistrations(f *ast.File, path string) []string {
	var registrations []string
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
		p, err := strconv.Unquote(lit.Value)
		if err != nil || p != path {
			return true
		}
		args := make([]string, 0, len(call.Args)-1)
		for _, a := range call.Args[1:] {
			args = append(args, types.ExprString(a))
		}
		registrations = append(registrations, sel.Sel.Name+" "+types.ExprString(sel.X)+" "+strings.Join(args, " | "))
		return true
	})
	return registrations
}
