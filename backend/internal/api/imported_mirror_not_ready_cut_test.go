package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── An import whose ClickHouse copy is not ready, after the ingest cut ─────────────────────────
//
// decideImportedRead answers "mirror_not_ready" for an import that is visible (sites.import_through
// is set) but has no ready generation yet: for one reconcile period plus the copy right after an
// import completes, and again after a version bump or a drift retire. The design said that request
// "keeps the Postgres path" (04-10-2026-imported-history-clickhouse-design.md §9.2), and before the
// cut it does: the per-card leaves read Postgres `events` and merge the imported_* tables, exactly.
//
// After the cut (INGEST_TARGET=clickhouse, production) Postgres `events` receives nothing, so that
// path is refused (cut gate 8): every request whose range holds an imported day answered 422 "choose
// a shorter range or remove a filter", a permanent refusal for what is a copy being made. The request
// is now the one thing it is, a temporary failure: 503 with Retry-After and its own message, never
// numbers without the imported days and never a Postgres read.
//
// Postgres only: the ClickHouse engine is configured and never reached. The generation lookup is
// the package's own test seam (importedGenerationLookup), the data-window arm is stubbed, and the
// read router's availability is answered by the test, because the arms this exercises fail before
// they touch ClickHouse.

// ntrAvailableRouter is a read router that believes ClickHouse is reachable, so routeRead dispatches
// to a surface's arm instead of answering ErrClickHouseUnavailable first. Every arm under test
// returns before its first query.
type ntrAvailableRouter struct{ *chread.Client }

func (ntrAvailableRouter) Available() bool { return true }

type ntrFixture struct {
	t     *testing.T
	db    *database.Client
	orgID string
	site  *database.Site
	// firstNative is what the stubbed data-window arm answers: the site's first native pageview.
	firstNative time.Time
	// lookups counts the generation lookups the requests made.
	lookups atomic.Int64
	// ready is what the stubbed generation lookup answers.
	ready atomic.Bool
}

const ntrNativeMarker = "/ntr-native-only-in-postgres"

