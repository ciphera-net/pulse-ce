package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

// A site's picture right after it is added or its address changes (api.SitePictureTrigger): the handlers' own tests
// never pass through main.go, so this reads it. The trigger is built once, from the capture sweep that draws the
// pictures, Redis that counts them and the setup flow's beta that says which teams get one (ruling R63), and both
// routes are handed that one trigger. Built nowhere else, it is nil
// without a Lighthouse runner, and both routes then ask for nothing (the sweep's next round draws the site).
func TestSitePictureTriggerIsBuiltFromTheSweepAndHandedToBothRoutes(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	var built []string
	handlers := map[string][]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && id.Name == "sitePictureTrigger" && i < len(x.Rhs) {
					built = append(built, types.ExprString(x.Rhs[i]))
				}
			}
		case *ast.CallExpr:
			name := types.ExprString(x.Fun)
			if name == "api.CreateSiteHandler" || name == "api.ChangeSiteAddressHandler" {
				last := ""
				if len(x.Args) > 0 {
					last = types.ExprString(x.Args[len(x.Args)-1])
				}
				handlers[name] = append(handlers[name], last)
			}
		}
		return true
	})
	if len(built) != 1 || built[0] != "api.NewSitePictureTrigger(captureSweep, rdb, api.SetupFlowTeams(featureFlags))" {
		t.Errorf("sitePictureTrigger is assigned %v; want once, api.NewSitePictureTrigger(captureSweep, rdb, api.SetupFlowTeams(featureFlags))", built)
	}
	for _, name := range []string{"api.CreateSiteHandler", "api.ChangeSiteAddressHandler"} {
		if got := handlers[name]; len(got) != 1 || got[0] != "sitePictureTrigger" {
			t.Errorf("%s is called %d time(s), its last argument %v; want once, with sitePictureTrigger", name, len(got), got)
		}
	}
}
