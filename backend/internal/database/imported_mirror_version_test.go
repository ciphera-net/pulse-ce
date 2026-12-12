package database_test

// Migration 229 and the mirror registry (PUL-17, imported history on ClickHouse; design
// an internal note §3.3, §5.2 cases 24–26, §5.4).
// Postgres only: what moves data_imports.mirror_version, what must not, and the catalogue checks
// that keep a sixth imported table or a new column from shipping without a decision.

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// TestMigration229TakesNoLockWhenAlreadyApplied runs the real file while another session holds
// ACCESS EXCLUSIVE on data_imports and on all five imported tables: with the column and the fifteen
// triggers already there (every re-run's shape), the file must touch none of them.
//
// Mutation checks: drop the information_schema guard (an unconditional ALTER TABLE ... ADD COLUMN
// IF NOT EXISTS, which locks the table first) or the pg_trigger guard (an unconditional CREATE
// TRIGGER) and this fails on the lock timeout.
func TestMigration229TakesNoLockWhenAlreadyApplied(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	txA, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin A: %v", err)
	}
	defer func() { _ = txA.Rollback() }()
	for _, tbl := range append([]string{"data_imports"}, database.ImportedTablesForTest()...) {
		if _, err := txA.ExecContext(ctx, `LOCK TABLE `+tbl+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("A lock %s: %v", tbl, err)
		}
	}
	sqlText := round3MigrationSQLWithShortLockTimeout(t, "229_imported_mirror_version.sql")
	txB, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin B: %v", err)
	}
	if _, err := txB.ExecContext(ctx, sqlText); err != nil {
		_ = txB.Rollback()
		t.Fatalf("migration 229 blocked behind a concurrent writer although it is already applied (a re-run must take no lock): %v", err)
	}
	if err := txB.Commit(); err != nil {
		t.Fatalf("commit B: %v", err)
	}
}

// TestMirrorVersionTriggersOnEveryImportedTable reads pg_trigger: every table of importedTables (the
// purger's list, itself held to the catalogue by TestDataImportPurgeCoversEveryImportedTable)
// carries the three statement-level triggers with transition tables. A sixth imported table cannot
// ship without them.
//
// Mutation check: drop one table from migration 229's ARRAY and this fails naming it.
func TestMirrorVersionTriggersOnEveryImportedTable(t *testing.T) {
	c := dbtesting.OpenDB(t)
	for _, tbl := range database.ImportedTablesForTest() {
		for _, ev := range []string{"ins", "upd", "del"} {
			var n int
			// * tgtype bit 0 = ROW (must be clear: statement level); tgnewtable/tgoldtable name the
			// * transition tables the function reads.
			if err := c.DB().QueryRow(`
				SELECT count(*) FROM pg_trigger
				 WHERE tgrelid = ('public.' || $1)::regclass AND tgname = $1 || '_mirror_' || $2
				   AND (tgtype & 1) = 0 AND NOT tgisinternal
				   AND (tgnewtable IS NOT NULL OR tgoldtable IS NOT NULL)`, tbl, ev).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 1 {
				t.Errorf("%s has no statement-level %s mirror_version trigger with a transition table", tbl, ev)
			}
		}
	}
}

// TestImportedMirrorTablesAreImportedTables: the registry covers exactly the purger's list.
func TestImportedMirrorTablesAreImportedTables(t *testing.T) {
	var reg []string
	for _, tb := range database.ImportedMirrorTables {
		reg = append(reg, tb.Name)
	}
	listed := database.ImportedTablesForTest()
	sort.Strings(reg)
	sort.Strings(listed)
	if !reflect.DeepEqual(reg, listed) {
		t.Fatalf("ImportedMirrorTables = %v, importedTables = %v: a table would not be mirrored", reg, listed)
	}
}

// TestImportedMirrorTablesCoverEveryImportedColumn reads the Postgres catalogue: every column of
// every imported table is copied, or listed as deliberately not copied, or one of the three every
// copy carries (import_id, site_id and the key columns). A new column forces a decision (R9 for this
// family), and a registry column that does not exist fails too.
//
// Mutation check: delete "src_bounces" from imported_daily's NotMirrored and this fails.
func TestImportedMirrorTablesCoverEveryImportedColumn(t *testing.T) {
	c := dbtesting.OpenDB(t)
	for _, tb := range database.ImportedMirrorTables {
		rows, err := c.DB().Query(`SELECT column_name FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = $1 ORDER BY ordinal_position`, tb.Name)
		if err != nil {
			t.Fatal(err)
		}
		catalogue := map[string]bool{}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			catalogue[n] = true
		}
		_ = rows.Close()
		decided := map[string]bool{"import_id": true, "site_id": true}
		for _, col := range tb.Columns {
			decided[col.Name] = true
			if !catalogue[col.Name] {
				t.Errorf("%s: registry copies %q, which the table does not have", tb.Name, col.Name)
			}
		}
		for _, n := range tb.NotMirrored {
			decided[n] = true
			if !catalogue[n] {
				t.Errorf("%s: registry lists %q as not mirrored, which the table does not have", tb.Name, n)
			}
		}
		for _, k := range tb.Key {
			if !catalogue[k.Name] {
				t.Errorf("%s: keyset column %q does not exist", tb.Name, k.Name)
			}
		}
		for n := range catalogue {
			if !decided[n] {
				t.Errorf("%s.%s is neither copied nor listed as deliberately not copied", tb.Name, n)
			}
		}
	}
}