// ntrSetup seeds a site with a COMPLETED import (days 30 and 20 before today, so the import runs
// through day 10) and three native pageviews on the last three closed days, then wires the process
// the way production runs after the cut: the ClickHouse engine configured, CH_READ_IMPORTED and the
// read surfaces on, the first-pageview arm answering, and the generation lookup answering "not ready"
// until a test says otherwise. The cut itself is the caller's (setIngestCut).
func ntrSetup(t *testing.T) *ntrFixture {
	t.Helper()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	ctx := dbtesting.FixtureCtx(context.Background())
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
	f := &ntrFixture{t: t, db: db, orgID: orgID, site: site}
	for i, p := range []string{"/shared", ntrNativeMarker, "/shared"} {
		at := time.Now().UTC().AddDate(0, 0, -(i + 1)).Truncate(24 * time.Hour).Add(12 * time.Hour)
		if i == 2 {
			f.firstNative = at
		}
		if _, err := db.DB().ExecContext(ctx, `
			INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, country, browser, device_type, timestamp)
			VALUES (gen_random_uuid(), $1, $2, $2, 'pageview', $3, 'BE', 'Firefox', 'desktop', $4)`,
			site.ID, fmt.Sprintf("ntr-%d-%s", i, site.ID), p, at); err != nil {
			t.Fatalf("seed pageview: %v", err)
		}
	}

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
			database.ImportedDimension{Date: d, Dimension: "country", Value: "BE", Visitors: 9, Visits: n(10), Pageviews: n(30)})
		rows.Acquisition = append(rows.Acquisition, database.ImportedAcquisition{Date: d, Referrer: "Direct",
			SrcSource: "(direct)", SrcMedium: "(none)", SrcCampaign: "(not set)", SrcChannelGroup: "Direct", Visitors: 20, Visits: 25, Pageviews: 60})
	}
	if _, err := db.ApplyDataImportStep(ctx, database.DataImportStepResult{
		ImportID: imp.ID, Step: 0, Offset: 0, Returned: 1, Exhausted: true, Report: "all", Rows: rows,
	}); err != nil {
		t.Fatalf("apply rows: %v", err)
	}
	if err := db.CompleteDataImport(ctx, imp.ID); err != nil {
		t.Fatalf("complete: %v", err)
	}
	// * The row the requests load: import_through is set by the completion.
	if f.site, err = db.GetSiteByID(ctx, site.ID); err != nil || f.site.ImportThrough == nil {
		t.Fatalf("reload the site: %+v %v", f.site, err)
	}

	// * A ClickHouse engine nothing can reach: every assertion below is decided before a query.
	cc := chdash.Open(chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{"127.0.0.1:1"}, Database: "pulse",
		MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: time.Minute, DialTimeout: 200 * time.Millisecond,
	})
	t.Cleanup(func() { _ = cc.Close() })
	prevEngine := dashboardEngineConfig()
	// * Per-day state on and no shared-build store: the dashboard route's direct day-state branch, which
	// * returns the decision's error before it asks whether ClickHouse is reachable (production's shared
	// * build returns it from sharedBuildOrDirect, which the lookup-failure test already covers).
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	SetDaystateEngineConfig(DaystateEngineConfig{Mode: "on", OpenDayMode: "on", Client: cc})
	SetDashboardCHGateConfig(0, 0, 0)
	rc := chread.NewClient(chread.Config{
		Client: cc,
		Surfaces: map[string]config.CHReadMode{
			CHImportedSurface:            config.CHReadOn,
			CHStatsSurface:               config.CHReadOn,
			CHSeriesSurface:              config.CHReadOn,
			CHListsSurface:               config.CHReadOn,
			database.CHDataWindowSurface: config.CHReadOn,
			database.CHRealtimeSurface:   config.CHReadOn,
		},
	})
	database.SetCHReadModeResolver(ntrAvailableRouter{rc})
	SetCHReadRouterClient(rc)
	database.SetFirstPageviewCHArm(func(context.Context, string) (sql.NullTime, error) {
		return sql.NullTime{Time: f.firstNative, Valid: true}, nil
	})
	realLookup := importedGenerationLookup
	importedGenerationLookup = func(context.Context, database.ImportMirrorKey) (string, bool, error) {
		f.lookups.Add(1)
		if f.ready.Load() {
			return uuid.NewString(), true, nil
		}
		return "", false, nil
	}
	t.Cleanup(func() {
		importedGenerationLookup = realLookup
		database.SetFirstPageviewCHArm(nil)
		database.SetCHReadModeResolver(nil)
		SetCHReadRouterClient(nil)
		SetDashboardEngineConfig(prevEngine)
		SetDaystateEngineConfig(DaystateEngineConfig{})
		SetDashboardCHGateConfig(0, 0, 0)
	})
	return f
}

// overImport is a range holding both imported days (30 and 20 days ago); noImport is the last three
// closed days, which hold none.
func ntrOverImport() string {
	return fmt.Sprintf("start_date=%s&end_date=%s&interval=day&limit=10", importedE2EDay(38), importedE2EDay(1))
}

func ntrNoImport() string {
	return fmt.Sprintf("start_date=%s&end_date=%s&interval=day&limit=10", importedE2EDay(3), importedE2EDay(1))
}

type ntrRoute struct {
	name    string
	path    string
	surface string // the imported_read_total surface label the route's gate counts under
	handler func(*ntrFixture) gin.HandlerFunc
}

// ntrRoutes are the member reads the dashboard makes over a range: the combined payload, the
// previous-period headline, the series, and a card's full list.
var ntrRoutes = []ntrRoute{
	{"dashboard", "/dashboard", "dashboard", func(f *ntrFixture) gin.HandlerFunc {
		cache, _, _ := newWarmerDeps(f.t) // a fresh Redis per request: never a cached answer
		return GetDashboardHandler(f.db, cache)
	}},
	{"stats", "/stats", CHStatsSurface, func(f *ntrFixture) gin.HandlerFunc { return GetStatsHandler(f.db) }},
	{"daily", "/daily", CHSeriesSurface, func(f *ntrFixture) gin.HandlerFunc { return GetDailyStatsHandler(f.db) }},
	{"pages", "/pages", CHListsSurface, func(f *ntrFixture) gin.HandlerFunc { return GetTopPagesHandler(f.db) }},
}

