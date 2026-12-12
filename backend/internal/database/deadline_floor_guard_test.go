package database_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const (
	deadlineFloorSetter = "SetDeadlineFloorForTests"
	dbtestingImportPath = "github.com/ciphera/pulse-backend/internal/database/dbtesting"
	dbtestingDir        = "internal/database/dbtesting"
)

// TestNoBinaryRaisesTheDeadlineFloor holds database.SetDeadlineFloorForTests to test processes.
//
// WHAT GOES WRONG WITHOUT IT. The floor raises every query deadline of the process it is set in. A
// binary (cmd/server, a CLI) that called it, directly or by importing dbtesting (whose init sets it
// when TEST_DATABASE_URL is present), would quietly stretch production's 3-12 s budgets to 30 s:
// nothing fails, requests just hold connections ten times longer.
//
// So, across every non-test Go file of the module:
//   - SetDeadlineFloorForTests is referenced only by its declaration and by internal/database/dbtesting;
//   - internal/database/dbtesting is imported by no non-test file outside itself.
//
// _test.go files may do both: they never reach a binary.
func TestNoBinaryRaisesTheDeadlineFloor(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", root, err)
	}
	var offences []string
	scanned, allowed := 0, 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "vendor", "node_modules", "testdata", ".git", ".worktrees":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		off, ok, err := deadlineFloorOffences(filepath.ToSlash(rel), src)
		if err != nil {
			return err
		}
		scanned++
		allowed += ok
		offences = append(offences, off...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 300 {
		t.Fatalf("only %d non-test Go files scanned under %s — the walk is not looking where it thinks it is and would pass vacuously", scanned, root)
	}
	if allowed == 0 {
		t.Fatalf("no reference to %s found in %s — the scan cannot see the one call it must allow, so it would not see an offending one either", deadlineFloorSetter, dbtestingDir)
	}
	sort.Strings(offences)
	for _, o := range offences {
		t.Error(o)
	}
	if len(offences) > 0 {
		t.Errorf("%d non-test reference(s) could raise a binary's query deadlines. %s is for test processes only: call it "+
			"from a _test.go file, or use dbtesting.WithoutDeadlineFloor / dbtesting's own init, and never import dbtesting "+
			"from non-test code.", len(offences), deadlineFloorSetter)
	}
}

// TestTheDeadlineFloorGuardCatchesWhatItMust is the guard on the guard: every shape it exists for,
// with the verdict it must reach.
func TestTheDeadlineFloorGuardCatchesWhatItMust(t *testing.T) {
	for _, tc := range []struct {
		name, path, src   string
		offences, allowed int
	}{
		{"a binary calls the setter", "cmd/tool/main.go",
			"package main\nimport \"x/database\"\nfunc main() { database.SetDeadlineFloorForTests(0) }\n", 1, 0},
		{"a binary takes the setter as a value", "cmd/tool/main.go",
			"package main\nimport \"x/database\"\nvar f = database.SetDeadlineFloorForTests\n", 1, 0},
		{"package database calls its own setter", "internal/database/x.go",
			"package database\nfunc init() { SetDeadlineFloorForTests(1) }\n", 1, 0},
		{"a binary imports dbtesting", "cmd/tool/main.go",
			"package main\nimport _ \"" + dbtestingImportPath + "\"\n", 1, 0},
		{"a library imports dbtesting", "internal/api/x.go",
			"package api\nimport dbt \"" + dbtestingImportPath + "\"\nvar _ = dbt.DeadlineFloor\n", 1, 0},
		{"dbtesting itself", dbtestingDir + "/deadline_floor.go",
			"package dbtesting\nimport \"x/database\"\nfunc init() { database.SetDeadlineFloorForTests(1) }\n", 0, 1},
		{"the declaration", "internal/database/timeout.go",
			"package database\nimport \"time\"\nfunc SetDeadlineFloorForTests(d time.Duration) time.Duration { return d }\n", 0, 0},
		{"a comment naming the setter", "cmd/tool/main.go",
			"package main\n// SetDeadlineFloorForTests is never called here.\nfunc main() {}\n", 0, 0},
		{"a test file", "cmd/tool/main_test.go",
			"package main\nimport \"x/database\"\nfunc init() { database.SetDeadlineFloorForTests(1) }\n", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			off, allowed, err := deadlineFloorOffences(tc.path, []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			if len(off) != tc.offences || allowed != tc.allowed {
				t.Errorf("offences = %d %q, allowed = %d; want %d offences, %d allowed", len(off), off, allowed, tc.offences, tc.allowed)
			}
		})
	}
}

// deadlineFloorOffences reports every reference in one file (path relative to the module root,
// slash-separated) that could put the test floor into a binary, and how many references it allowed
// (dbtesting's own). A _test.go file has none by definition.
func deadlineFloorOffences(path string, src []byte) (offences []string, allowed int, err error) {
	if strings.HasSuffix(path, "_test.go") {
		return nil, 0, nil
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, 0, err
	}
	inDBTesting := strings.HasPrefix(path, dbtestingDir+"/")
	for _, imp := range f.Imports {
		p, uerr := strconv.Unquote(imp.Path.Value)
		if uerr == nil && p == dbtestingImportPath && !inDBTesting {
			offences = append(offences, fset.Position(imp.Pos()).String()+": non-test code imports dbtesting, whose init sets the deadline floor")
		}
	}
	var declared *ast.Ident
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == deadlineFloorSetter {
			declared = fd.Name
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || id.Name != deadlineFloorSetter || id == declared {
			return true
		}
		if inDBTesting {
			allowed++
			return true
		}
		offences = append(offences, fset.Position(id.Pos()).String()+": "+deadlineFloorSetter+" referenced by non-test code")
		return true
	})
	return offences, allowed, nil
}