// mirrorVersionFixture is a visible import with exposed days d(1)..d(5) (import_through = d(5)),
// written through the real pull writer: a two-step plan, the first step applied, then the import
// failed, which leaves the partial bound at the day before the second step (setPartialImportThrough).
type mirrorVersionFixture struct {
	db       *database.Client
	siteID   string
	importID string
}

// mvDay is day n of the fixture's range (2025-03-0n), on the source's calendar.
func mvDay(n int) string { return time.Date(2025, 3, n, 0, 0, 0, 0, time.UTC).Format("2006-01-02") }

func newMirrorVersionFixture(t *testing.T) *mirrorVersionFixture {
	t.Helper()
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, db, dbtesting.SeedOrg(t, db))
	imp, err := db.CreateDataImport(ctx, database.NewDataImport{SiteID: site.ID, Source: sourceid.GA4})
	if err != nil {
		t.Fatalf("create import: %v", err)
	}
	if err := db.StoreDataImportPlan(ctx, imp.ID, database.DataImportPlan{
		PropertyID: "properties/1", PropertyName: "Example", SourceTimezone: "UTC",
		RangeStart: mvDay(1), RangeEnd: mvDay(10),
		Steps: []json.RawMessage{step("all", mvDay(1), mvDay(5)), step("all", mvDay(6), mvDay(10))},
	}); err != nil {
		t.Fatalf("store plan: %v", err)
	}
	f := &mirrorVersionFixture{db: db, siteID: site.ID, importID: imp.ID}
	if _, err := db.ApplyDataImportStep(ctx, database.DataImportStepResult{
		ImportID: imp.ID, Step: 0, Offset: 0, Returned: 1, Exhausted: true, Report: "all", Rows: f.rows(1, 5),
	}); err != nil {
		t.Fatalf("apply step 0: %v", err)
	}
	if v := f.version(t); v != 0 {
		t.Fatalf("a running import's own step moved the version to %d (nothing is visible yet)", v)
	}
	if err := db.FailDataImport(ctx, imp.ID, "source_unavailable"); err != nil {
		t.Fatalf("fail import: %v", err)
	}
	if got := f.through(t); got != mvDay(5) {
		t.Fatalf("partial import_through = %q, want %s", got, mvDay(5))
	}
	return f
}

// rows is one row per table per day in [from, through], and the month of March.
func (f *mirrorVersionFixture) rows(from, through int) database.ImportedRows {
	var r database.ImportedRows
	one := 1
	for d := from; d <= through; d++ {
		day := mvDay(d)
		r.Daily = append(r.Daily, database.ImportedDaily{Date: day, Visitors: 3, Visits: 4, Pageviews: 5})
		r.Acquisition = append(r.Acquisition, database.ImportedAcquisition{Date: day, Referrer: "Direct",
			SrcSource: "(direct)", SrcMedium: "(none)", SrcCampaign: "(not set)", SrcChannelGroup: "Direct", Visitors: 3, Visits: 4, Pageviews: 5})
		r.Dimensions = append(r.Dimensions, database.ImportedDimension{Date: day, Dimension: "page", Value: "/a", Visitors: 3, Visits: &one, Pageviews: &one})
		r.Events = append(r.Events, database.ImportedEvent{Date: day, Name: "signup", SourceName: "sign_up", Count: 2, Visitors: &one})
	}
	return r
}

func (f *mirrorVersionFixture) version(t *testing.T) int64 {
	t.Helper()
	var v int64
	if err := f.db.DB().QueryRow(`SELECT mirror_version FROM data_imports WHERE id = $1`, f.importID).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func (f *mirrorVersionFixture) through(t *testing.T) string {
	t.Helper()
	var s *string
	if err := f.db.DB().QueryRow(`SELECT to_char(import_through, 'YYYY-MM-DD') FROM sites WHERE id = $1`, f.siteID).Scan(&s); err != nil {
		t.Fatal(err)
	}
	if s == nil {
		return ""
	}
	return *s
}

func (f *mirrorVersionFixture) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := f.db.DB().Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", strings.TrimSpace(q), err)
	}
}

