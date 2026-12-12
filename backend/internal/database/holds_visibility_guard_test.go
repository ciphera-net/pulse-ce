package database_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestEveryVisibilityReadExcludesHeldSessions enumerates the statements instead of trusting a list
// (Phase 3 read switch, design 09-10-2026-phase3-conviction-holds-design.md §6.1).
//
// WHAT GOES WRONG WITHOUT IT. A convicted session is hidden whole since the switch: every analytics
// read drops every row of a held session, on both engines. A statement that still filters only on
// the per-row mark shows the session's unmarked rows (in production: pageviews that arrived after
// the conviction) — and if it is one of the per-day state builders or a rollup writer, it freezes
// them into a number every other surface disagrees with.
//
// So the rule is mechanical. A Postgres SQL literal that carries `cerberus_verdict_id IS NULL` must
// compose HeldSessionsExcludedPG in the SAME Go statement, at least once per occurrence. A ClickHouse
// literal must not carry the per-row predicate at all (Phase 4 §4A.15: the held set is the only
// conviction record a ClickHouse read filters on): it composes database.MarkedRowsExcludedCH(q), which
// renders the per-row filter only under CERBERUS_HOLDS_VISIBILITY=off, immediately followed by
// HeldSessionsExcludedCH(q, scope) — the two in pairs, so neither mode can lose its half. Either way, a
// literal that does neither says in the SQL why it does not:
//
//	-- holds-visibility-exempt: <reason>
//
// Exempt by design: DETECTORS (they read the arrival stream and decide which rows to convict), WRITERS
// (they set and clear the marks), the ATTRIBUTION readers that read verdict ids (escape audit, output
// watch, the operator console), and ingest's identity anchor. A literal that is only a predicate
// fragment (no FROM) is held to the same rule: it is composed into statements that are.
func TestEveryVisibilityReadExcludesHeldSessions(t *testing.T) {
	files := holdsGuardSourceFiles(t, "..", "../../cmd")
	var offenders []string
	checked := 0
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		off, n, err := holdsGuardScan(f, src)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		checked += n
		offenders = append(offenders, off...)
	}
	// * 74 since the previous bot filter's code was deleted (26-11-2026); its detector reads were the rest.
	if checked < 70 {
		t.Fatalf("only %d visibility literals were found — the scan is not looking where it thinks it is and would pass vacuously", checked)
	}
	sort.Strings(offenders)
	for _, o := range offenders {
		t.Errorf("%s", o)
	}
	if len(offenders) > 0 {
		t.Errorf("%d statement(s) break the visibility rule. ClickHouse: no `cerberus_verdict_id IS NULL` in the "+
			"literal; compose database.MarkedRowsExcludedCH(q) + database.HeldSessionsExcludedCH(q, scope), in "+
			"pairs. Postgres: compose database.HeldSessionsExcludedPG(q) in the same Go statement as the literal, "+
			"once per `cerberus_verdict_id IS NULL`. Or add `-- holds-visibility-exempt: <reason>` to the SQL if it "+
			"is a detector, a writer or an attribution reader.", len(offenders))
	}
	t.Logf("checked %d visibility literals across %d files", checked, len(files))
}