func (f *ntrFixture) get(rt ntrRoute, query string) *httptest.ResponseRecorder {
	f.t.Helper()
	r := gin.New()
	r.Use(setOrg(f.orgID))
	r.GET("/sites/:id"+rt.path, ReadReplicaMiddleware(f.db), rt.handler(f))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+f.site.ID+rt.path+"?"+query, nil))
	return w
}

func ntrOutcome(surface, outcome string) float64 {
	return testutil.ToFloat64(metrics.ImportedReadTotal.WithLabelValues(surface, outcome))
}

// ntrBody is a response's error text ("" for anything that is not a JSON error).
func ntrBody(w *httptest.ResponseRecorder) string {
	var body struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return body.Error
}

const ntrPreparing = "Imported history is still being prepared"

// TestImportedHistoryNotReadyAfterTheCutIsATemporaryFailure: with the cut on and CH_READ_IMPORTED on,
// every read whose range holds an imported day, while the import's copy is not ready, is 503 with
// Retry-After and the "being prepared" message (never the 422 refusal, never a Postgres answer),
// counted mirror_not_ready, and costs one generation lookup however many arms ask. The same read of a
// range with no imported day never asks, and once the copy is ready it is merged (counted
// merged_clickhouse; here it then fails on the unreachable engine with the engine's own 503, which
// says nothing of imported history).
//
// MUTATION CHECKS (each run on 29-10-2026, each fails here): decideImportedRead answering
// `importDecision{}` for a not-ready copy after the cut (the pre-fix behaviour) answers 422 on all
// four routes; the dashboard route's day-state branch not returning imp.err answers the engine's
// own 503 ("Analytics are temporarily unavailable") and fails the dashboard message assertion;
// importDecision.attach not putting the error on the context lets the per-card routes go on to a
// build without the merge (here the unreachable engine answers its own 503; with a reachable one it
// would be a build with the imported days silently left out) and fails their message assertions.
func TestImportedHistoryNotReadyAfterTheCutIsATemporaryFailure(t *testing.T) {
	f := ntrSetup(t)
	setIngestCut(t, true)

	for _, rt := range ntrRoutes {
		t.Run(rt.name, func(t *testing.T) {
			f.t = t
			notReady0, lookups0 := ntrOutcome(rt.surface, "mirror_not_ready"), f.lookups.Load()
			refused0 := testutil.ToFloat64(metrics.AnalyticsReadFallbackTotal.WithLabelValues(rt.surface, database.RefusedReason("ineligible")))
			refusedShape0 := fallbackCount(database.RefusedReason("ineligible_shape"))

			// ─── Not ready: a temporary failure that says what it is waiting for ───
			f.ready.Store(false)
			w := f.get(rt, ntrOverImport())
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("not ready: %d %s; want 503 (the copy is being made, a retry will be served)", w.Code, w.Body.String())
			}
			if !strings.Contains(ntrBody(w), ntrPreparing) {
				t.Errorf("not ready: message %q; want it to say imported history is being prepared", ntrBody(w))
			}
			if w.Header().Get("Retry-After") == "" {
				t.Error("not ready: no Retry-After on a temporary failure")
			}
			if strings.Contains(w.Body.String(), ntrNativeMarker) {
				t.Error("not ready: the body carries Postgres' native row")
			}
			if d := ntrOutcome(rt.surface, "mirror_not_ready") - notReady0; d != 1 {
				t.Errorf("not ready: mirror_not_ready +%v, want +1", d)
			}
			if d := f.lookups.Load() - lookups0; d != 1 {
				t.Errorf("not ready: %d generation lookups, want 1 (memoised on the request's scope)", d)
			}
			// * Nothing was refused as a Postgres read: the request was never a Postgres read.
			if d := testutil.ToFloat64(metrics.AnalyticsReadFallbackTotal.WithLabelValues(rt.surface, database.RefusedReason("ineligible"))) - refused0; d != 0 {
				t.Errorf("not ready: refused_ineligible +%v on %s, want 0", d, rt.surface)
			}
			if d := fallbackCount(database.RefusedReason("ineligible_shape")) - refusedShape0; d != 0 {
				t.Errorf("not ready: refused_ineligible_shape +%v, want 0", d)
			}

			// ─── No imported day in range: the lookup is never asked, the copy is irrelevant ───
			lookups1, noImport1 := f.lookups.Load(), ntrOutcome(rt.surface, "no_import")
			w = f.get(rt, ntrNoImport())
			if strings.Contains(ntrBody(w), ntrPreparing) {
				t.Errorf("no imported day in range: %d %s; the copy has nothing to do with it", w.Code, w.Body.String())
			}
			if d := f.lookups.Load() - lookups1; d != 0 {
				t.Errorf("no imported day in range: %d generation lookups, want 0", d)
			}
			if d := ntrOutcome(rt.surface, "no_import") - noImport1; d != 1 {
				t.Errorf("no imported day in range: no_import +%v, want +1", d)
			}

			// ─── Ready: merged, and whatever fails after that is not the copy ───
			f.ready.Store(true)
			merged0 := ntrOutcome(rt.surface, "merged_clickhouse")
			w = f.get(rt, ntrOverImport())
			if strings.Contains(ntrBody(w), ntrPreparing) {
				t.Errorf("ready: %d %s; the copy is ready", w.Code, w.Body.String())
			}
			if d := ntrOutcome(rt.surface, "merged_clickhouse") - merged0; d != 1 {
				t.Errorf("ready: merged_clickhouse +%v, want +1", d)
			}
		})
	}
}

