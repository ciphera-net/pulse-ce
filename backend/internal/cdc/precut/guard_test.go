package precut_test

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

// ─── Nothing in production reaches the pre-cut watermark (Phase 4 step 8) ───────────────────────────
//
// Since pulse-cdc's retirement nothing writes pulse.cdc_state, and the ingest writer's watermark is the
// only freshness signal production has; the production table is dropped. A production reference to
// either would wait on a watermark that never moves (a frozen dashboard, a builder that never builds) or
// fail on a table that is gone. So, outside this package and outside _test.go files, no Go file may:
//
//   - name WatermarkCDC (the old chdash source) or cdc_state, in an identifier or a string literal (a
//     comment recounting the history is not a reference);
//   - import this package (test support, like internal/database/dbtesting);
//
// and no .sql file may mention cdc_state (the production schema: internal/cdc/schema.sql, which
// cmd/clickhouse-schema applies to a fresh ClickHouse).

const thisPackage = "github.com/ciphera/pulse-backend/internal/cdc/precut"

// moduleRoot is the directory holding go.mod, found upward from the test's working directory.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test's directory")
		}
		dir = parent
	}
}

// preCutReferences lists every reference in one Go source: identifiers and string literals naming
// WatermarkCDC or cdc_state, and imports of this package. Comments are not looked at.
func preCutReferences(fset *token.FileSet, f *ast.File) []string {
	var out []string
	for _, imp := range f.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err == nil && p == thisPackage {
			out = append(out, fset.Position(imp.Pos()).String()+": imports "+thisPackage)
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			if x.Name == "WatermarkCDC" || x.Name == "cdc_state" {
				out = append(out, fset.Position(x.Pos()).String()+": names "+x.Name)
			}
		case *ast.BasicLit:
			if x.Kind == token.STRING && (strings.Contains(x.Value, "cdc_state") || strings.Contains(x.Value, "WatermarkCDC")) {
				out = append(out, fset.Position(x.Pos()).String()+": a string literal names cdc_state")
			}
		}
		return true
	})
	return out
}

// TestNothingInProductionReachesThePreCutWatermark walks every production file of the module.
func TestNothingInProductionReachesThePreCutWatermark(t *testing.T) {
	root := moduleRoot(t)
	own, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	goFiles, sqlFiles := 0, 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "vendor", ".git", "testdata", "node_modules":
				return filepath.SkipDir
			}
			if path == own {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		switch {
		case strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go"):
			goFiles++
			fset := token.NewFileSet()
			f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if perr != nil {
				return perr
			}
			for _, r := range preCutReferences(fset, f) {
				found = append(found, strings.TrimPrefix(r, root+string(filepath.Separator)))
			}
		case strings.HasSuffix(path, ".sql"):
			sqlFiles++
			b, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			if strings.Contains(string(b), "cdc_state") {
				found = append(found, rel+": mentions cdc_state")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if goFiles < 500 || sqlFiles < 100 {
		t.Fatalf("the walk read %d Go and %d SQL files: it is not looking where it thinks it is, and would pass vacuously", goFiles, sqlFiles)
	}
	sort.Strings(found)
	for _, f := range found {
		t.Errorf("%s — production must not reach the pre-cut watermark: readers and the builder wait on the ingest writer's "+
			"watermark only, and pulse.cdc_state is dropped (Phase 4 step 8). Test fixtures use internal/cdc/precut from _test.go files", f)
	}
}

// TestThePreCutGuardSeesEveryKindOfReference is the guard on the guard: a synthetic source holding each
// kind of reference, and one only quoting the table in a comment, yields exactly the references.
func TestThePreCutGuardSeesEveryKindOfReference(t *testing.T) {
	src := "package p\n\nimport (\n\t\"context\"\n\n\t\"" + thisPackage + "\"\n)\n\n" +
		"// A comment recounting pulse.cdc_state and WatermarkCDC is history, not a reference.\n" +
		"const q = `SELECT commit_time FROM pulse.cdc_state FINAL`\n" +
		"var src = chdash.WatermarkCDC\n" +
		"func f(ctx context.Context) { _ = precut.Watermark }\n"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	got := preCutReferences(fset, f)
	if len(got) != 3 {
		t.Fatalf("found %d references %v; want 3 (the import, the string literal, the identifier), never the comment", len(got), got)
	}
}
