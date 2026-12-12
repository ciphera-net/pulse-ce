//go:build community && !paid

package main

import (
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// freeEditionRefusedPaths are the paths the free Community Edition must never mount (rulings of 10-12-2026, the
// pre-launch batch): it sends no email, and Search Console and Bing are paid features of the self-hosted editions, as
// the CDN is. The account flows by email are internal/ceauth's (TestCommunityFreeMountsNoEmailRoute there).
var freeEditionRefusedPaths = []string{
	// * Search Console and Bing: the connections, their data, the rebuilt Search page's reads and the OAuth callback.
	"/integrations/gsc", "/integrations/bing", "/gsc/", "/bing/",
	// * Email: the notification settings and the setup link by email.
	"/api/v1/notifications", "/setup-link",
}

// routeMethods are the gin calls that register a route or a group under a path.
var routeMethods = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true,
	"OPTIONS": true, "Any": true, "Handle": true, "Group": true}

// TestCommunityFreeMountsNoEmailOrSearchRoute reads every file of the server the free Community Edition compiles (its
// build constraint evaluated for the community tag alone) and refuses a route or group registered under an email or
// Search path. main() cannot run without Postgres and ClickHouse, so this reads the source, the convention of
// routes_permission_guard_test.go; TestCommunityBoot asks the running server the same paths, and each answers 404.
//
// MUTATION CHECK: move mountSearch's body or mountSetupLinkEmail's route into main.go (or into free.go), and it fails.
func TestCommunityFreeMountsNoEmailOrSearchRoute(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	read, routes := 0, 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if !compiledInFreeEdition(t, name, src) {
			continue
		}
		read++
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !routeMethods[sel.Sel.Name] {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			path, err := strconv.Unquote(lit.Value)
			if err != nil || !strings.HasPrefix(path, "/") {
				return true
			}
			routes++
			for _, refused := range freeEditionRefusedPaths {
				if strings.Contains(path, refused) {
					t.Errorf("%s: %s(%q) registers a path of email or Search Console and Bing, which the free edition "+
						"does not have", fset.Position(call.Pos()), sel.Sel.Name, path)
				}
			}
			return true
		})
	}
	// * Liveness: the scan must still see main.go and its routes, or a pass reads nothing.
	if read < 5 || routes < 80 {
		t.Fatalf("read %d files and %d route registrations: the scan is not looking where it thinks it is", read, routes)
	}
}

// compiledInFreeEdition reports whether a file's //go:build line admits the free Community Edition (the community tag
// alone). A file with no build line is compiled in every edition.
func compiledInFreeEdition(t *testing.T, name string, src []byte) bool {
	t.Helper()
	for _, line := range strings.Split(string(src), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "package ") {
			return true
		}
		if constraint.IsGoBuild(line) {
			expr, err := constraint.Parse(line)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return expr.Eval(func(tag string) bool { return tag == "community" })
		}
	}
	return true
}
