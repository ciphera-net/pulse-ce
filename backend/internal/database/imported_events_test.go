package database_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// * Imported events and goals history (PULSE-120 M12; design
// * an internal note §3.12m12, the build contract §3.12m12b).
// * The storage (migration 201), the purge, the pull and upload write paths with the per-day cap, and
// * the goals leaf's merge — every one of them SQL, so only a real Postgres can hold it.

// 🔴 importedTables is the purger's HAND-KEPT list (M12's survey trap): a table missing from it keeps
// a cancelled import's rows forever, and nothing else notices. This reads the catalogue, so the next
// imported table fails here until it is listed — the guard outlives the comment.
//
// MUTATION CHECK: drop "imported_events" from importedTables and this goes red.
func TestDataImportPurgeCoversEveryImportedTable(t *testing.T) {
	db := newImportFixture(t, 0).db
	rows, err := db.DB().Query(`
		SELECT DISTINCT c.table_name FROM information_schema.columns c
		JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name
		WHERE c.table_schema = current_schema() AND c.column_name = 'import_id' AND t.table_type = 'BASE TABLE'
		  AND c.table_name LIKE 'imported\_%'
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var catalogue []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		catalogue = append(catalogue, n)
	}
	listed := append([]string(nil), database.ImportedTablesForTest()...)
	sort.Strings(listed)
	if !reflect.DeepEqual(catalogue, listed) {
		t.Fatalf("importedTables = %v, the catalogue's imported tables = %v: the purger would orphan the difference", listed, catalogue)
	}
	found := false
	for _, n := range catalogue {
		found = found || n == "imported_events"
	}
	if !found {
		t.Fatal("control: migration 201's imported_events is not in the catalogue")
	}
}

func eventRow(date, source, name string, visitors *int, count int) database.ImportedEvent {
	return database.ImportedEvent{Date: date, SourceName: source, Name: name, Visitors: visitors, Count: count}
}

func eventCount(t *testing.T, db *database.Client, importID string) int {
	t.Helper()
	var n int
	if err := db.DB().QueryRow(`SELECT count(*) FROM imported_events WHERE import_id = $1`, importID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// 🔑 M12-k: the purge drains imported_events. A cancelled import's event rows go with its other rows,
// and the import is stamped only once every table is empty.
func TestDataImportPurgeDrainsImportedEvents(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.pending(t, f.sites[0].ID, nil, "daily")
	var events []database.ImportedEvent
	for d := 1; d <= 7; d++ {
		events = append(events, eventRow(fmt.Sprintf("2025-01-%02d", d), "Signup", "signup", ptr(3), 4),
			eventRow(fmt.Sprintf("2025-01-%02d", d), "Signup (mobile)", "signup", nil, 1))
	}
	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Returned: 1, Exhausted: true,
		Report: "daily", Rows: database.ImportedRows{Events: events}}); err != nil {
		t.Fatal(err)
	}
	if n := eventCount(t, f.db, imp.ID); n != 14 {
		t.Fatalf("stored %d event rows, want 14 (two source names per day, one Pulse name)", n)
	}
	if _, err := f.db.CancelDataImport(ctx, imp.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.DeleteCancelledDataImportRows(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if n := eventCount(t, f.db, imp.ID); n != 0 {
		t.Fatalf("%d imported_events rows survived the purge of a cancelled import", n)
	}
	var stamped bool
	if err := f.db.DB().QueryRow(`SELECT rows_purged_at IS NOT NULL FROM data_imports WHERE id = $1`, imp.ID).Scan(&stamped); err != nil || !stamped {
		t.Fatalf("drained import not stamped (%v, %v)", stamped, err)
	}
}

// The schema holds what the Go writes: the composite foreign key, the name charset (a valid Pulse
// name or the cap's "(other)"), and a source name of 1–200 characters.
func TestDataImportEventsSchema(t *testing.T) {
	f := newImportFixture(t, 2)
	imp := f.connect(t, f.sites[0].ID, nil)
	insert := func(site, name, source string) error {
		_, err := f.db.DB().Exec(`INSERT INTO imported_events (import_id, site_id, date, name, source_name, visitors, count)
			VALUES ($1, $2, '2025-01-01', $3, $4, NULL, 1)`, imp.ID, site, name, source)
		return err
	}
	if err := insert(f.sites[0].ID, "signup", "Signup"); err != nil {
		t.Fatalf("control: a valid row was refused: %v", err)
	}
	if err := insert(f.sites[0].ID, "(other)", "(other)"); err != nil {
		t.Fatalf("control: the (other) row was refused: %v", err)
	}
	if err := insert(f.sites[0].ID, "signup", strings.Repeat("é", 200)); err != nil {
		t.Fatalf("control: a 200-character source name was refused: %v", err)
	}
	for _, bad := range []struct{ site, name, source string }{
		{f.sites[1].ID, "signup", "B"},                      // another site than the import's
		{f.sites[0].ID, "Sign up", "C"},                     // not a Pulse name
		{f.sites[0].ID, "signup", ""},                       // no source name
		{f.sites[0].ID, "signup", strings.Repeat("x", 201)}, // 201 characters
	} {
		if err := insert(bad.site, bad.name, bad.source); err == nil {
			t.Errorf("the schema accepted %+v", bad)
		}
	}
}

// The pull path (ApplyDataImportStep): rows sharing (date, source_name) inside one page are summed,
// a nullable visitor count stays NULL once any contributor lacks it, and a replayed page REPLACES.
func TestDataImportEventsApplyStepFoldsAndReplaces(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.pending(t, f.sites[0].ID, nil, "daily")
	page := database.ImportedRows{Events: []database.ImportedEvent{
		eventRow("2025-01-02", "Signup", "signup", ptr(3), 4),
		eventRow("2025-01-02", "Signup", "signup", ptr(2), 6),
		eventRow("2025-01-02", "Download", "file_download", ptr(1), 1),
		eventRow("2025-01-02", "Download", "file_download", nil, 1),
	}}
	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Returned: 1, Report: "daily", Rows: page}); err != nil {
		t.Fatal(err)
	}
	read := func() map[string]string {
		out := map[string]string{}
		rs, err := f.db.DB().Query(`SELECT source_name, name, COALESCE(visitors::text, 'null'), count FROM imported_events WHERE import_id = $1`, imp.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rs.Close() }()
		for rs.Next() {
			var s, n, v string
			var c int
			if err := rs.Scan(&s, &n, &v, &c); err != nil {
				t.Fatal(err)
			}
			out[s] = fmt.Sprintf("%s %s %d", n, v, c)
		}
		return out
	}
	if got := read(); !reflect.DeepEqual(got, map[string]string{"Signup": "signup 5 10", "Download": "file_download null 2"}) {
		t.Fatalf("folded rows = %v", got)
	}
	// * The next page of the same step carries the same key: a pulled page is the whole truth for it.
	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Offset: 1, Returned: 1, Exhausted: true,
		Report: "daily", Rows: database.ImportedRows{Events: []database.ImportedEvent{eventRow("2025-01-02", "Signup", "signup", ptr(1), 1)}}}); err != nil {
		t.Fatal(err)
	}
	if got := read()["Signup"]; got != "signup 1 1" {
		t.Fatalf("a replayed key = %q, want replaced: signup 1 1", got)
	}
}

// The upload path (ApplyDataImportBatch): events ADD across batches like every other table (M2-d),
// and the per-day cap (§3.12m12b.3: 1,000 source names + (other)) holds across batches, folding the
// rest into (other) — counted, never dropped.
//
// MUTATION CHECK: return the rows uncapped from capUploadEvents and this goes red.
func TestDataImportEventsBatchAddsAndCapsPerDay(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.upload(t, f.sites[0].ID)
	const date = "2025-01-10"
	names := func(from, to, count int) []database.ImportedEvent {
		var out []database.ImportedEvent
		for i := from; i < to; i++ {
			out = append(out, eventRow(date, fmt.Sprintf("Event %04d", i), "custom", ptr(1), count))
		}
		return out
	}
	first, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, 0, database.ImportedRows{Events: append(names(0, 600, 5),
		eventRow(date, "(other)", "(other)", nil, 9))}))
	if err != nil || first.FoldedEvents != 0 {
		t.Fatalf("first batch: %+v, %v", first, err)
	}
	// * 600 new names (the 400 counted most fit) and 10 already stored, which stay themselves.
	second := append(names(600, 1200, 1), names(0, 10, 2)...)
	for i := 0; i < 400; i++ {
		second[i].Count = 3
	}
	res, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, 1, database.ImportedRows{Events: second}))
	if err != nil {
		t.Fatal(err)
	}
	if res.FoldedEvents != 200 {
		t.Fatalf("folded %d event names, want 200", res.FoldedEvents)
	}
	var named, otherCount, kept int
	var otherVisitors *int
	if err := f.db.DB().QueryRow(`
		SELECT (SELECT count(*) FROM imported_events WHERE import_id = $1 AND source_name <> '(other)'),
		       (SELECT count FROM imported_events WHERE import_id = $1 AND source_name = '(other)'),
		       (SELECT visitors FROM imported_events WHERE import_id = $1 AND source_name = '(other)'),
		       (SELECT count FROM imported_events WHERE import_id = $1 AND source_name = 'Event 0003')`, imp.ID).
		Scan(&named, &otherCount, &otherVisitors, &kept); err != nil {
		t.Fatal(err)
	}
	if named != 1000 {
		t.Fatalf("stored %d source names on one day, want exactly 1,000", named)
	}
	if otherCount != 9+200 || otherVisitors != nil {
		t.Fatalf("(other) = count %d visitors %v, want 209 and NULL (the source's own (other) had none)", otherCount, otherVisitors)
	}
	if kept != 7 {
		t.Fatalf("an already stored name must stay itself and be added to: Event 0003 = %d, want 7", kept)
	}
	var raw []byte
	if err := f.db.DB().QueryRow(`SELECT flags -> 'skipped' FROM data_imports WHERE id = $1`, imp.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var skipped map[string]int
	if err := json.Unmarshal(raw, &skipped); err != nil || skipped[database.SkipFoldedIntoOther] != 200 {
		t.Fatalf("flags.skipped = %s, want %s: 200", raw, database.SkipFoldedIntoOther)
	}
}

// The pull path has no stored rows to count against, so its cap is the in-memory half of the same
// rule: at most 1,000 source names per day besides (other), ranked by count.
func TestDataImportEventsCapInMemory(t *testing.T) {
	var in []database.ImportedEvent
	for i := 0; i < 1003; i++ {
		in = append(in, eventRow("2025-01-01", fmt.Sprintf("E%04d", i), "e", ptr(1), 2000-i))
	}
	in = append(in, eventRow("2025-01-02", "Other day", "e", ptr(1), 1), eventRow("2025-01-01", "(other)", "(other)", ptr(4), 4))
	out, folded := database.CapImportedEvents(in)
	if folded != 3 {
		t.Fatalf("folded %d, want 3", folded)
	}
	got := map[string]int{}
	for _, r := range out {
		if r.SourceName == "(other)" {
			got[r.Date+" other"] += r.Count
		} else {
			got[r.Date]++
		}
	}
	// * The three least counted (1000, 999 and 998) fold into the day's own (other), which already held 4.
	if got["2025-01-01"] != 1000 || got["2025-01-02"] != 1 || got["2025-01-01 other"] != 4+1000+999+998 {
		t.Fatalf("capped = %v", got)
	}
}

// ─── The goals leaf (M12-f) ──────────────────────────────────────────────────

// goalsFixture is one UTC site holding both instruments' events:
//
//	D-60 … D-11   the import (range_end D-11), planned with the first native pageview at D-10 12:00
//	D-50          imported events OUTSIDE every range the tests ask for
//	D-30          imported: "Signup" and "Signup (mobile)" → signup; "Outbound Link: Click" →
//	              outbound_link; "Big Imported" → big_imported (imported only, and it must rank first);
//	              the cap's (other)
//	D-8           an imported row PAST import_through: the clip must leave it out
//	D-5           native: two sessions fire signup (Firefox), one fires outbound_link twice (Safari),
//	              one fires native_only (Safari)
type goalsFixture struct {
	db   *database.Client
	site *database.Site
	imp  *database.DataImport
}

func newGoalsFixture(t *testing.T) *goalsFixture {
	t.Helper()
	db := dbtesting.OpenDB(t)
	ensureEventPartitionsBack(t, db, 2)
	site := seamSite(t, db, "UTC", 24)
	nativeStart := time.Now().UTC().AddDate(0, 0, -10).Truncate(24 * time.Hour).Add(12 * time.Hour)
	rows := database.ImportedRows{
		Daily: []database.ImportedDaily{{Date: seamDay(30), Visitors: 200, Visits: 200, Pageviews: 400}},
		Events: []database.ImportedEvent{
			eventRow(seamDay(30), "Signup", "signup", ptr(8), 10),
			eventRow(seamDay(30), "Signup (mobile)", "signup", ptr(4), 5),
			eventRow(seamDay(30), "Outbound Link: Click", "outbound_link", ptr(30), 40),
			eventRow(seamDay(30), "Big Imported", "big_imported", ptr(100), 500),
			eventRow(seamDay(30), "(other)", "(other)", nil, 7),
			eventRow(seamDay(50), "Signup", "signup", ptr(900), 1000),
			eventRow(seamDay(8), "Signup", "signup", ptr(900), 1000),
		},
	}
	imp := seedImport(t, db, site.ID, seamDay(60), seamDay(11), "UTC", &nativeStart, rows)
	if _, err := db.DB().Exec(`INSERT INTO goals (site_id, name, event_name) VALUES ($1, 'Sign up', 'signup')`, site.ID); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().AddDate(0, 0, -5).Truncate(24 * time.Hour).Add(12 * time.Hour)
	native := func(session, name, browser string, n int) {
		for i := 0; i < n; i++ {
			if _, err := db.DB().Exec(`INSERT INTO events (id, site_id, session_id, event_name, path, browser, device_type, timestamp, excluded)
				VALUES ($1, $2, $3, $4, '/', $5, 'desktop', $6, false)`, uuid.NewString(), site.ID, session, name, browser, at.Add(time.Duration(i)*time.Minute)); err != nil {
				t.Fatalf("insert native event: %v", err)
			}
		}
	}
	native("s-signup-1", "signup", "Firefox", 1)
	native("s-signup-2", "signup", "Firefox", 1)
	native("s-outbound", "outbound_link", "Safari", 2)
	native("s-native", "native_only", "Safari", 1)
	return &goalsFixture{db: db, site: loadSite(t, db, site.ID), imp: imp}
}

// goalLine is a goal row as the card reads it.
func goalLine(g *database.GoalCountStat) string {
	return fmt.Sprintf("%s count=%d visitors=%d native=%d/%d %s %s", g.EventName, g.Count, g.Visitors, g.NativeCount,
		g.NativeVisitors, g.Instrument, strOf(g.DisplayName))
}

func goalLines(gs []*database.GoalCountStat) []string {
	out := make([]string, 0, len(gs))
	for _, g := range gs {
		out = append(out, goalLine(g))
	}
	return out
}

// 🔑 M12-f: imported events merge into the goals card through the ONE seam — per the data window
// (imported days through import_through, native after), names matched by equality and summed across
// the source events that map to them, merged BEFORE the limit so an imported-only name ranks, with
// per-row provenance (`instrument`) and the Pulse-measured part (`native_count`) always set.
//
// MUTATION CHECKS: count native_count from the merged count (not the native side) → red on
// outbound_link's native=2; flip RowSources' flags in the goals scan → red on every instrument.
func TestImportSeamGoalsMergeImportedEvents(t *testing.T) {
	f := newGoalsFixture(t)
	ctx := context.Background()
	mixed := func() (time.Time, time.Time) { return dayRange(t, seamDay(35), seamDay(1), time.UTC) }
	s, e := mixed()

	got, err := f.db.GetGoalCounts(ctx, f.site.ID, s, e, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"big_imported count=500 visitors=100 native=0/0 imported ",
		"outbound_link count=42 visitors=31 native=2/1 mixed ",
		"signup count=17 visitors=14 native=2/2 mixed Sign up",
		"(other) count=7 visitors=0 native=0/0 imported ",
		"native_only count=1 visitors=1 native=1/1 measured ",
	}
	if lines := goalLines(got); !reflect.DeepEqual(lines, want) {
		t.Fatalf("merged goals =\n%v\nwant\n%v", lines, want)
	}

	// * Rule 5: the limit runs after the merge, so the imported-only name outranks the native ones.
	got, err = f.db.GetGoalCounts(ctx, f.site.ID, s, e, 2, nil)
	if err != nil || len(got) != 2 || got[0].EventName != "big_imported" || got[1].EventName != "outbound_link" {
		t.Fatalf("top 2 = %v, %v", goalLines(got), err)
	}

	// * Imported days only.
	s, e = dayRange(t, seamDay(35), seamDay(15), time.UTC)
	got, err = f.db.GetGoalCounts(ctx, f.site.ID, s, e, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if lines := goalLines(got); len(lines) != 4 || lines[2] != "signup count=15 visitors=12 native=0/0 imported Sign up" {
		t.Fatalf("imported-only range = %v", lines)
	}

	// * Native days only: nothing imported, native_count is the count, every row measured. The
	// * imported row dated D-8 lies past import_through and on no imported day: the clip drops it.
	s, e = dayRange(t, seamDay(9), seamDay(1), time.UTC)
	got, err = f.db.GetGoalCounts(ctx, f.site.ID, s, e, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	want = []string{
		"outbound_link count=2 visitors=1 native=2/1 measured ",
		"signup count=2 visitors=2 native=2/2 measured Sign up",
		"native_only count=1 visitors=1 native=1/1 measured ",
	}
	if lines := goalLines(got); !reflect.DeepEqual(lines, want) {
		t.Fatalf("native range =\n%v\nwant\n%v", lines, want)
	}
}

// 🔑 Rule 1 (M12-f, "filtered views merge nothing"): a filtered goals read is Pulse-measured only, and
// never reads the imported tables at all; its provenance says "filtered".
//
// MUTATION CHECK: drop the filter guard for the events family in importedSpan and this goes red.
func TestImportSeamGoalsFilteredMergeNothing(t *testing.T) {
	f := newGoalsFixture(t)
	db, log := loggingClient(t)
	ctx := context.Background()
	s, e := dayRange(t, seamDay(35), seamDay(1), time.UTC)
	filter := []database.DimensionFilter{{Dimension: "browser", Operator: "is", Values: []string{"Firefox"}}}
	got, err := db.GetGoalCounts(ctx, f.site.ID, s, e, 10, filter)
	if err != nil {
		t.Fatal(err)
	}
	if lines := goalLines(got); !reflect.DeepEqual(lines, []string{"signup count=2 visitors=2 native=2/2 measured Sign up"}) {
		t.Fatalf("filtered goals = %v", lines)
	}
	if hits := touchesImports(log.reset()); len(hits) > 0 {
		t.Fatalf("a filtered goals read consulted the imports: %v", hits)
	}
	scope, err := f.db.LoadImportScope(ctx, f.site)
	if err != nil {
		t.Fatal(err)
	}
	p, err := f.db.EventsProvenance(ctx, scope, s, e, true)
	if err != nil {
		t.Fatal(err)
	}
	if want := provOf(false, seamDay(35), seamDay(11), "ga4", database.ImportedReasonFiltered); !reflect.DeepEqual(p, want) {
		t.Fatalf("filtered provenance = %s, want %s", provJSON(p), provJSON(want))
	}
	if p, err = f.db.EventsProvenance(ctx, scope, s, e, false); err != nil || !p.Included || strOf(p.Reason) != "" {
		t.Fatalf("unfiltered provenance = %s, %v", provJSON(p), err)
	}
}

// Rule 6 for the goals card: an import that holds NO event rows (every import made before M12, or
// one whose customer left every event out) merges nothing into the card, and its provenance says
// "surface_unsupported" — while the headline beside it still includes the imported days.
func TestImportSeamGoalsCardMergesOnlyWhatTheImportSupplied(t *testing.T) {
	f := newSeamFixture(t)
	ctx := context.Background()
	s, e := f.rangeOf(t, "mixed")
	scope, err := f.db.LoadImportScope(ctx, f.site)
	if err != nil {
		t.Fatal(err)
	}
	p, err := f.db.EventsProvenance(ctx, scope, s, e, false)
	if err != nil {
		t.Fatal(err)
	}
	if p.Included || strOf(p.Reason) != database.ImportedReasonSurfaceUnsupported {
		t.Fatalf("goals provenance of an import with no events = %s", provJSON(p))
	}
	if head := scope.Provenance(s, e, false); !head.Included {
		t.Fatalf("control: the headline must still include the imported days: %s", provJSON(head))
	}
	// * The goals card's family is not a breakdown dimension: ImportableDimensions is also the public
	// * /breakdown route's and MCP's vocabulary, and neither serves goals (no public or MCP change).
	if database.IsImportableDimension(database.ImportedEventsFamily) {
		t.Fatal("the events family became an importable dimension, which the public API and MCP read")
	}
	span, err := database.ImportedSpanForTest(f.db, ctx, f.site.ID, s, e, nil, database.ImportedEventsFamily)
	if err != nil || span != nil {
		t.Fatalf("the goals leaf's span for an import with no events = %+v, %v; want none", span, err)
	}
}
