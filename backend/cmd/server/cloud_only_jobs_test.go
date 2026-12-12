package main

import (
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cloudOnlyStarts are the calls that start Ciphera's own operations. The Community Edition must never run them, so
// each is made only in a file the community build leaves out (//go:build !community: cloud.go), never in a file it
// compiles (main.go and every other file here, paid.go included, which the paid edition compiles) (Community Edition
// plan, Phase 1). The usage checker is the one that
// matters most: on a self-hosted install it would mark a team over the free plan's hard ceiling and ingest would drop
// its events.
var cloudOnlyStarts = []string{
	"usagechecker.NewUsageChecker",
	"installhealth.New",
	"dataquality.NewChecker",
	"inactivedeletion.Start",
	"jobs.StartIrisOutboxDrainer",
	"api.StartCEPingPurge",
	"jobs.NewBillingLifecycleWorker",
	"jobs.NewBillingOdooSyncWorker",
	"jobs.NewMollieBalanceSyncWorker",
	"jobs.StartInstallLooks",
}

func TestCloudOnlyJobsStartOnlyInCloud(t *testing.T) {
	want := map[string]bool{}
	for _, name := range cloudOnlyStarts {
		want[name] = true
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	inCloudOnly := map[string]int{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		cloudOnly := leftOutOfCommunityBuild(t, name, src)
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok && want[exprString(c.Fun)] {
				if cloudOnly {
					inCloudOnly[exprString(c.Fun)]++
				} else {
					t.Errorf("%s: %s is called in a file the community build compiles; the Community Edition would run it",
						fset.Position(c.Pos()), exprString(c.Fun))
				}
			}
			return true
		})
	}
	for _, name := range cloudOnlyStarts {
		if inCloudOnly[name] == 0 {
			t.Errorf("%s is no longer called in a Cloud-only file: update cloudOnlyStarts, or the guard checks nothing", name)
		}
	}
}

// leftOutOfCommunityBuild reports whether a file's //go:build line excludes it from every Community Edition build: the
// free one (the community tag) and the paid one (community and paid, plan §15). paid.go is left out of the free build
// only, so a Cloud-only start there would run in the paid edition.
func leftOutOfCommunityBuild(t *testing.T, name string, src []byte) bool {
	t.Helper()
	for _, line := range strings.Split(string(src), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "package ") {
			return false
		}
		if constraint.IsGoBuild(line) {
			expr, err := constraint.Parse(line)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			free := expr.Eval(func(tag string) bool { return tag == "community" })
			paid := expr.Eval(func(tag string) bool { return tag == "community" || tag == "paid" })
			return !free && !paid
		}
	}
	return false
}
