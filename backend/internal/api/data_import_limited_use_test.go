//go:build !community

// Cloud-only: the walk starts from Warden's /internal/admin surface, which only Cloud mounts (cmd/server/cloud.go);
// the Community Edition has no /internal routes. The cmd/ tools it also scans are the same code in both builds, so
// Cloud's run covers them for both.

package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The Limited Use boundary (design an internal note §3.9):
// data_imports and the imported_* tables are never read by /internal/admin or any operator tool.
// Imported GA4 rows are Google user data under Limited Use, and the other sources get the same
// rule by house choice, so nothing an operator can reach — Warden, through /internal/admin, or a
// cmd/ tool run by hand — may name these tables in its SQL. data_import_revocations (sealed
// credentials) is held to the same rule.
//
// 🔑 A STATIC CALL-GRAPH WALK, NOT A GREP OF THE HANDLER FILES. Admin handlers hold no SQL: they
// call *database.Client methods, which call helpers, which hold the SQL. So the walk:
//
//  1. marks every function in internal/database whose own SQL — string literals, or the
//     package-level constants it names — mentions one of the tables, then every function that
//     calls one of those, to a fixpoint ("tainted");
//  2. starts from every handler mounted on internalAdmin in cmd/server/main.go and follows every
//     identifier naming an internal/api function, failing on any that names a tainted database
//     function or holds such SQL itself;
//  3. scans every operator tool under cmd/ (all but server and migrate) the same way, one level
//     deep — a tool that reaches the tables through another internal package is not seen, which
//     is the limit of a check that does not type-check.
//
// Functions are matched by NAME across receivers, an over-approximation: it can make the guard
// stricter than the code, never looser. The controls at the end prove it can fail.

var limitedUseTables = regexp.MustCompile(`\b(data_imports|data_import_revocations|imported_(daily|monthly|acquisition|dimensions))\b`)

// goPackage is one package's functions (every receiver's methods merged by name) and the string
// literals of its package-level constants and variables.
type goPackage struct {
	funcs  map[string][]*ast.FuncDecl
	consts map[string]string
}

func parseGoPackage(t *testing.T, dir string) goPackage {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	pkg := goPackage{funcs: map[string][]*ast.FuncDecl{}, consts: map[string]string{}}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				pkg.funcs[d.Name.Name] = append(pkg.funcs[d.Name.Name], d)
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					var lits strings.Builder
					for _, v := range vs.Values {
						ast.Inspect(v, func(n ast.Node) bool {
							if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
								lits.WriteString(lit.Value)
							}
							return true
						})
					}
					for _, id := range vs.Names {
						pkg.consts[id.Name] += lits.String()
					}
				}
			}
		}
	}
	return pkg
}

// scan reports whether a function body's own SQL names a Limited Use table, and the identifiers
// it mentions.
func (p goPackage) scan(body ast.Node) (namesTables bool, idents map[string]bool) {
	idents = map[string]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BasicLit:
			if x.Kind == token.STRING && limitedUseTables.MatchString(x.Value) {
				namesTables = true
			}
		case *ast.Ident:
			idents[x.Name] = true
			if v, ok := p.consts[x.Name]; ok && limitedUseTables.MatchString(v) {
				namesTables = true
			}
		}
		return true
	})
	return namesTables, idents
}

