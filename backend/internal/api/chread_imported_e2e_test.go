package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chimport"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PUL-17 — imported history on ClickHouse, end to end through GET /sites/:id/dashboard.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// internal/database's TestCHImported* prove the merge exact card by card; this proves the WIRING:
// the dashboard route's one import decision (decideImportedRead), the merge riding the build's
// input, the generation lookup as the restricted engine user, and the counted outcomes. The import
// is written through the real pull writer and copied by the real reconciler (as the writer identity
// CLICKHOUSE_TEST_IMPORT_MIRROR_WRITER_USERNAME when set). With CH_READ_IMPORTED on and the copy
// ready, the ClickHouse-served response must equal the Postgres per-card build card for card, and
// be counted merged_clickhouse with no per-card fallback; a pageview filter is served by ClickHouse
// with no copy at all (filtered_no_merge, the design's Phase 0); with CH_READ_IMPORTED off the same
// request is the counted per-card path (reads_off); after an exposed-row write moves the import's
// version, a `copying` marker of the new triple is never read (mirror_not_ready, equal to the
// post-remap oracle), and the re-copy is read alone while the retired generation still holds its
// rows; a failed generation lookup is a 503 (mirror_error), never the per-card Postgres path.
//
// Mutation checks (the design doc's as-built table): the lookup without `state = 'ready'` or without
// `version`, a read without `gen = {imp_gen}`, CH_READ_IMPORTED ignored, a not-ready copy served
// without the merge, a pageview filter kept on Postgres, a merged decision whose merge never reaches
// the build, a failed lookup served by Postgres — each fails a named phase below.
//
// The day series is not compared here: the Postgres per-card build reads closed days from per-day
// rollups this fixture never writes (internal/database's equivalence suite compares the series
// against a per-day oracle instead).

