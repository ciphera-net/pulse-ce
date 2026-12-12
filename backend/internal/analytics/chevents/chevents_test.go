package chevents

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestParseModeIsStrict(t *testing.T) {
	for in, want := range map[string]Mode{"": Columns, "columns": Columns, " join ": Join, "join": Join} {
		got, err := ParseMode(in)
		if err != nil || got != want {
			t.Errorf("ParseMode(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"on", "off", "Join", "JOIN", "true", "columns,join"} {
		if _, err := ParseMode(in); err == nil {
			t.Errorf("ParseMode(%q) accepted a value it does not know", in)
		}
	}
}

// Columns mode must be the readers' former text, byte for byte: that is what keeps every converted
// statement (and daystate.DefHash) unchanged until the mode is switched.
func TestColumnsModeIsTheFormerText(t *testing.T) {
	sc := Scope{Sites: "site_id = {site_id:UUID}", Time: Between("{a:DateTime64(6)}", "{b:DateTime64(6)}")}
	if got := Source(Columns, "", sc); got != "pulse.events FINAL" {
		t.Errorf("Source(Columns, \"\") = %q", got)
	}
	if got := Source(Columns, "e", sc); got != "pulse.events AS e FINAL" {
		t.Errorf("Source(Columns, \"e\") = %q", got)
	}
}

func TestJoinModeShape(t *testing.T) {
	sc := Scope{Sites: "site_id IN {sites:Array(UUID)}", Time: HalfOpen("{lo:DateTime64(6)}", "{hi:DateTime64(6)}")}
	got := Source(Join, "e", sc)
	for _, want := range []string{
		// both sides bounded by the reader's own scope, each on its own time column
		"FROM (SELECT * FROM pulse.events FINAL WHERE (site_id IN {sites:Array(UUID)}) AND (timestamp >= {lo:DateTime64(6)} AND timestamp < {hi:DateTime64(6)})) AS _ce_row",
		"FROM pulse.event_engagement FINAL WHERE (site_id IN {sites:Array(UUID)}) AND (event_ts >= {lo:DateTime64(6)} AND event_ts < {hi:DateTime64(6)})) AS _ce_eng",
		// the whole sort key, never the id alone
		"ON _ce_eng.site_id = _ce_row.site_id AND _ce_eng.event_ts = _ce_row.timestamp AND _ce_eng.event_id = _ce_row.id",
		// the measured join shape, scoped to the fragment
		"SETTINGS join_algorithm = 'full_sorting_merge')",
		") AS e",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("join fragment lacks %q:\n%s", want, got)
		}
	}
	for _, c := range Measures {
		if want := MergeExpr("_ce_row."+c, "_ce_eng."+c) + " AS " + c; !strings.Contains(got, want) {
			t.Errorf("join fragment does not max-merge %s", c)
		}
	}
	if strings.Contains(Source(Join, "", Scope{}), "WHERE") {
		t.Error("an empty scope rendered a WHERE")
	}
}

func TestModeIsProcessWide(t *testing.T) {
	defer SetCurrent(Current())
	SetCurrent(Join)
	if Current() != Join {
		t.Fatal("SetCurrent(Join) did not stick")
	}
	t.Setenv(EnvVar, "columns")
	if m, err := LoadFromEnv(); err != nil || m != Columns || Current() != Columns {
		t.Fatalf("LoadFromEnv: %v %v %v", m, err, Current())
	}
	t.Setenv(EnvVar, "nonsense")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("LoadFromEnv accepted nonsense")
	}
}