// tainted is every function in the package whose SQL, or whose callees' SQL, names a table.
func (p goPackage) tainted() map[string]bool {
	out := map[string]bool{}
	calls := map[string]map[string]bool{}
	for name, decls := range p.funcs {
		calls[name] = map[string]bool{}
		for _, fn := range decls {
			if fn.Body == nil {
				continue
			}
			names, idents := p.scan(fn.Body)
			if names {
				out[name] = true
			}
			for id := range idents {
				if _, ok := p.funcs[id]; ok && id != name {
					calls[name][id] = true
				}
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for name, callees := range calls {
			if out[name] {
				continue
			}
			for c := range callees {
				if out[c] {
					out[name] = true
					changed = true
					break
				}
			}
		}
	}
	return out
}

// reach walks from roots through this package's functions and returns every way it reaches a
// Limited Use table: SQL of its own, or a call to a tainted database function.
func (p goPackage) reach(roots []string, dbTainted map[string]bool) []string {
	var hits []string
	seen := map[string]bool{}
	var visit func(name, via string)
	visit = func(name, via string) {
		if seen[name] {
			return
		}
		seen[name] = true
		for _, fn := range p.funcs[name] {
			if fn.Body == nil {
				continue
			}
			names, idents := p.scan(fn.Body)
			if names {
				hits = append(hits, via+name+": its own SQL names an imported-data table")
			}
			for id := range idents {
				if dbTainted[id] {
					hits = append(hits, via+name+" → database."+id)
				}
				if _, ok := p.funcs[id]; ok {
					visit(id, via+name+" → ")
				}
			}
		}
	}
	for _, r := range roots {
		visit(r, "")
	}
	sort.Strings(hits)
	return hits
}

// internalAdminHandlers returns every internal/api function named in an internalAdmin.<Method>(…)
// call in cmd/server/main.go — the whole /internal/admin surface, middleware included.
func internalAdminHandlers(t *testing.T) []string {
	t.Helper()
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	code := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(src), "")
	code = regexp.MustCompile(`(?m)//.*$`).ReplaceAllString(code, "")

	mount := regexp.MustCompile(`internalAdmin\.[A-Za-z]+\(`)
	apiCall := regexp.MustCompile(`\bapi\.(\w+)\(`)
	set := map[string]bool{}
	for _, loc := range mount.FindAllStringIndex(code, -1) {
		// * The mount's whole argument list, by balancing parentheses from its opening one.
		depth, end := 0, loc[1]-1
		for i := loc[1] - 1; i < len(code); i++ {
			if code[i] == '(' {
				depth++
			} else if code[i] == ')' {
				if depth--; depth == 0 {
					end = i
					break
				}
			}
		}
		for _, m := range apiCall.FindAllStringSubmatch(code[loc[1]:end], -1) {
			set[m[1]] = true
		}
	}
	var out []string
	for h := range set {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

func TestDataImportTablesAreUnreachableFromOperatorSurfaces(t *testing.T) {
	db := parseGoPackage(t, filepath.Join("..", "database"))
	apiPkg := parseGoPackage(t, ".")
	tainted := db.tainted()

	// Controls: the taint must see the import functions, and only them.
	for _, name := range []string{"ListDueDataImports", "GetDataImport", "SeverDataImportConnector", "ClaimDataImportRevocations", "SoftDeleteSite"} {
		if !tainted[name] {
			t.Fatalf("control: database.%s touches the imported-data tables but is not marked; the walk is blind", name)
		}
	}
	for _, name := range []string{"InsertAuditLog", "GetSiteByID", "ListOrganizationBilling"} {
		if _, exists := db.funcs[name]; !exists {
			t.Fatalf("control: database.%s no longer exists; pick another function that never touches imports", name)
		}
		if tainted[name] {
			t.Fatalf("control: database.%s is marked though it never touches imports; the walk is too coarse to mean anything", name)
		}
	}

	// Control: a path that DOES touch the tables — the erasure — must be caught through the
	// handler → database hop, or a clean admin result proves nothing.
	if hits := apiPkg.reach([]string{"InternalEraseUserHandler"}, tainted); len(hits) == 0 {
		t.Fatal("control: the erasure handler severs imports, yet the walk from it found nothing")
	}

	handlers := internalAdminHandlers(t)
	if len(handlers) < 20 {
		t.Fatalf("found %d /internal/admin handlers in main.go; the mount pattern is not seeing the surface", len(handlers))
	}
	for _, h := range []string{"AdminOrgAuditHandler", "AdminBotfilterOverviewHandler"} {
		if i := sort.SearchStrings(handlers, h); i == len(handlers) || handlers[i] != h {
			t.Fatalf("control: api.%s is mounted on internalAdmin but the parse missed it", h)
		}
	}
	for _, h := range handlers {
		if _, ok := apiPkg.funcs[h]; !ok {
			t.Fatalf("/internal/admin mounts api.%s, which the parse did not find", h)
		}
	}
	if hits := apiPkg.reach(handlers, tainted); len(hits) > 0 {
		t.Errorf("%d path(s) from /internal/admin reach analytics-import data, which operators must never read "+
			"(Limited Use, design §3.9):", len(hits))
		for _, h := range hits {
			t.Errorf("  %s", h)
		}
	}

	// Operator tools: every cmd/ binary but the server and the migrator.
	tools, err := os.ReadDir(filepath.Join("..", "..", "cmd"))
	if err != nil {
		t.Fatal(err)
	}
	scanned := 0
	for _, tool := range tools {
		if !tool.IsDir() || tool.Name() == "server" || tool.Name() == "migrate" {
			continue
		}
		pkg := parseGoPackage(t, filepath.Join("..", "..", "cmd", tool.Name()))
		var roots []string
		for name := range pkg.funcs {
			roots = append(roots, name)
		}
		scanned++
		if hits := pkg.reach(roots, tainted); len(hits) > 0 {
			t.Errorf("operator tool cmd/%s reaches analytics-import data (Limited Use, design §3.9): %v", tool.Name(), hits)
		}
	}
	if scanned < 10 {
		t.Fatalf("scanned %d operator tools under cmd/; the directory walk is not seeing them", scanned)
	}
	if !t.Failed() {
		t.Logf("%d database functions touch imported data; %d /internal/admin handlers and %d operator tools reach none",
			len(tainted), len(handlers), scanned)
	}
}