func importedE2EWriterConn(t *testing.T, addr string) chdriver.Conn {
	t.Helper()
	user, pass := os.Getenv("CLICKHOUSE_TEST_IMPORT_MIRROR_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_IMPORT_MIRROR_WRITER_PASSWORD")
	if user == "" {
		user, pass = os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")
	}
	conn, err := chdriver.Open(&chdriver.Options{Addr: []string{addr}, Auth: chdriver.Auth{Database: "pulse", Username: user, Password: pass}})
	if err != nil {
		t.Fatalf("writer conn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func importedE2EDay(n int) string { return time.Now().UTC().AddDate(0, 0, -n).Format("2006-01-02") }

func TestImportedDashboardIsServedByClickHouseFromTheCopy(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	chAddr, writerUser, writerPass, dashUser, dashPass := e2eCHEnv(t)
	ctx := context.Background()
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	for m := -1; m <= 0; m++ {
		if _, err := db.DB().ExecContext(ctx, `SELECT create_monthly_partition($1)`, m); err != nil {
			t.Fatalf("create events partition: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = db.DB().ExecContext(context.Background(), `DELETE FROM events WHERE site_id = $1`, site.ID)
	})
	// * Native: three single-pageview sessions on the last three closed days, one sharing a path
	// * and a country with the import, and a goal event.
	for i, p := range []string{"/shared", "/native", "/shared"} {
		at := time.Now().UTC().AddDate(0, 0, -(i + 1)).Truncate(24 * time.Hour).Add(12 * time.Hour)
		if _, err := db.DB().ExecContext(ctx, `
			INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, country, browser, device_type, timestamp)
			VALUES (gen_random_uuid(), $1, $2, $2, 'pageview', $3, 'BE', 'Firefox', 'desktop', $4)`,
			site.ID, fmt.Sprintf("imp-e2e-%d-%s", i, site.ID), p, at); err != nil {
			t.Fatalf("seed pageview: %v", err)
		}
	}
	// * The import: days 30 and 20 before today, every family the dashboard merges.
	imp, err := db.CreateDataImport(ctx, database.NewDataImport{SiteID: site.ID, Source: sourceid.GA4})
	if err != nil {
		t.Fatalf("create import: %v", err)
	}
	if err := db.StoreDataImportPlan(ctx, imp.ID, database.DataImportPlan{
		PropertyID: "properties/1", PropertyName: "Example", SourceTimezone: "UTC",
		RangeStart: importedE2EDay(40), RangeEnd: importedE2EDay(10),
		Steps: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"report":"all","start":%q,"end":%q}`, importedE2EDay(40), importedE2EDay(10)))},
	}); err != nil {
		t.Fatalf("store plan: %v", err)
	}
	n := func(v int) *int { return &v }
	var rows database.ImportedRows
	for _, d := range []string{importedE2EDay(30), importedE2EDay(20)} {
		rows.Daily = append(rows.Daily, database.ImportedDaily{Date: d, Visitors: 20, Visits: 25, Pageviews: 60})
		rows.Dimensions = append(rows.Dimensions,
			database.ImportedDimension{Date: d, Dimension: "page", Value: "/imported", Visitors: 15, Visits: n(18), Pageviews: n(50)},
			database.ImportedDimension{Date: d, Dimension: "page", Value: "/shared", Visitors: 2, Visits: n(2), Pageviews: n(3)},
			database.ImportedDimension{Date: d, Dimension: "entry_page", Value: "/imported", Visitors: 12, Visits: n(14)},
			database.ImportedDimension{Date: d, Dimension: "country", Value: "BE", Visitors: 9, Visits: n(10), Pageviews: n(30)},
			database.ImportedDimension{Date: d, Dimension: "browser", Value: "Edge", Visitors: 7, Visits: n(7), Pageviews: n(20)},
			database.ImportedDimension{Date: d, Dimension: "language", Value: "nl", Visitors: 4, Visits: n(4), Pageviews: n(9)})
		rows.Acquisition = append(rows.Acquisition, database.ImportedAcquisition{Date: d, Referrer: "Direct",
			SrcSource: "(direct)", SrcMedium: "(none)", SrcCampaign: "(not set)", SrcChannelGroup: "Direct", Visitors: 20, Visits: 25, Pageviews: 60})
		rows.Events = append(rows.Events, database.ImportedEvent{Date: d, Name: "signup", SourceName: "sign_up", Visitors: n(3), Count: 5})
	}
	if _, err := db.ApplyDataImportStep(ctx, database.DataImportStepResult{
		ImportID: imp.ID, Step: 0, Offset: 0, Returned: 1, Exhausted: true, Report: "all", Rows: rows,
	}); err != nil {
		t.Fatalf("apply rows: %v", err)
	}
	if err := db.CompleteDataImport(ctx, imp.ID); err != nil {
		t.Fatalf("complete: %v", err)
	}

	// * ClickHouse: the events mirror and its watermark, then the real copy of the import.
	schemaConn, err := cdc.ConnectClickHouse(ctx, &cdc.Config{ClickHouseAddr: chAddr, ClickHouseUser: writerUser, ClickHousePassword: writerPass, ClickHouseDatabase: "pulse"})
	if err != nil {
		t.Fatalf("connect clickhouse: %v", err)
	}
	if err := schemaConn.ApplySchema(ctx); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	_ = schemaConn.Close()
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	if n := e2eCopyEventsIntoClickHouse(t, ctx, db, ch, site.ID); n == 0 {
		t.Fatal("no events copied")
	}
	if err := precut.StampAhead(ctx, ch, 0); err != nil {
		t.Fatalf("seed watermark: %v", err)
	}
	store := chimport.NewStore(importedE2EWriterConn(t, chAddr))
	if err := store.ApplySchema(ctx); err != nil {
		t.Fatalf("mirror schema: %v", err)
	}
	mirror := chimport.NewReconciler(db, store, nil, chimport.Config{OnlyImports: []string{imp.ID}})
	if err := mirror.Tick(ctx); err != nil {
		t.Fatalf("mirror pass: %v", err)
	}

	cc, err := chdash.NewClient(ctx, chdash.Config{PreCutWatermark: precut.Watermark, Addr: []string{chAddr}, Database: "pulse", Username: dashUser, Password: dashPass,
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}

	setImportedReads := func(mode config.CHReadMode) {
		router := chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{CHImportedSurface: mode}})
		database.SetCHReadModeResolver(router)
		SetCHReadRouterClient(router)
	}
	t.Cleanup(func() {
		database.SetCHReadModeResolver(nil)
		SetCHReadRouterClient(nil)
		SetDashboardEngineConfig(DashboardEngineConfig{})
		SetDashboardCHGateConfig(0, 0, 0)
	})
	// * No range cap: the raw build answers this 38-day range, as a
	// * DASHBOARD_CH_MAX_RANGE wide enough would in production.
	SetDashboardCHGateConfig(0, 0, 0)

	query := fmt.Sprintf("/sites/%s/dashboard?start_date=%s&end_date=%s&interval=day&limit=10", site.ID, importedE2EDay(38), importedE2EDay(1))
	doRequestQ := func(q string) DashboardResponse {
		t.Helper()
		cache, _, _ := newWarmerDeps(t)
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/dashboard", GetDashboardHandler(db, cache))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, q, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("dashboard %d: %s", w.Code, w.Body.String())
		}
		var resp DashboardResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp
	}
	doRequest := func() DashboardResponse { t.Helper(); return doRequestQ(query) }
	outcome := func(o string) float64 {
		return testutil.ToFloat64(metrics.ImportedReadTotal.WithLabelValues("dashboard", o))
	}
	perCard := func() float64 {
		return testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("ineligible_shape"))
	}
	postgresEngine := func() { SetDashboardEngineConfig(DashboardEngineConfig{}) }
	clickhouseEngine := func() {
		SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 10 * time.Second, WatermarkBudget: time.Second})
	}
	cards := func(r DashboardResponse) map[string]string {
		out := map[string]string{}
		for name, v := range map[string]any{
			"stats": r.Stats, "top_pages": r.TopPages, "entry_pages": r.EntryPages, "exit_pages": r.ExitPages,
			"top_referrers": r.TopReferrers, "channels": r.Channels, "countries": r.Countries, "cities": r.Cities,
			"regions": r.Regions, "languages": r.Languages, "language_groups": r.LanguageGroups, "browsers": r.Browsers,
			"os": r.OS, "devices": r.Devices, "screen_resolutions": r.ScreenResolutions, "campaigns": r.Campaigns,
			"goal_counts": r.GoalCounts, "imported": r.Imported, "imported_cards": r.ImportedCards, "imported_goals": r.ImportedGoals,
		} {
			b, _ := json.Marshal(v)
			out[name] = string(b)
		}
		return out
	}
	// sameCards fails unless got equals want card for card (what tells the two engines apart is the
	// counters, never the body).
	sameCards := func(what string, got, want DashboardResponse) {
		t.Helper()
		g, w := cards(got), cards(want)
		for name := range w {
			if g[name] != w[name] {
				t.Errorf("%s: %s differs:\n clickhouse %s\n postgres   %s", what, name, g[name], w[name])
			}
		}
	}

	// ─── Baseline: the Postgres per-card build ───
	postgresEngine()
	setImportedReads(config.CHReadOn)
	pg := doRequest()
	if !pg.Imported.Included {
		t.Fatalf("control: the baseline does not include imported history: %+v", pg.Imported)
	}

	// ─── ClickHouse, the copy ready, reads on ───
	clickhouseEngine()
	merged0, perCard0 := outcome("merged_clickhouse"), perCard()
	chResp := doRequest()
	if d := outcome("merged_clickhouse") - merged0; d != 1 {
		t.Fatalf("merged_clickhouse rose by %v, want 1", d)
	}
	if d := perCard() - perCard0; d != 0 {
		t.Fatalf("the request took the per-card Postgres path (ineligible_shape +%v)", d)
	}
	sameCards("merged", chResp, pg)
	if len(chResp.TopPages) == 0 || chResp.TopPages[0].Path != "/imported" {
		t.Fatalf("control: the imported-only page does not lead the ClickHouse-served pages card: %s", cards(chResp)["top_pages"])
	}

	// ─── A pageview filter: nothing merges (rule 1), so ClickHouse serves it with no copy at all
	// (the design's Phase 0) — counted filtered_no_merge, equal to the filtered per-card build ───
	filtered := query + "&filters=v2:country%7Cis%7CBE"
	postgresEngine()
	pgFiltered := doRequestQ(filtered)
	if pgFiltered.Imported.Included || pgFiltered.Imported.Reason == nil || *pgFiltered.Imported.Reason != database.ImportedReasonFiltered {
		t.Fatalf("control: the filtered baseline does not leave the imported days out: %+v", pgFiltered.Imported)
	}
	clickhouseEngine()
	fnm0, perCardF := outcome("filtered_no_merge"), perCard()
	chFiltered := doRequestQ(filtered)
	if d := outcome("filtered_no_merge") - fnm0; d != 1 {
		t.Fatalf("filtered_no_merge rose by %v, want 1", d)
	}
	if d := perCard() - perCardF; d != 0 {
		t.Fatalf("a filtered request on an import site took the per-card Postgres path (+%v): rule 1 makes it ClickHouse-eligible", d)
	}
	sameCards("filtered", chFiltered, pgFiltered)

	// ─── Reads off: the counted per-card path ───
	setImportedReads(config.CHReadOff)
	off0, perCard1 := outcome("reads_off"), perCard()
	sameCards("reads off", doRequest(), pg)
	if d := outcome("reads_off") - off0; d != 1 {
		t.Fatalf("reads_off rose by %v, want 1", d)
	}
	if d := perCard() - perCard1; d != 1 {
		t.Fatalf("with CH_READ_IMPORTED off the request did not take the counted per-card path (+%v)", d)
	}

	// ─── An exposed-row write moves the key (design §5.2 case 24) ───
	setImportedReads(config.CHReadOn)
	before, err := db.ImportMirrorKeyOf(ctx, imp.ID)
	if err != nil || before == nil {
		t.Fatalf("mirror key before the remap: %v %v", before, err)
	}
	if _, err := db.DB().ExecContext(ctx, `UPDATE imported_events SET name = 'register' WHERE import_id = $1`, imp.ID); err != nil {
		t.Fatal(err)
	}
	key, err := db.ImportMirrorKeyOf(ctx, imp.ID)
	if err != nil || key == nil || key.Version == before.Version {
		t.Fatalf("control: the remap did not move the mirror version: before %+v, after %+v (%v)", before, key, err)
	}
	postgresEngine()
	pgRemapped := doRequest()
	clickhouseEngine()
	// * A `copying` marker of EXACTLY the new triple (a copy in flight, or one that died before its
	// * check) is not a copy a read may use: only `ready` is.
	if _, err := store.PutGeneration(ctx, chimport.Generation{ImportID: key.ImportID, SiteID: key.SiteID, Through: key.Through,
		Version: key.Version, Gen: uuid.NewString(), State: chimport.StateCopying, CopiedAt: time.Now().UTC()}, false, time.Now()); err != nil {
		t.Fatalf("plant a copying marker: %v", err)
	}
	nr0, perCard2 := outcome("mirror_not_ready"), perCard()
	notReady := doRequest()
	if d := outcome("mirror_not_ready") - nr0; d != 1 {
		t.Fatalf("mirror_not_ready rose by %v, want 1", d)
	}
	if d := perCard() - perCard2; d != 1 {
		t.Fatalf("a request whose copy is not ready did not take the counted per-card path (+%v)", d)
	}
	// * ...and equals the post-remap oracle at once: no request ever reads the pre-remap copy.
	sameCards("not ready", notReady, pgRemapped)

	// ─── The next pass re-copies at the new key; the old generation is retired, and its rows stay
	// readable for the grace period — a read binds only its own generation's ───
	if err := mirror.Tick(ctx); err != nil {
		t.Fatalf("re-copy: %v", err)
	}
	gens, err := store.Generations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var retiredOld bool
	for _, g := range gens {
		retiredOld = retiredOld || (g.ImportID == imp.ID && g.Version == before.Version && g.State == chimport.StateRetired)
	}
	if !retiredOld {
		t.Fatalf("control: the pre-remap generation is not retired (and still holding its rows): %v", chimport.SortedStates(gens))
	}
	merged1 := outcome("merged_clickhouse")
	after := doRequest()
	if d := outcome("merged_clickhouse") - merged1; d != 1 {
		t.Fatalf("after the re-copy merged_clickhouse rose by %v, want 1", d)
	}
	sameCards("re-copied", after, pgRemapped)
	found := false
	for _, g := range after.GoalCounts {
		found = found || (g.EventName == "register" && g.Instrument == database.InstrumentImported)
	}
	if !found {
		t.Fatalf("the re-copied generation does not carry the remapped event: %+v", after.GoalCounts)
	}

	// ─── The generation lookup fails (a ClickHouse error): the request fails with a classified
	// error — never the Postgres per-card path, never a build without the imported days (PUL-16) ───
	realLookup := importedGenerationLookup
	importedGenerationLookup = func(context.Context, database.ImportMirrorKey) (string, bool, error) {
		// * What a lookup past its 3 s budget returns (chdash.Client.ImportedGeneration's own wrap):
		// * classified "timeout", a temporary failure — 503 with Retry-After.
		return "", false, fmt.Errorf("chdash: imported generation: %w", context.DeadlineExceeded)
	}
	defer func() { importedGenerationLookup = realLookup }()
	me0, perCard3, merged2 := outcome("mirror_error"), perCard(), outcome("merged_clickhouse")
	{
		cache, _, _ := newWarmerDeps(t)
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/dashboard", GetDashboardHandler(db, cache))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, query, nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("a failed generation lookup answered %d, want 503 (a classified ClickHouse error): %s", w.Code, w.Body.String())
		}
	}
	if d := outcome("mirror_error") - me0; d != 1 {
		t.Fatalf("mirror_error rose by %v, want 1", d)
	}
	if d := perCard() - perCard3; d != 0 {
		t.Fatalf("a failed generation lookup took the per-card Postgres path (+%v)", d)
	}
	if d := outcome("merged_clickhouse") - merged2; d != 0 {
		t.Fatalf("a failed generation lookup was counted merged (+%v)", d)
	}
}