// directReadsAllowed is every non-test statement in the module that reads pulse.events WITHOUT
// chevents.Source, counted per file. Each one reads none of the four engagement measures (duration,
// visible_duration, engaged_duration, scroll_depth) and none of the expressions built from them, so
// it needs no engagement: row counts and estimates, timestamps, ids and sessions, paths, properties,
// funnels, billing. A statement that reads a measure must take its rows from chevents.Source, or it
// reads the event row's columns — which are NULL for every event written after the cut (§4A.6).
//
// 🔴 This list is the guard against a reader that is not converted: a new direct read (or a
// converted reader reverted to `FROM pulse.events FINAL`) changes a count and fails this test. Add an
// entry only for a statement that reads no measure, and say what it reads.
var directReadsAllowed = map[string]int{
	"internal/analytics/chdash/botfilter_range.go":  1, // the Bots widget: the page views of the visits the bot filter held (a count by session)
	"internal/analytics/chdash/client.go":           5, // row estimates (2 statements, 3 scans) and the late-row count probes
	"internal/analytics/chdash/column_fill.go":      1, // the column-fill canary's column list: the header of a zero-row read (its count goes through chevents.Source)
	"internal/analytics/chdash/data_window.go":      3, // the data window: timestamps and counts
	"internal/analytics/chdash/daystate_read.go":    1, // a site's first event (minOrNull(timestamp)): days before it are empty in the day-state read
	"internal/analytics/chdash/conviction_spans.go": 1, // the cut's conviction spans: a session's timestamps, row count and tombstone flag
	"internal/analytics/chdash/drift_count.go":      1, // the page_daily drift check's live side after the cut (gate 9c): a pageview count
	"internal/analytics/chdash/event_sites.go":      1, // Journeys' site discovery (cut gate 9b): site ids
	"internal/analytics/chdash/event_properties.go": 5, // event property keys/values and their row estimate
	"internal/analytics/chdash/identity_anchor.go":  2, // the identity anchor: session, visitor, event name, timestamp, browser, OS (and the v4 lookup's instants)
	"internal/analytics/chdash/realtime.go":         2, // realtime visitors: session count; realtime pages: paths and session counts
	"internal/analytics/chdash/site_list.go":        1, // the site list's visitor/pageview counts
	"internal/analytics/chdash/utm_dimension.go":    1, // the UTM breakdown's read in pieces: its plan, row counts by site-local day
	"internal/analytics/daystate/chunk.go":          1, // chunk planning: a row count
	"internal/analytics/daystate/insert_sql.go":     3, // goal/campaign session sets: session ids
	"internal/database/billing_usage_ch_sql.go":     3, // billed event counts: the usage meter's window, Warden's history of it by month, and Warden's Sites page by site over the current month (row counts only)
	"internal/database/event_conditions_ch.go":      2, // the event filter's condition, exact and estimate forms: session ids by event name and one property
	"internal/database/funnels_ch_sql.go":           6, // funnel steps: paths, event names, sessions; the visit filter's session ids
	"internal/database/page_daily_day.go":           1, // page_daily's day statement: paths and counts
	"internal/database/path_census.go":              1, // path cardinality census
	"internal/database/site_quiet.go":               1, // each site's quiet threshold: the hours (site_id, timestamp) that had an event
	"internal/database/today_single_pass_ch_sql.go": 2, // ch_eq_visits: the qualifying sessions' entry/exit paths
	"internal/database/visitors_ch_seam.go":         4, // visitor roster/keys/sessions: ids, timestamps, dimensions
	"internal/database/visitors_scoped_ch_sql.go":   2, // the Visitors page's filter scope (sessions) and a visit's campaign tags

	// Phase 4 step 6: the eventstore writes and deletes rows; none reads a measure.
	"internal/ingestch/engagement_cut.go":                  1, // the cut's engagement key lookup: id, site_id, timestamp
	"internal/eventstore/delete.go":                        6, // the deletion primitive: counts, 15-minute buckets, the orphan sweep's site list, the DELETEs themselves
	"internal/eventstore/eventstoretest/eventstoretest.go": 1, // a test helper's read of one row's path
	"internal/eventstore/reset.go":                         3, // the site reset: a count, the DELETE, and the surviving events' (timestamp, id) its engagement delete keeps
	"internal/eventstore/rewrite.go":                       3, // page-rule rewrite: window plan (counts), (path, raw_path, excluded) keys, and the re-insert copying each row through on its unchanged sort key, which event_engagement still joins
}

var directRead = regexp.MustCompile(`\bFROM\s+pulse\.events\b(?:[^_]|$)`)

func TestEveryReaderOfTheMeasuresUsesTheSharedFragment(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", root, err)
	}
	got := map[string]int{}
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			if rel == "vendor" || strings.HasPrefix(rel, ".") && rel != "." {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if c := len(directRead.FindAllStringIndex(lit.Value, -1)); c > 0 {
					got[filepath.ToSlash(rel)] += c
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for f := range got {
		files = append(files, f)
	}
	for f := range directReadsAllowed {
		if _, ok := got[f]; !ok {
			files = append(files, f)
		}
	}
	sort.Strings(files)
	for _, f := range files {
		if got[f] != directReadsAllowed[f] {
			t.Errorf("%s reads pulse.events directly %d time(s), the allowlist says %d: a statement that reads "+
				"duration/visible_duration/engaged_duration/scroll_depth must take its rows from chevents.Source "+
				"(directReadsAllowed's doc)", f, got[f], directReadsAllowed[f])
		}
	}
}