// TestTheHoldsGuardCatchesWhatItMust is the guard on the guard: each shape it exists for, in one
// synthetic file, with the verdict it must reach.
func TestTheHoldsGuardCatchesWhatItMust(t *testing.T) {
	src := []byte("package p\n\n" +
		"// A comment quoting `SELECT 1 FROM events WHERE cerberus_verdict_id IS NULL` is not a statement.\n" +
		"func chMissing() string { return `SELECT 1 FROM pulse.events FINAL WHERE site_id = {site_id:UUID} AND cerberus_verdict_id IS NULL` }\n" +
		"func chRawMark() string { return `SELECT 1 FROM pulse.events FINAL WHERE site_id = {site_id:UUID} AND cerberus_verdict_id IS NULL` + database.HeldSessionsExcludedCH(\"\", database.HoldsScopeSite) }\n" +
		"func chOK() string { return `SELECT 1 FROM pulse.events FINAL WHERE site_id = {site_id:UUID}` + database.MarkedRowsExcludedCH(\"\") + database.HeldSessionsExcludedCH(\"\", database.HoldsScopeSite) }\n" +
		"func chMarkUnpaired() string { return `SELECT 1 FROM pulse.events FINAL WHERE site_id = {site_id:UUID}` + MarkedRowsExcludedCH(\"\") }\n" +
		"func chHeldOnly() string { return `SELECT 1 FROM pulse.events FINAL WHERE site_id = {site_id:UUID}` + HeldSessionsExcludedCH(\"\", HoldsScopeSite) }\n" +
		"func chHeldUnpaired() string { return `SELECT 1 FROM pulse.events FINAL WHERE site_id = {site_id:UUID}` + MarkedRowsExcludedCH(\"\") + HeldSessionsExcludedCH(\"\", HoldsScopeSite) + ` UNION ALL SELECT 1 FROM pulse.events FINAL WHERE site_id = {site_id:UUID}` + HeldSessionsExcludedCH(\"\", HoldsScopeSite) }\n" +
		"func pgWrongEngine() string { return `SELECT 1 FROM events WHERE site_id = $1 AND cerberus_verdict_id IS NULL` + HeldSessionsExcludedCH(\"\", HoldsScopeSite) }\n" +
		"func pgOK() string { return `SELECT 1 FROM events e WHERE e.site_id = $1 AND e.cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG(\"e.\") }\n" +
		"func exempt() string { return `-- holds-visibility-exempt: DETECTOR.\nSELECT 1 FROM events WHERE cerberus_verdict_id IS NULL` }\n" +
		"func commentOnly() string { return `-- a cerberus_verdict_id IS NULL filter here would hide them\nSELECT 1 FROM events WHERE cerberus_verdict_id IS NOT NULL` }\n" +
		"func otherStatement() string { q := `x AND cerberus_verdict_id IS NULL`; return q + HeldSessionsExcludedCH(\"\", HoldsScopeSite) }\n")
	offenders, checked, err := holdsGuardScan("synthetic.go", src)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	got := map[string]bool{}
	for _, o := range offenders {
		for _, fn := range []string{"chMissing", "chRawMark", "chOK", "chMarkUnpaired", "chHeldOnly", "chHeldUnpaired", "pgWrongEngine", "pgOK", "exempt", "commentOnly", "otherStatement"} {
			if strings.Contains(o, "func "+fn+"(") {
				got[fn] = true
			}
		}
	}
	want := map[string]bool{"chMissing": true, "chRawMark": true, "chMarkUnpaired": true, "chHeldOnly": true, "chHeldUnpaired": true, "pgWrongEngine": true, "otherStatement": true}
	for fn, w := range want {
		if got[fn] != w {
			t.Errorf("%s: offender = %v, want %v (offenders: %q)", fn, got[fn], w, offenders)
		}
	}
	for fn := range got {
		if !want[fn] {
			t.Errorf("%s reported, but it composes the fragment, is exempt or has no predicate outside a comment (offenders: %q)", fn, offenders)
		}
	}
	if checked != 9 {
		t.Errorf("checked %d, want 9: six literals carrying the predicate (the comment and the IS NOT NULL literal carry none; the exempt one counts) and three statements composing MarkedRowsExcludedCH", checked)
	}
}

func holdsGuardSourceFiles(t *testing.T, roots ...string) []string {
	t.Helper()
	seen := map[string]bool{}
	var files []string
	for _, root := range roots {
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			abs, _ := filepath.Abs(path)
			if !seen[abs] {
				seen[abs] = true
				files = append(files, path)
			}
			return nil
		})
	}
	if len(files) < 50 {
		t.Fatalf("the walk found only %d source files — it would pass vacuously", len(files))
	}
	return files
}

var (
	holdsPredicate   = regexp.MustCompile(`(?i)\bcerberus_verdict_id\s+IS\s+NULL\b`)
	holdsSQLComment  = regexp.MustCompile(`--[^\n]*`)
	holdsCHShape     = regexp.MustCompile(`\{[a-z_0-9]+:[A-Za-z]|\bpulse\.`)
	holdsPGShape     = regexp.MustCompile(`\$[0-9]|(?i)\b(FROM|JOIN)\s+events\b`)
	holdsExemptToken = "holds-visibility-exempt:"
)