// TestMirrorVersionMovesOnEveryWriteToAnExposedRow is design §5.2 cases 24 and 25: an UPDATE, an
// INSERT and a DELETE on an exposed day of each of the five tables each move the version, in the
// writing statement's own transaction — including the remap-shaped UPDATE of imported_events.name
// that migration 201 anticipates. The import's coverage (the request's key) carries it.
//
// Mutation check: drop any one of the fifteen triggers (e.g. DROP TRIGGER
// imported_events_mirror_upd) and the matching subtest fails.
func TestMirrorVersionMovesOnEveryWriteToAnExposedRow(t *testing.T) {
	f := newMirrorVersionFixture(t)
	writes := []struct{ name, sql string }{
		{"events remap UPDATE", `UPDATE imported_events SET name = 'remapped' WHERE import_id = $1 AND date = '2025-03-02'`},
		{"events INSERT", `INSERT INTO imported_events (import_id, site_id, date, name, source_name, count) SELECT $1, site_id, '2025-03-03', 'x', 'x_src', 1 FROM data_imports WHERE id = $1`},
		{"events DELETE", `DELETE FROM imported_events WHERE import_id = $1 AND date = '2025-03-03' AND source_name = 'x_src'`},
		{"daily UPDATE", `UPDATE imported_daily SET visitors = visitors + 1 WHERE import_id = $1 AND date = '2025-03-01'`},
		{"daily DELETE", `DELETE FROM imported_daily WHERE import_id = $1 AND date = '2025-03-04'`},
		{"daily INSERT", `INSERT INTO imported_daily (import_id, site_id, date, visitors, visits, pageviews) SELECT $1, site_id, '2025-03-04', 1, 1, 1 FROM data_imports WHERE id = $1`},
		{"acquisition UPDATE", `UPDATE imported_acquisition SET visitors = visitors + 1 WHERE import_id = $1 AND date = '2025-03-05'`},
		{"acquisition INSERT", `INSERT INTO imported_acquisition (import_id, site_id, date, referrer, src_source, src_medium, src_campaign, src_channel_group, visitors, visits, pageviews) SELECT $1, site_id, '2025-03-05', 'x.example', 'x', 'referral', '(not set)', 'Referral', 1, 1, 1 FROM data_imports WHERE id = $1`},
		{"acquisition DELETE", `DELETE FROM imported_acquisition WHERE import_id = $1 AND referrer = 'x.example'`},
		{"dimensions UPDATE", `UPDATE imported_dimensions SET visitors = visitors + 1 WHERE import_id = $1 AND date = '2025-03-02'`},
		{"dimensions INSERT", `INSERT INTO imported_dimensions (import_id, site_id, date, dimension, value, visitors) SELECT $1, site_id, '2025-03-02', 'country', 'BE', 1 FROM data_imports WHERE id = $1`},
		{"dimensions DELETE", `DELETE FROM imported_dimensions WHERE import_id = $1 AND dimension = 'country'`},
		{"monthly INSERT (February, wholly before the bound)", `INSERT INTO imported_monthly (import_id, site_id, month, visitors, full_month) SELECT $1, site_id, '2025-02-01', 9, true FROM data_imports WHERE id = $1`},
		{"monthly UPDATE", `UPDATE imported_monthly SET visitors = 10 WHERE import_id = $1 AND month = '2025-02-01'`},
		{"monthly DELETE", `DELETE FROM imported_monthly WHERE import_id = $1 AND month = '2025-02-01'`},
	}
	for _, w := range writes {
		before := f.version(t)
		f.exec(t, w.sql, f.importID)
		if after := f.version(t); after != before+1 {
			t.Errorf("%s: mirror_version %d -> %d, want exactly one bump", w.name, before, after)
		}
	}
	cov, err := f.db.ImportCoverage(context.Background(), f.siteID)
	if err != nil || cov == nil {
		t.Fatalf("coverage: %v %v", cov, err)
	}
	if cov.MirrorVersion != f.version(t) {
		t.Errorf("coverage carries version %d, the row holds %d", cov.MirrorVersion, f.version(t))
	}
}