// TestImportedHistoryNotReadyBeforeTheCutKeepsThePostgresPath: before the cut Postgres `events` is
// the system of record, so a copy that is not ready is served by the per-card Postgres path exactly
// as the design says: 200, the imported days included, counted mirror_not_ready and on the per-card
// counter. The after-the-cut change must not touch it.
//
// MUTATION CHECK: answering the not-ready outcome with the temporary failure whatever the cut says
// answers 503 here.
func TestImportedHistoryNotReadyBeforeTheCutKeepsThePostgresPath(t *testing.T) {
	f := ntrSetup(t)
	setIngestCut(t, false)
	// * Before the cut the first-pageview read is Postgres's: the stubbed arm is not asked.
	database.SetFirstPageviewCHArm(nil)
	database.SetCHReadModeResolver(nil)

	notReady0, perCard0 := ntrOutcome("dashboard", "mirror_not_ready"), fallbackCount("ineligible_shape")
	w := f.get(ntrRoutes[0], ntrOverImport())
	if w.Code != http.StatusOK {
		t.Fatalf("before the cut, not ready: %d %s; want 200 from the per-card Postgres path", w.Code, w.Body.String())
	}
	var resp DashboardResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Imported.Included {
		t.Errorf("before the cut, not ready: the Postgres path left the imported days out: %+v", resp.Imported)
	}
	if !strings.Contains(w.Body.String(), ntrNativeMarker) {
		t.Error("before the cut, not ready: the body does not carry the native row: Postgres did not answer")
	}
	if d := ntrOutcome("dashboard", "mirror_not_ready") - notReady0; d != 1 {
		t.Errorf("before the cut: mirror_not_ready +%v, want +1", d)
	}
	if d := fallbackCount("ineligible_shape") - perCard0; d != 1 {
		t.Errorf("before the cut: ineligible_shape +%v, want +1 (the counted per-card path)", d)
	}
}