// holdsGuardScan returns one offender line per Go statement that holds more visibility predicates
// than held-session fragment calls (or the other engine's fragment), and how many visibility
// literals it checked. The unit is the innermost enclosing simple statement or declaration spec:
// the fragment is composed where the literal is, not three statements later.
func holdsGuardScan(name string, src []byte) ([]string, int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, 0, err
	}
	type group struct {
		node             ast.Node
		predicates       int
		ch, pg           bool
		chCalls, pgCalls int
		markedCalls      int
	}
	groups := map[ast.Node]*group{}
	var order []ast.Node
	checked := 0
	var stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		stack = append(stack, n)
		ownerOf := func() ast.Node {
			for i := len(stack) - 2; i >= 0; i-- {
				switch stack[i].(type) {
				case *ast.AssignStmt, *ast.ReturnStmt, *ast.ExprStmt, *ast.ValueSpec, *ast.DeferStmt, *ast.GoStmt, *ast.SendStmt:
					return stack[i]
				}
			}
			return n
		}
		if call, ok := n.(*ast.CallExpr); ok {
			var fn string
			switch f := call.Fun.(type) {
			case *ast.Ident:
				fn = f.Name
			case *ast.SelectorExpr:
				fn = f.Sel.Name
			}
			// * Both ClickHouse fragments open a group, so a statement that composes one without the
			// * other is checked even when its literal carries no predicate (a dropped
			// * MarkedRowsExcludedCH leaves no literal behind to find it by).
			if fn == "MarkedRowsExcludedCH" || fn == "HeldSessionsExcludedCH" {
				owner := ownerOf()
				g := groups[owner]
				if g == nil {
					g = &group{node: owner}
					groups[owner] = g
					order = append(order, owner)
				}
				if fn == "MarkedRowsExcludedCH" {
					g.markedCalls++
					checked++
				}
			}
			return true
		}
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING || !strings.HasPrefix(lit.Value, "`") {
			return true
		}
		sql := holdsSQLComment.ReplaceAllString(lit.Value, "")
		k := len(holdsPredicate.FindAllStringIndex(sql, -1))
		if k == 0 {
			return true
		}
		checked++
		if strings.Contains(lit.Value, holdsExemptToken) {
			return true
		}
		owner := ownerOf()
		g := groups[owner]
		if g == nil {
			g = &group{node: owner}
			groups[owner] = g
			order = append(order, owner)
		}
		g.predicates += k
		if holdsCHShape.MatchString(sql) {
			g.ch = true
		}
		if holdsPGShape.MatchString(sql) {
			g.pg = true
		}
		return true
	})
	var offenders []string
	for _, owner := range order {
		g := groups[owner]
		ast.Inspect(g.node, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var fn string
			switch f := call.Fun.(type) {
			case *ast.Ident:
				fn = f.Name
			case *ast.SelectorExpr:
				fn = f.Sel.Name
			}
			switch fn {
			case "HeldSessionsExcludedCH":
				g.chCalls++
			case "HeldSessionsExcludedPG":
				g.pgCalls++
			}
			return true
		})
		pos := fset.Position(g.node.Pos())
		where := name + ":" + strconv.Itoa(pos.Line) + " (" + enclosingFunc(file, g.node.Pos()) + ")"
		switch {
		case g.ch && !g.pg && g.pgCalls > 0:
			offenders = append(offenders, where+": a ClickHouse statement composes the Postgres fragment")
		case g.pg && !g.ch && (g.chCalls > 0 || g.markedCalls > 0):
			offenders = append(offenders, where+": a Postgres statement composes the ClickHouse fragment")
		case g.ch && !g.pg && g.predicates > 0:
			offenders = append(offenders, where+": "+strconv.Itoa(g.predicates)+" per-row `cerberus_verdict_id IS NULL` in a "+
				"ClickHouse statement: the held set is the only conviction record (compose MarkedRowsExcludedCH, which "+
				"renders it only under CERBERUS_HOLDS_VISIBILITY=off)")
		case !g.pg && g.markedCalls != g.chCalls:
			offenders = append(offenders, where+": "+strconv.Itoa(g.markedCalls)+" MarkedRowsExcludedCH and "+
				strconv.Itoa(g.chCalls)+" HeldSessionsExcludedCH: they are composed in pairs")
		case g.pgCalls < g.predicates:
			offenders = append(offenders, where+": "+strconv.Itoa(g.predicates)+" visibility predicate(s), "+
				strconv.Itoa(g.pgCalls)+" held-session fragment(s)")
		}
	}
	return offenders, checked, nil
}

func enclosingFunc(file *ast.File, pos token.Pos) string {
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Pos() <= pos && pos <= fd.End() {
			return "func " + fd.Name.Name + "("
		}
	}
	return "package-level declaration"
}
