package database_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestEveryEventReadCarriesTheConvictionFilter enumerates the queries instead of trusting a review
// pass.
//
// WHAT GOES WRONG WITHOUT IT. Under storage inversion a conviction no longer deletes the row — it
// marks it. So a query that reads `events` and does not filter on the mark silently counts bot
// traffic as human. That is not a cosmetic defect: the same `events` table feeds the dashboard,
// the daily_stats pre-aggregate, both CSV exports, the org's billable pageview usage AND
// the Public Read API, which is a published contract that is additive-only for
// 24 months. A missed filter inflates a customer's numbers, and a frozen daily_stats row does not
// follow the fix.
//
// So the rule is mechanical: a raw SQL literal that reads `events` must either carry
// `cerberus_verdict_id`, or say IN THE QUERY why it does not. The marker lives inside the SQL
// literal so it travels with the query rather than living in a list somewhere that goes stale.
//
//	-- cerberus-visibility-exempt: <reason>
//
// Two whole categories are legitimately exempt and both matter:
//
//   - DETECTORS. The adjudication substrate is the arrival stream, unfiltered by verdict. A
//     detector that could not see what it convicted would re-derive on the complement of its own
//     verdict and revoke itself the moment it ran.
//   - WRITERS, and the quarantine mover, which by definition operate on rows before or during the
//     decision.
func TestEveryEventReadCarriesTheConvictionFilter(t *testing.T) {
	roots := []string{"..", "../../internal"}
	seen := map[string]bool{}
	var files []string
	for _, root := range roots {
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			abs, _ := filepath.Abs(path)
			if seen[abs] {
				return nil
			}
			seen[abs] = true
			files = append(files, path)
			return nil
		})
	}
	if len(files) < 20 {
		t.Fatalf("the walk found only %d source files — it is not looking where it thinks it is, and would pass vacuously", len(files))
	}

	var offenders []string
	checked := 0
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		lits, err := rawStringLiterals(src)
		if err != nil {
			// A file that will not parse is a problem worth surfacing, never one
			// to skip: skipping it would silently remove it from the scan.
			t.Fatalf("parse %s: %v", f, err)
		}
		for _, lit := range lits {
			if !readsEvents.MatchString(lit) {
				continue
			}
			checked++
			if strings.Contains(lit, "cerberus_verdict_id") {
				continue
			}
			if strings.Contains(lit, "cerberus-visibility-exempt:") {
				continue
			}
			first := strings.TrimSpace(strings.SplitN(strings.TrimSpace(strings.Trim(lit, "`")), "\n", 2)[0])
			if len(first) > 90 {
				first = first[:90] + "…"
			}
			offenders = append(offenders, f+": "+first)
		}
	}

	if checked < 20 {
		t.Fatalf("only %d event-reading queries were found — the literal or the FROM pattern is wrong, and this test would pass while checking almost nothing", checked)
	}
	if len(offenders) > 0 {
		t.Errorf("%d quer(ies) read `events` without filtering on cerberus_verdict_id and without "+
			"saying why.\n\nUnder storage inversion a convicted row STAYS in events, so each of these "+
			"counts bot traffic as human — on the dashboard, in daily_stats, in the exports, in the "+
			"billable usage total and in the Public Read API.\n\nAdd `AND cerberus_verdict_id IS NULL`, "+
			"or, if the query is a detector or a writer and must see everything, add a line to the SQL:\n"+
			"    -- cerberus-visibility-exempt: <reason>\n", len(offenders))
		for _, o := range offenders {
			t.Errorf("  %s", o)
		}
	}
	t.Logf("checked %d event-reading queries across %d files", checked, len(files))
}

// readsEvents is the shape of a query that reads the events table.
var readsEvents = regexp.MustCompile(`(?i)\b(FROM|JOIN)\s+events\b`)

// rawStringLiterals returns every BACKTICK-QUOTED string literal in a Go source
// file, using the parser rather than a regular expression.
//
// ══════════════════════════════════════════════════════════════════════════
// 🔴 IT WAS A REGEX AND THE REGEX MATCHED A COMMENT. 16-09-2026.
// ══════════════════════════════════════════════════════════════════════════
// The scan used to be "(?s)`[^`]*`" over the raw file, defended by a comment
// saying that restricting to backtick literals "keeps the scan away from prose
// in comments". That defence is false, and the way it failed is worth keeping:
// a Go doc comment that quotes SQL in MARKDOWN BACKTICKS —
//
//	// the aggregator discovers sites via <backtick>SELECT DISTINCT site_id FROM events<backtick>
//
// is indistinguishable from a raw string literal to a regular expression. A
// perfectly ordinary sentence EXPLAINING a query was reported as an unfiltered
// query, on a guard whose failure message tells you to change SQL that does not
// exist. Documenting the rule broke the rule's own test.
//
// 🔑 That is the standing lesson about source-text guards, recurring: the
// natural place to explain a rule is directly above the code it governs, which
// is exactly within the matcher's reach. The fix is not to reword the prose — it
// is to stop the matcher seeing prose at all.
//
// The parser cannot make this mistake: a comment is not a *ast.BasicLit. It is
// also STRICTLY MORE PRECISE than the regex, never less — it finds exactly the
// raw string literals the guard always meant to check, so nothing that was
// covered before is uncovered now. TestTheVisibilityGuardIgnoresComments pins
// both halves.
func rawStringLiterals(src []byte) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "src.go", src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var out []string
	ast.Inspect(file, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING &&
			strings.HasPrefix(lit.Value, "`") {
			out = append(out, lit.Value)
		}
		return true
	})
	return out, nil
}