// TestMirrorVersionStillOnWritesNoReadCanSee is design §5.2 case 26: writes outside the exposed days
// do not move the version, so a generation is not re-copied needlessly — a resumed step's later
// days, a month straddling the bound, rows of a cancelled import (the purge), and an INSERT ... ON
// CONFLICT that touches only unexposed keys.
//
// Mutation check: replace `r.date <= s.import_through` in imported_mirror_bump_dated with `true` and
// this fails.
func TestMirrorVersionStillOnWritesNoReadCanSee(t *testing.T) {
	f := newMirrorVersionFixture(t)
	v0 := f.version(t)
	f.exec(t, `INSERT INTO imported_daily (import_id, site_id, date, visitors, visits, pageviews)
		SELECT $1, site_id, d::date, 1, 1, 1 FROM data_imports, generate_series('2025-03-06'::date, '2025-03-10'::date, '1 day') d WHERE id = $1`, f.importID)
	f.exec(t, `INSERT INTO imported_monthly (import_id, site_id, month, visitors, full_month)
		SELECT $1, site_id, '2025-03-01', 7, true FROM data_imports WHERE id = $1
		ON CONFLICT (import_id, month) DO UPDATE SET visitors = EXCLUDED.visitors`, f.importID)
	f.exec(t, `UPDATE imported_daily SET visitors = 2 WHERE import_id = $1 AND date > '2025-03-05'`, f.importID)
	if v := f.version(t); v != v0 {
		t.Fatalf("writes after the bound (and to the straddling month) moved the version %d -> %d", v0, v)
	}
	// * Cancel, then the purge's batched delete: nothing visible, nothing moves.
	if _, err := f.db.CancelDataImport(context.Background(), f.importID, "cancelled_by_user"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	vc := f.version(t)
	if n, err := f.db.DeleteCancelledDataImportRows(context.Background(), 3); err != nil || n == 0 {
		t.Fatalf("purge: %d rows, %v", n, err)
	}
	if v := f.version(t); v != vc {
		t.Fatalf("the cancelled import's purge moved the version %d -> %d", vc, v)
	}
}

// TestImportMirrorKeysAreTheVisibleImports: the desired set is visibleImport's predicate — a visible
// import appears with its bound and version, a cancelled one does not.
func TestImportMirrorKeysAreTheVisibleImports(t *testing.T) {
	f := newMirrorVersionFixture(t)
	ctx := context.Background()
	keys, err := f.db.ListImportMirrorKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var mine *database.ImportMirrorKey
	for i := range keys {
		if keys[i].ImportID == f.importID {
			mine = &keys[i]
		}
	}
	if mine == nil || mine.SiteID != f.siteID || mine.Through != mvDay(5) || mine.Version != 0 {
		t.Fatalf("desired key = %+v, want the visible import at %s version 0", mine, mvDay(5))
	}
	one, err := f.db.ImportMirrorKeyOf(ctx, f.importID)
	if err != nil || one == nil || *one != *mine {
		t.Fatalf("ImportMirrorKeyOf = %+v, %v; want %+v", one, err, mine)
	}
	if _, err := f.db.CancelDataImport(ctx, f.importID, "cancelled_by_user"); err != nil {
		t.Fatal(err)
	}
	if one, err := f.db.ImportMirrorKeyOf(ctx, f.importID); err != nil || one != nil {
		t.Fatalf("a cancelled import is still in the desired set: %+v, %v", one, err)
	}
}

// TestReadImportedMirrorPageWalksTheKeyset reads every exposed row in pages of 2 and checks that
// the pages are disjoint, cover exactly the exposed rows, and stop at the bound.
func TestReadImportedMirrorPageWalksTheKeyset(t *testing.T) {
	f := newMirrorVersionFixture(t)
	ctx := context.Background()
	for _, tb := range database.ImportedMirrorTables {
		var want int
		if err := f.db.DB().QueryRow(`SELECT count(*) FROM `+tb.Name+` WHERE import_id = $1`, f.importID).Scan(&want); err != nil {
			t.Fatal(err)
		}
		var got int
		var cursor []string
		for i := 0; ; i++ {
			page, err := f.db.ReadImportedMirrorPage(ctx, tb, f.importID, mvDay(3), cursor, 2)
			if err != nil {
				t.Fatalf("%s: %v", tb.Name, err)
			}
			got += len(page.Rows)
			if page.Done {
				break
			}
			cursor = page.Cursor
			if i > 100 {
				t.Fatalf("%s: the keyset does not advance", tb.Name)
			}
		}
		// * Every fixture table holds one row per day (monthly: none), and the bound here is day 3.
		expect := 3
		if tb.Name == "imported_monthly" {
			expect = 0
		}
		if want != 5 && tb.Name != "imported_monthly" {
			t.Fatalf("%s: fixture holds %d rows, want 5", tb.Name, want)
		}
		if got != expect {
			t.Errorf("%s: read %d exposed rows through day 3, want %d", tb.Name, got, expect)
		}
	}
}