// TestImportedHistoryNotReadyDoesNotSoftenAnUnanswerableShape: the wait is for a request a retry can
// serve. A range the ClickHouse engine cannot answer at all (over DASHBOARD_CH_MAX_RANGE with
// per-day state off) never reaches a build, whatever its import's copy is doing, so after the cut it
// stays the 422 refusal it is for a site without an import: telling it to try again would promise what
// no retry delivers.
//
// MUTATION CHECK (run on 29-10-2026, fails here): returning the decision's error from the dashboard
// route as soon as it is made, before the shape is judged, answers that request 503 "being prepared".
func TestImportedHistoryNotReadyDoesNotSoftenAnUnanswerableShape(t *testing.T) {
	f := ntrSetup(t)
	setIngestCut(t, true)
	// * A 25 h cap and no per-day state: the 37-day range below has no ClickHouse answer.
	SetDashboardCHGateConfig(25*time.Hour, 0, 0)
	SetDaystateEngineConfig(DaystateEngineConfig{})
	f.ready.Store(false)

	for _, rt := range ntrRoutes[:2] { // the dashboard and the headline
		t.Run(rt.name, func(t *testing.T) {
			f.t = t
			refused0 := fallbackCount(database.RefusedReason("ineligible_shape"))
			w := f.get(rt, ntrOverImport())
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%d %s; want 422: no retry makes this range answerable", w.Code, w.Body.String())
			}
			if strings.Contains(ntrBody(w), ntrPreparing) {
				t.Errorf("message %q: an unanswerable range was told to wait for the copy", ntrBody(w))
			}
			if w.Header().Get("Retry-After") != "" {
				t.Error("Retry-After on a refusal no retry can fix")
			}
			if rt.name == "dashboard" {
				if d := fallbackCount(database.RefusedReason("ineligible_shape")) - refused0; d != 1 {
					t.Errorf("refused_ineligible_shape +%v, want +1 (the per-card refusal answered it)", d)
				}
			}
		})
	}
}

// TestDecideImportedReadNotReady pins the decision itself, per cut state: after the cut a not-ready
// copy is eligible for ClickHouse and carries ErrImportedHistoryNotReady for the build to return
// (the request can neither merge nor read Postgres); before it the request is ineligible with no
// error and keeps the Postgres path. Counted mirror_not_ready either way.
func TestDecideImportedReadNotReady(t *testing.T) {
	f := ntrSetup(t)
	ctx := context.Background()
	start, _ := time.Parse("2006-01-02", importedE2EDay(38))
	end, _ := time.Parse("2006-01-02", importedE2EDay(1))
	end = end.Add(24*time.Hour - time.Microsecond)

	for _, tc := range []struct {
		name    string
		cut     bool
		wantOK  bool
		wantErr bool
	}{
		{"after the cut", true, true, true},
		{"before the cut", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setIngestCut(t, tc.cut)
			scope, err := f.db.LoadImportScope(ctx, f.site)
			if err != nil || scope.Coverage == nil {
				t.Fatalf("load import scope: %+v %v", scope, err)
			}
			f.ready.Store(false)
			notReady0 := ntrOutcome("stats", "mirror_not_ready")
			d := decideImportedRead(ctx, mergingGate("stats"), scope, start, end, database.PageFilters{})
			if d.ok != tc.wantOK {
				t.Errorf("ok = %v, want %v", d.ok, tc.wantOK)
			}
			if got := errors.Is(d.err, database.ErrImportedHistoryNotReady); got != tc.wantErr {
				t.Errorf("err = %v, want ErrImportedHistoryNotReady: %v", d.err, tc.wantErr)
			}
			if d.merge != nil {
				t.Errorf("merge = %+v for a copy that is not ready", d.merge)
			}
			if d := ntrOutcome("stats", "mirror_not_ready") - notReady0; d != 1 {
				t.Errorf("mirror_not_ready +%v, want +1", d)
			}
		})
	}
}

// TestChFallbackReasonImportedNotReady: the dashboard's engine error counter
// (pulse_dashboard_engine_error_total{reason}) keeps a copy being made apart from ClickHouse
// failures, which chdash.ClassifyError would call ch_error, and the request is temporary.
//
// MUTATION CHECK: dropping the ErrImportedHistoryNotReady case from chFallbackReason labels it ch_error.
func TestChFallbackReasonImportedNotReady(t *testing.T) {
	err := fmt.Errorf("imported history: %w", database.ErrImportedHistoryNotReady)
	if got := chFallbackReason(err); got != database.ImportedNotReadyClass {
		t.Errorf("chFallbackReason = %q, want %q", got, database.ImportedNotReadyClass)
	}
	if !analyticsReadErrorIsTemporary(err) {
		t.Error("a copy that is not ready is not temporary: a retry is served")
	}
}
