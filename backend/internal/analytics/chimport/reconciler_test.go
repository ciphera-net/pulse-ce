package chimport_test

// The imported-history mirror against a real Postgres and ClickHouse (PUL-17; design §5.3, the
// mirror tests). Env: TEST_DATABASE_URL (Postgres, migrated), TEST_CLICKHOUSE_ADDR, and the writer
// identity CLICKHOUSE_TEST_IMPORT_MIRROR_WRITER_USERNAME/PASSWORD — in CI pulse_backend_writer with
// exactly the production grant on pulse_imported.* and the production profile (cdc-test.yml), so a
// statement the grant or the profile refuses fails here. Unset, the unrestricted fixture login
// CLICKHOUSE_TEST_WRITER_USERNAME/PASSWORD stands in. Imports are written through the real writers
// (CreateDataImport → StoreDataImportPlan → ApplyDataImportStep → CompleteDataImport), and each test
// scopes its reconciler to its own imports (chimport.OnlyImports), so tests never retire each
// other's generations.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chimport"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

func chAddr(t *testing.T) string {
	t.Helper()
	a := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if a == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping the imported-history mirror tests")
	}
	return a
}

func openCH(t *testing.T, user, password string) chdriver.Conn {
	t.Helper()
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{chAddr(t)},
		Auth: clickhouse.Auth{Database: "pulse", Username: user, Password: password},
	})
	if err != nil {
		t.Fatalf("open clickhouse: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// writerConn is the identity under test; adminConn reads independently of it.
func writerConn(t *testing.T) chdriver.Conn {
	t.Helper()
	if u := os.Getenv("CLICKHOUSE_TEST_IMPORT_MIRROR_WRITER_USERNAME"); u != "" {
		return openCH(t, u, os.Getenv("CLICKHOUSE_TEST_IMPORT_MIRROR_WRITER_PASSWORD"))
	}
	return adminConn(t)
}

func adminConn(t *testing.T) chdriver.Conn {
	t.Helper()
	return openCH(t, os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD"))
}

// fixture is one completed import written through the real pull writer.
type fixture struct {
	db       *database.Client
	store    *chimport.Store
	admin    chdriver.Conn
	siteID   string
	importID string
	now      time.Time
}

func day(y int, m time.Month, d int) string {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
}

// importRows covers every column kind: NULL and set nullable counts and tags, a monthly row for a
// whole month, and a day in 2005 (before 1970 is not needed: Date32 starts in 1900).
func importRows() database.ImportedRows {
	ptr := func(v int) *int { return &v }
	s := func(v string) *string { return &v }
	var r database.ImportedRows
	for _, d := range []string{day(2005, 3, 1), day(2025, 2, 1), day(2025, 2, 2), day(2025, 2, 28), day(2025, 3, 1)} {
		r.Daily = append(r.Daily, database.ImportedDaily{Date: d, Visitors: 10, Visits: 12, Pageviews: 30})
		r.Acquisition = append(r.Acquisition,
			database.ImportedAcquisition{Date: d, Referrer: "Direct", SrcSource: "(direct)", SrcMedium: "(none)", SrcCampaign: "(not set)",
				SrcChannelGroup: "Direct", Visitors: 4, Visits: 5, Pageviews: 9},
			database.ImportedAcquisition{Date: d, Referrer: "google.com", UTMSource: s("google"), UTMMedium: s("cpc"), UTMCampaign: s("spring"),
				SrcSource: "google", SrcMedium: "cpc", SrcCampaign: "spring", SrcChannelGroup: "Paid Search", Visitors: 6, Visits: 7, Pageviews: 21})
		r.Dimensions = append(r.Dimensions,
			database.ImportedDimension{Date: d, Dimension: "page", Value: "/a", Visitors: 6, Visits: ptr(7), Pageviews: ptr(20)},
			database.ImportedDimension{Date: d, Dimension: "region", Parent: "BE", Value: "Flanders", Visitors: 3},
			database.ImportedDimension{Date: d, Dimension: "language", Value: "nl", Visitors: 2, Visits: ptr(2)})
		r.Events = append(r.Events,
			database.ImportedEvent{Date: d, Name: "signup", SourceName: "sign_up", Visitors: ptr(2), Count: 3},
			database.ImportedEvent{Date: d, Name: "signup", SourceName: "Sign Up (mobile)", Count: 1})
	}
	r.Monthly = append(r.Monthly, database.ImportedMonthly{Month: day(2025, 2, 1), Visitors: 15, FullMonth: true})
	return r
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	db := dbtesting.OpenDB(t)
	f := &fixture{db: db, admin: adminConn(t), now: time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)}
	f.store = chimport.NewStore(writerConn(t))
	if err := f.store.ApplySchema(ctx); err != nil {
		t.Fatalf("apply schema as the writer identity: %v", err)
	}
	site := dbtesting.SeedSite(t, db, dbtesting.SeedOrg(t, db))
	f.siteID = site.ID
	imp, err := db.CreateDataImport(ctx, database.NewDataImport{SiteID: site.ID, Source: sourceid.GA4})
	if err != nil {
		t.Fatalf("create import: %v", err)
	}
	f.importID = imp.ID
	if err := db.StoreDataImportPlan(ctx, imp.ID, database.DataImportPlan{
		PropertyID: "properties/1", PropertyName: "Example", SourceTimezone: "UTC",
		RangeStart: day(2005, 3, 1), RangeEnd: day(2025, 3, 1),
		Steps: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"report":"all","start":%q,"end":%q}`, day(2005, 3, 1), day(2025, 3, 1)))},
	}); err != nil {
		t.Fatalf("store plan: %v", err)
	}
	if _, err := db.ApplyDataImportStep(ctx, database.DataImportStepResult{
		ImportID: imp.ID, Step: 0, Offset: 0, Returned: 1, Exhausted: true, Report: "all", Rows: importRows(),
	}); err != nil {
		t.Fatalf("apply rows: %v", err)
	}
	if err := db.CompleteDataImport(ctx, imp.ID); err != nil {
		t.Fatalf("complete: %v", err)
	}
	return f
}

func (f *fixture) reconciler(t *testing.T, cfg chimport.Config) *chimport.Reconciler {
	t.Helper()
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return f.now }
	}
	cfg.OnlyImports = []string{f.importID}
	return chimport.NewReconciler(f.db, f.store, nil, cfg)
}

func (f *fixture) tick(t *testing.T, r *chimport.Reconciler) {
	t.Helper()
	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
}

func (f *fixture) gens(t *testing.T) []chimport.Generation {
	t.Helper()
	all, err := f.store.Generations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []chimport.Generation
	for _, g := range all {
		if g.ImportID == f.importID {
			out = append(out, g)
		}
	}
	return out
}

func (f *fixture) key(t *testing.T) database.ImportMirrorKey {
	t.Helper()
	k, err := f.db.ImportMirrorKeyOf(context.Background(), f.importID)
	if err != nil || k == nil {
		t.Fatalf("key: %v %v", k, err)
	}
	return *k
}

// readyGen returns the one ready generation, failing unless there is exactly one.
func (f *fixture) readyGen(t *testing.T) chimport.Generation {
	t.Helper()
	var ready []chimport.Generation
	for _, g := range f.gens(t) {
		if g.State == chimport.StateReady {
			ready = append(ready, g)
		}
	}
	if len(ready) != 1 {
		t.Fatalf("want exactly one ready generation, have %v", chimport.SortedStates(f.gens(t)))
	}
	return ready[0]
}

// chRows returns a table's rows of one generation as sorted text, via the admin login.
func (f *fixture) chRows(t *testing.T, table, cols, gen string) []string {
	t.Helper()
	rows, err := f.admin.Query(context.Background(), fmt.Sprintf(
		"SELECT toString(tuple(%s)) FROM pulse_imported.%s WHERE import_id = {i:UUID} AND gen = {g:UUID}", cols, table),
		clickhouse.Named("i", f.importID), clickhouse.Named("g", gen))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// pgRows returns the same projection from Postgres, rendered the way ClickHouse renders a tuple.
func (f *fixture) pgRows(t *testing.T, query string) []string {
	t.Helper()
	rows, err := f.db.DB().Query(query, f.importID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// TestMirrorCopiesTheVisibleImportExactly: one pass copies every exposed row of the five tables into
// one generation, keyed by the visible triple, and marks it ready; its rows equal Postgres's row
// for row (dimensions and events compared in full, NULLs and a 2005 day included); a second pass
// changes nothing (idempotence: still exactly one ready generation, no new copy).
func TestMirrorCopiesTheVisibleImportExactly(t *testing.T) {
	f := newFixture(t)
	r := f.reconciler(t, chimport.Config{})
	f.tick(t, r)
	g := f.readyGen(t)
	k := f.key(t)
	if g.Through != k.Through || g.Version != k.Version || g.SiteID != f.siteID {
		t.Fatalf("generation key %s/%d/%s, want %s/%d/%s", g.Through, g.Version, g.SiteID, k.Through, k.Version, f.siteID)
	}
	if g.Rows != 5+10+15+10+1 {
		t.Errorf("generation rows = %d, want 41", g.Rows)
	}
	got := f.chRows(t, "imported_dimensions", "dimension, toString(date), parent, value, visitors, visits, pageviews", g.Gen)
	want := f.pgRows(t, `SELECT format('(''%s'',''%s'',''%s'',''%s'',%s,%s,%s)', dimension, to_char(date, 'YYYY-MM-DD'), parent, value,
		visitors, COALESCE(visits::text, 'NULL'), COALESCE(pageviews::text, 'NULL')) FROM imported_dimensions WHERE import_id = $1`)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("imported_dimensions differ:\nclickhouse %v\npostgres   %v", got, want)
	}
	got = f.chRows(t, "imported_events", "toString(date), name, visitors, count", g.Gen)
	want = f.pgRows(t, `SELECT format('(''%s'',''%s'',%s,%s)', to_char(date, 'YYYY-MM-DD'), name, COALESCE(visitors::text, 'NULL'), count)
		FROM imported_events WHERE import_id = $1`)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("imported_events differ:\nclickhouse %v\npostgres   %v", got, want)
	}
	got = f.chRows(t, "imported_acquisition", "toString(date), referrer, utm_source, utm_medium, utm_campaign, visitors, visits, pageviews", g.Gen)
	want = f.pgRows(t, `SELECT format('(''%s'',''%s'',%s,%s,%s,%s,%s,%s)', to_char(date, 'YYYY-MM-DD'), referrer,
		COALESCE(quote_literal(utm_source), 'NULL'), COALESCE(quote_literal(utm_medium), 'NULL'), COALESCE(quote_literal(utm_campaign), 'NULL'),
		visitors, visits, pageviews) FROM imported_acquisition WHERE import_id = $1`)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("imported_acquisition differ:\nclickhouse %v\npostgres   %v", got, want)
	}
	got = f.chRows(t, "imported_monthly", "toString(month), visitors, full_month", g.Gen)
	if fmt.Sprint(got) != "[('2025-02-01',15,true)]" {
		t.Errorf("imported_monthly = %v", got)
	}

	f.tick(t, r)
	if again := f.readyGen(t); again.Gen != g.Gen {
		t.Fatalf("a second pass re-copied the same key: %s then %s", g.Gen, again.Gen)
	}
	if n := len(f.gens(t)); n != 1 {
		t.Fatalf("a second pass left %d generations: %v", n, chimport.SortedStates(f.gens(t)))
	}
}

// TestMirrorRecopiesAtTheNewKeyAndRetiresTheOld is the remap case (§5.2 case 24): an UPDATE of an
// exposed imported_events.name moves the version; the next pass copies the new key and retires the
// old generation, which stays readable for the grace period and is then collected — its rows and
// its marker gone.
func TestMirrorRecopiesAtTheNewKeyAndRetiresTheOld(t *testing.T) {
	f := newFixture(t)
	r := f.reconciler(t, chimport.Config{})
	f.tick(t, r)
	old := f.readyGen(t)
	if _, err := f.db.DB().Exec(`UPDATE imported_events SET name = 'register' WHERE import_id = $1 AND source_name = 'sign_up'`, f.importID); err != nil {
		t.Fatal(err)
	}
	f.tick(t, r)
	cur := f.readyGen(t)
	if cur.Gen == old.Gen || cur.Version != old.Version+1 {
		t.Fatalf("after a remap the ready generation is %s v%d (old %s v%d)", cur.Gen, cur.Version, old.Gen, old.Version)
	}
	counts := map[string]int{}
	for _, n := range f.chRows(t, "imported_events", "name", cur.Gen) {
		counts[n]++
	}
	if counts["('register')"] != 5 || counts["('signup')"] != 5 || len(counts) != 2 {
		t.Fatalf("the re-copy's event names = %v, want 5 register and 5 signup", counts)
	}
	var states []string
	for _, g := range f.gens(t) {
		if g.Gen == old.Gen {
			states = append(states, g.State)
		}
	}
	if fmt.Sprint(states) != "[retired]" {
		t.Fatalf("old generation states %v, want [retired]", states)
	}
	if n := len(f.chRows(t, "imported_daily", "date", old.Gen)); n == 0 {
		t.Fatal("the retired generation's rows were removed before its grace period")
	}
	f.now = f.now.Add(chimport.DefaultRetireGrace + time.Minute)
	f.tick(t, r)
	for _, g := range f.gens(t) {
		if g.Gen == old.Gen {
			t.Fatalf("the retired generation is still listed after its grace: %s", g.State)
		}
	}
	for _, tb := range database.ImportedMirrorTables {
		if n := len(f.chRows(t, tb.Name, "1", old.Gen)); n != 0 {
			t.Errorf("%s still holds %d rows of the collected generation", tb.Name, n)
		}
	}
	if n := len(f.chRows(t, "imported_daily", "date", cur.Gen)); n != 5 {
		t.Errorf("the live generation lost rows to the collection: %d daily rows", n)
	}
}

// TestMirrorCancelledImportIsRetiredThenCollected (Q6): a cancelled import's generation is retired by
// the next pass and its rows leave ClickHouse after the grace.
func TestMirrorCancelledImportIsRetiredThenCollected(t *testing.T) {
	f := newFixture(t)
	r := f.reconciler(t, chimport.Config{})
	f.tick(t, r)
	g := f.readyGen(t)
	if _, err := f.db.CancelDataImport(context.Background(), f.importID, "cancelled_by_user"); err != nil {
		t.Fatal(err)
	}
	f.tick(t, r)
	if gs := f.gens(t); len(gs) != 1 || gs[0].State != chimport.StateRetired {
		t.Fatalf("after a cancel: %v, want the one generation retired", chimport.SortedStates(gs))
	}
	f.now = f.now.Add(chimport.DefaultRetireGrace + time.Second)
	f.tick(t, r)
	if gs := f.gens(t); len(gs) != 0 {
		t.Fatalf("after the grace: %v, want nothing", chimport.SortedStates(gs))
	}
	if n := len(f.chRows(t, "imported_dimensions", "1", g.Gen)); n != 0 {
		t.Fatalf("%d dimension rows of a cancelled import remain", n)
	}
}

// TestMirrorWriteBetweenPagesNeverGoesReady (§5.3): an exposed-row write committed after the first
// page and before the last leaves the generation `copying` — never ready, so never read — and the
// next pass copies the new version.
//
// Mutation check: delete the after-the-last-page key re-read in stream (return stamp, nil
// unconditionally) and the first pass goes ready on a copy that read two states.
func TestMirrorWriteBetweenPagesNeverGoesReady(t *testing.T) {
	f := newFixture(t)
	r := f.reconciler(t, chimport.Config{PageRows: 1})
	wrote := false
	chimport.SetAfterFirstPage(r, func() {
		if wrote {
			return
		}
		wrote = true
		if _, err := f.db.DB().Exec(`UPDATE imported_daily SET visitors = visitors + 100 WHERE import_id = $1 AND date = '2025-03-01'`, f.importID); err != nil {
			t.Errorf("the write between pages: %v", err)
		}
	})
	f.tick(t, r)
	for _, g := range f.gens(t) {
		if g.State == chimport.StateReady {
			t.Fatalf("a copy whose key moved between its pages went ready: %+v", g)
		}
	}
	if gs := f.gens(t); len(gs) != 1 || gs[0].State != chimport.StateCopying {
		t.Fatalf("want the interrupted copy left `copying`, have %v", chimport.SortedStates(gs))
	}
	f.tick(t, r)
	g := f.readyGen(t)
	if k := f.key(t); g.Version != k.Version || k.Version != 1 {
		t.Fatalf("ready at version %d, key at %d (want 1)", g.Version, k.Version)
	}
	if s := g.Stamp["imported_daily.visitors"]; s != 5*10+100 {
		t.Fatalf("the ready copy's daily visitors sum to %d, want %d", s, 5*10+100)
	}
	// * The interrupted attempt is a dead `copying` row: retired once it is older than the TTL,
	// * collected after the grace.
	f.now = f.now.Add(chimport.DefaultCopyingTTL + time.Second)
	f.tick(t, r)
	f.now = f.now.Add(chimport.DefaultRetireGrace + time.Second)
	f.tick(t, r)
	if gs := f.gens(t); len(gs) != 1 || gs[0].State != chimport.StateReady {
		t.Fatalf("after the TTL and the grace: %v, want only the ready generation", chimport.SortedStates(gs))
	}
}

// TestMirrorDriftCheckRetiresAWriteThatBypassedTheTriggers (§5.3 drift): an exposed-row UPDATE made
// with session_replication_role = replica (triggers off) leaves the key unchanged; the drift check
// finds the content changed, counts it, retires the generation (reads miss to Postgres) and the next
// pass re-copies. A remap that keeps every count (only `name` changes) is caught by the content hash.
//
// Mutation check: compare the stamps without the hash (Diff(..., false)) in checkDrift and this
// fails: the counts are unchanged.
func TestMirrorDriftCheckRetiresAWriteThatBypassedTheTriggers(t *testing.T) {
	f := newFixture(t)
	r := f.reconciler(t, chimport.Config{})
	f.tick(t, r)
	before := f.readyGen(t)
	ctx := context.Background()
	conn, err := f.db.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `SET session_replication_role = replica`); err != nil {
		t.Skipf("cannot bypass triggers here (needs superuser): %v", err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE imported_events SET name = 'bypassed' WHERE import_id = $1 AND source_name = 'sign_up'`, f.importID); err != nil {
		t.Fatal(err)
	}
	_, _ = conn.ExecContext(ctx, `RESET session_replication_role`)
	if k := f.key(t); k.Version != before.Version {
		t.Fatalf("control: the bypassing write moved the version (%d -> %d)", before.Version, k.Version)
	}
	pg0 := testutil.ToFloat64(metrics.ImportMirrorDriftTotal.WithLabelValues("postgres"))
	ch0 := testutil.ToFloat64(metrics.ImportMirrorDriftTotal.WithLabelValues("clickhouse"))
	f.now = f.now.Add(chimport.DefaultDriftEvery + time.Minute)
	if err := r.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if d := testutil.ToFloat64(metrics.ImportMirrorDriftTotal.WithLabelValues("postgres")) - pg0; d != 1 {
		t.Fatalf("drift counter {side=postgres} rose by %v, want 1", d)
	}
	if d := testutil.ToFloat64(metrics.ImportMirrorDriftTotal.WithLabelValues("clickhouse")) - ch0; d != 0 {
		t.Fatalf("drift counter {side=clickhouse} rose by %v, want 0: ClickHouse still holds what was copied", d)
	}
	var stateOfOld string
	for _, g := range f.gens(t) {
		if g.Gen == before.Gen {
			stateOfOld = g.State
		}
	}
	if stateOfOld != chimport.StateRetired {
		t.Fatalf("the drifted generation is %q, want retired", stateOfOld)
	}
	f.tick(t, r)
	after := f.readyGen(t)
	if after.Gen == before.Gen || after.Stamp["imported_events.hash"] == before.Stamp["imported_events.hash"] {
		t.Fatalf("the re-copy did not pick up the bypassing write")
	}
}

// TestMirrorDriftCheckRetiresAGenerationWhoseClickHouseRowsWereDeleted: rows of a READY generation
// deleted in ClickHouse directly (a hand-run ALTER TABLE … DELETE on pulse_imported; Postgres and the
// key untouched) are invisible to every read — a request only checks that the generation is ready —
// until the drift check re-stamps the generation's own rows: it counts the difference under
// side="clickhouse" (not "postgres"), retires the generation so the dashboard's generation lookup no
// longer finds it (the request is served by Postgres, counted mirror_not_ready), and the next pass
// re-copies the visible key whole.
//
// Mutation check: drop the Store.StampOf comparison from checkDrift (the Postgres-only check this
// replaced) and the drift pass finds nothing — the counter does not move and the generation stays
// ready on its partial rows.
func TestMirrorDriftCheckRetiresAGenerationWhoseClickHouseRowsWereDeleted(t *testing.T) {
	f := newFixture(t)
	r := f.reconciler(t, chimport.Config{})
	f.tick(t, r)
	before := f.readyGen(t)
	k := f.key(t)
	ctx := context.Background()
	dash := dashboardClient(t)
	if gen, ok, err := dash.ImportedGeneration(ctx, k); err != nil || !ok || gen != before.Gen {
		t.Fatalf("control: the dashboard's lookup before the delete = %q %v %v, want %s", gen, ok, err, before.Gen)
	}

	delCtx := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"mutations_sync": 2}))
	if err := f.admin.Exec(delCtx, `ALTER TABLE pulse_imported.imported_daily DELETE
		WHERE import_id = {i:UUID} AND gen = {g:UUID} AND date = '2025-03-01'`,
		clickhouse.Named("i", f.importID), clickhouse.Named("g", before.Gen)); err != nil {
		t.Fatalf("delete in ClickHouse: %v", err)
	}
	if n := len(f.chRows(t, "imported_daily", "date", before.Gen)); n != 4 {
		t.Fatalf("control: the generation holds %d daily rows after the delete, want 4", n)
	}
	if k2 := f.key(t); k2.Version != k.Version || k2.Through != k.Through {
		t.Fatalf("control: a ClickHouse-only delete moved the Postgres key (%+v -> %+v)", k, k2)
	}

	// * Before the drift check is due nothing notices: a pass leaves the partial generation ready.
	f.tick(t, r)
	if g := f.readyGen(t); g.Gen != before.Gen {
		t.Fatalf("control: a pass before the drift check changed the ready generation (%s -> %s)", before.Gen, g.Gen)
	}

	ch0 := testutil.ToFloat64(metrics.ImportMirrorDriftTotal.WithLabelValues("clickhouse"))
	pg0 := testutil.ToFloat64(metrics.ImportMirrorDriftTotal.WithLabelValues("postgres"))
	f.now = f.now.Add(chimport.DefaultDriftEvery + time.Minute)
	if err := r.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if d := testutil.ToFloat64(metrics.ImportMirrorDriftTotal.WithLabelValues("clickhouse")) - ch0; d != 1 {
		t.Fatalf("drift counter {side=clickhouse} rose by %v, want 1", d)
	}
	if d := testutil.ToFloat64(metrics.ImportMirrorDriftTotal.WithLabelValues("postgres")) - pg0; d != 0 {
		t.Fatalf("drift counter {side=postgres} rose by %v, want 0: Postgres was not touched", d)
	}
	var stateOfOld string
	for _, g := range f.gens(t) {
		if g.Gen == before.Gen {
			stateOfOld = g.State
		}
	}
	if stateOfOld != chimport.StateRetired {
		t.Fatalf("the generation that lost rows in ClickHouse is %q, want retired", stateOfOld)
	}
	if gen, ok, err := dash.ImportedGeneration(ctx, k); err != nil || ok {
		t.Fatalf("the dashboard's lookup after the retire = %q %v %v, want no ready generation (Postgres serves, mirror_not_ready)", gen, ok, err)
	}

	f.tick(t, r)
	after := f.readyGen(t)
	if after.Gen == before.Gen || after.Rows != before.Rows {
		t.Fatalf("the re-copy is %s with %d rows, want a new generation with the %d rows copied before", after.Gen, after.Rows, before.Rows)
	}
	if n := len(f.chRows(t, "imported_daily", "date", after.Gen)); n != 5 {
		t.Fatalf("the re-copy holds %d daily rows, want 5", n)
	}
	if gen, ok, err := dash.ImportedGeneration(ctx, k); err != nil || !ok || gen != after.Gen {
		t.Fatalf("the dashboard's lookup after the re-copy = %q %v %v, want %s", gen, ok, err, after.Gen)
	}
}