// TestTheVisibilityGuardIgnoresComments is the guard on the guard.
//
// It asserts BOTH halves on one synthetic file, because either alone is
// worthless: a scanner that returns nothing passes the first, and the old regex
// passed the second. The comment below deliberately quotes SQL in markdown
// backticks — the exact prose that broke the real run on 16-09-2026.
func TestTheVisibilityGuardIgnoresComments(t *testing.T) {
	src := []byte("package p\n\n" +
		"// This function reads `SELECT id FROM events WHERE x = 1` and explains why.\n" +
		"/* A block comment mentioning `SELECT * FROM events` too. */\n" +
		"func f() string { return `SELECT id FROM events WHERE y = 2` }\n")

	lits, err := rawStringLiterals(src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	var found []string
	for _, l := range lits {
		if readsEvents.MatchString(l) {
			found = append(found, l)
		}
	}
	if len(found) != 1 {
		t.Fatalf("found %d event-reading literals, want exactly 1 (the real one). "+
			"More than 1 means comments are being scanned — the defect of 16-09-2026. "+
			"Zero means the scanner is blind and the whole guard passes vacuously. Got: %q", len(found), found)
	}
	if !strings.Contains(found[0], "y = 2") {
		t.Fatalf("matched the wrong literal: %q — it must be the one in the function body, "+
			"not either comment", found[0])
	}
}

// TestNoSQLStatementIsSwallowedByAComment catches a SQL line comment with a statement glued onto
// it. From 10-08-2026 ResetSiteData carried
//
//	-- cerberus-visibility-exempt: … counting them.DELETE FROM events WHERE site_id = $1
//
// on ONE line: Postgres read the whole line as a comment, the query had no statement, and every
// analytics reset returned 500 and deleted nothing for seven weeks. Nothing failed at build or
// test time because nothing exercised the path. The shape is precise: a `--` comment in which a
// statement keyword follows sentence punctuation with no space ("them.DELETE"). Prose that merely
// names a keyword ("this SELECT took it") is not matched.
func TestNoSQLStatementIsSwallowedByAComment(t *testing.T) {
	var files []string
	_ = filepath.Walk("../../internal", func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			files = append(files, path)
		}
		return nil
	})
	_ = filepath.Walk("../../cmd", func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			files = append(files, path)
		}
		return nil
	})
	if len(files) < 20 {
		t.Fatalf("the walk found only %d source files — it would pass vacuously", len(files))
	}
	var offenders []string
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		lits, err := rawStringLiterals(src)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for _, lit := range lits {
			for _, line := range strings.Split(lit, "\n") {
				if swallowedStatement.MatchString(line) {
					offenders = append(offenders, f+": "+strings.TrimSpace(line))
				}
			}
		}
	}
	for _, o := range offenders {
		t.Errorf("a SQL comment swallows a statement — put the statement on its own line:\n  %s", o)
	}
}

// swallowedStatement is a SQL line comment in which a statement keyword directly follows
// sentence punctuation: the exact shape of the ResetSiteData defect.
var swallowedStatement = regexp.MustCompile(`--[^\n]*[.;:)](SELECT|DELETE|UPDATE|INSERT|WITH)\b`)

// TestTheSwallowedStatementGuardMatchesTheDefectAndNotProse is the guard on the guard: the
// defect's own line must match, and prose that names a keyword must not.
func TestTheSwallowedStatementGuardMatchesTheDefectAndNotProse(t *testing.T) {
	if !swallowedStatement.MatchString(`-- cerberus-visibility-exempt: DELETER. It removes rows rather than counting them.DELETE FROM events WHERE site_id = $1`) {
		t.Fatal("the guard does not match the line that broke ResetSiteData")
	}
	for _, prose := range []string{
		`-- load: before 04-09-2026 this SELECT took it verbatim`,
		`-- cerberus-visibility-exempt: DELETER. It removes rows rather than counting them.`,
		`DELETE FROM events WHERE site_id = $1`,
	} {
		if swallowedStatement.MatchString(prose) {
			t.Fatalf("the guard matched a legitimate line: %q", prose)
		}
	}
}