// dashboardClient is the read path's ClickHouse client, as the dashboard login (CLICKHOUSE_USERNAME:
// pulse_dashboard with SELECT ON pulse_imported.* in CI), for the generation lookup a request runs.
func dashboardClient(t *testing.T) *chdash.Client {
	t.Helper()
	user, pass := os.Getenv("CLICKHOUSE_USERNAME"), os.Getenv("CLICKHOUSE_PASSWORD")
	if user == "" {
		user, pass = os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")
	}
	c, err := chdash.NewClient(context.Background(), chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{chAddr(t)}, Database: "pulse", Username: user, Password: pass,
		MaxOpenConns: 2, MaxIdleConns: 2, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dashboard client: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestMirrorDriftCheckLeavesAnEqualGenerationReady: a drift check that finds nothing changed only
// moves checked_at.
func TestMirrorDriftCheckLeavesAnEqualGenerationReady(t *testing.T) {
	f := newFixture(t)
	r := f.reconciler(t, chimport.Config{})
	f.tick(t, r)
	g := f.readyGen(t)
	f.now = f.now.Add(chimport.DefaultDriftEvery + time.Minute)
	f.tick(t, r)
	again := f.readyGen(t)
	if again.Gen != g.Gen || !again.CheckedAt.After(g.CheckedAt) {
		t.Fatalf("an equal generation: gen %s -> %s, checked_at %v -> %v", g.Gen, again.Gen, g.CheckedAt, again.CheckedAt)
	}
}

// TestMirrorCrashMidCopyLeavesNothingReadable (§5.3): a copy that dies after its rows and before its
// ready marker (the context cancelled there) leaves a `copying` row nothing reads; the next pass
// copies afresh and goes ready.
func TestMirrorCrashMidCopyLeavesNothingReadable(t *testing.T) {
	f := newFixture(t)
	r := f.reconciler(t, chimport.Config{})
	ctx, cancel := context.WithCancel(context.Background())
	chimport.SetBeforeReady(r, cancel)
	if err := r.Tick(ctx); err == nil {
		t.Fatal("a copy whose context ended before its marker reported success")
	}
	for _, g := range f.gens(t) {
		if g.State == chimport.StateReady {
			t.Fatalf("a crashed copy is ready: %+v", g)
		}
	}
	chimport.SetBeforeReady(r, nil)
	f.tick(t, r)
	f.readyGen(t)
}

// TestMirrorDefersALargeCopyDuringThePeakHour: at 19:30 UTC a copy at or above LargeCopyRows waits
// (counted `deferred`, no generation written); at 20:00 it runs.
func TestMirrorDefersALargeCopyDuringThePeakHour(t *testing.T) {
	f := newFixture(t)
	f.now = time.Date(2026, 10, 10, 19, 30, 0, 0, time.UTC)
	r := f.reconciler(t, chimport.Config{LargeCopyRows: 10})
	d0 := testutil.ToFloat64(metrics.ImportMirrorCopyTotal.WithLabelValues("deferred"))
	f.tick(t, r)
	if n := len(f.gens(t)); n != 0 {
		t.Fatalf("a large copy ran in the peak hour: %v", chimport.SortedStates(f.gens(t)))
	}
	if d := testutil.ToFloat64(metrics.ImportMirrorCopyTotal.WithLabelValues("deferred")) - d0; d != 1 {
		t.Fatalf("deferred rose by %v, want 1", d)
	}
	f.now = time.Date(2026, 10, 10, 20, 0, 0, 0, time.UTC)
	f.tick(t, r)
	f.readyGen(t)
}

// TestMirrorRecoversFromADroppedMarkerTable: the copy recovers by itself. Drop the marker table
// by hand (or drop the whole pulse_imported database): the next pass fails on the
// missing table and resets the schema flag, the one after recreates the table, re-copies the
// visible import, and the orphan sweep drops the old generation's rows, which no marker names any
// more.
//
// Mutation check: skip ResetSchema on a failed look in Tick and the second pass fails too.
func TestMirrorRecoversFromADroppedMarkerTable(t *testing.T) {
	f := newFixture(t)
	r := f.reconciler(t, chimport.Config{})
	f.tick(t, r)
	old := f.readyGen(t)
	if err := f.admin.Exec(context.Background(), `DROP TABLE pulse_imported.generations`); err != nil {
		t.Fatal(err)
	}
	if err := r.Tick(context.Background()); err == nil {
		t.Fatal("a pass with the marker table missing reported success")
	}
	f.tick(t, r)
	g := f.readyGen(t)
	if g.Gen == old.Gen || g.Rows != old.Rows {
		t.Fatalf("re-copy %s (%d rows), old %s (%d rows)", g.Gen, g.Rows, old.Gen, old.Rows)
	}
	for _, tb := range database.ImportedMirrorTables {
		if n := len(f.chRows(t, tb.Name, "1", old.Gen)); n != 0 {
			t.Errorf("%s still holds %d rows of the generation whose marker was dropped", tb.Name, n)
		}
	}
}

// TestMirrorCopiesAnImportThatBecomesVisibleAfterAnIdlePass: the reconciler is level-triggered —
// every pass compares the visible imports with the generations and copies whatever has no ready
// one, however it got there. An import that becomes visible after an idle pass (its first pass
// found nothing to do and spent the orphan sweep) is copied by the very next pass, not by the next
// sweep or a nudge.
//
// Mutation check: drop the desired-set loop from workDue (a pass works only when a generation needs
// retiring, collecting or checking) → the second pass copies nothing.
func TestMirrorCopiesAnImportThatBecomesVisibleAfterAnIdlePass(t *testing.T) {
	f := newFixture(t)
	through := f.key(t).Through
	if _, err := f.db.DB().Exec(`UPDATE sites SET import_through = NULL WHERE id = $1`, f.siteID); err != nil {
		t.Fatal(err)
	}
	r := f.reconciler(t, chimport.Config{})
	f.tick(t, r)
	if gens := f.gens(t); len(gens) != 0 {
		t.Fatalf("an import that is not visible was copied: %v", chimport.SortedStates(gens))
	}
	if _, err := f.db.DB().Exec(`UPDATE sites SET import_through = $2::date WHERE id = $1`, f.siteID, through); err != nil {
		t.Fatal(err)
	}
	f.tick(t, r)
	if g := f.readyGen(t); g.Through != through {
		t.Fatalf("the generation copied %s, want the visible bound %s", g.Through, through)
	}
}
