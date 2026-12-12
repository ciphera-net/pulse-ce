package api

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ═══════════════════════════════════════════════════════════════════════════════════════════════
// PUL-15 — the live view's full-list cards (pages/referrers/countries/browsers) must join the
// SAME ClickHouse build the dashboard route's own ?minutes= request already ran for the IDENTICAL
// [start, end) window, instead of forcing a second, redundant one.
//
// Root cause (measured in production, system.query_log, user pulse_dashboard, 08-10-2026): the
// dashboard route passes the request's real `isLive` into sharedBuildOrDirect
// (buildDashboardViaClickHouse, stats.go's `in.live`), so its chdash.SharedBuildKey carries
// Live=true for a ?minutes= request. chListArm (every A6 full-list route: pages, referrers,
// countries, browsers, cities, regions, os, devices, screen-resolutions, entry/exit pages,
// languages, timezones, channels, campaigns) used to pass a hardcoded `false` regardless of the
// request, so its key carried Live=false for the SAME window. PULSE-341's own 5-second floor on
// `end` (liveWindowBounds) already makes every card's start/end AGREE for requests arriving in the
// same poll — but the Live mismatch still forked them into two cache buckets, so the full
// 4-temp-table-plus-final-SELECT build ran TWICE per poll (once per bucket) instead of once.
// ═══════════════════════════════════════════════════════════════════════════════════════════════

// liveSharedBuildEnv mirrors e2eCHEnv's own convention (dashboard_engine_e2e_test.go): every
// unset variable skips the test, never fails it, the same contract every other DB-backed suite
// in this repo uses.
func liveSharedBuildEnv(t *testing.T) (chAddr, writerUser, writerPass, dashUser, dashPass string) {
	t.Helper()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	chAddr = os.Getenv("TEST_CLICKHOUSE_ADDR")
	if chAddr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping integration test")
	}
	writerUser = os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME")
	writerPass = os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")
	dashUser = os.Getenv("CLICKHOUSE_USERNAME")
	dashPass = os.Getenv("CLICKHOUSE_PASSWORD")
	return
}

// liveSharedBuildChMarksCount counts "CREATE TEMPORARY TABLE ch_marks" statements that reached
// ClickHouse at or after `since`, read from system.query_log on the ADMIN connection — the
// restricted pulse_dashboard engine user holds no grant on system.* (chdash_row_guard_test.go's
// chMarksReachedSince, internal/database, is the same measurement; duplicated here because that
// helper is unexported in a different package's _test.go file). SYSTEM FLUSH LOGS first:
// query_log is buffered and a read immediately after a query can otherwise see nothing even
// though the query really ran.
func liveSharedBuildChMarksCount(t *testing.T, admin *sql.DB, since time.Time, engineUser string) int {
	t.Helper()
	if _, err := admin.ExecContext(context.Background(), "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("liveSharedBuildChMarksCount: SYSTEM FLUSH LOGS: %v", err)
	}
	row := admin.QueryRowContext(context.Background(), `
		SELECT count() FROM system.query_log
		 WHERE event_time_microseconds >= {since:DateTime64(6)} AND user = {user:String}
		   AND type = 'QueryFinish'
		   AND query LIKE 'CREATE TEMPORARY TABLE ch_marks AS%'`,
		chdriver.Named("since", since.UTC()), chdriver.Named("user", engineUser))
	var n int
	if err := row.Scan(&n); err != nil {
		t.Fatalf("liveSharedBuildChMarksCount: query system.query_log: %v", err)
	}
	return n
}

// TestLiveWindowListCardJoinsDashboardsOwnSharedBuild is PUL-15's own regression pin: a full-list
// card (chListArm — stands in for GetTopPagesHandler/GetTopReferrersHandler/GetCountriesHandler/
// GetBrowsersHandler, which all call it identically) reading the EXACT [start, end) the dashboard
// route's own ?minutes= build already ran for must join that build — ZERO additional ClickHouse
// work — not run the whole 4-temp-table-plus-final-SELECT statement chain a second time.
//
// start/end are chosen explicitly (never derived from two independent time.Now() calls, which the
// real HTTP path's 5-second liveWindowBounds floor would otherwise make this test race against)
// so the only variable under test is chListArm's own isLive plumbing, not wall-clock timing.
func TestLiveWindowListCardJoinsDashboardsOwnSharedBuild(t *testing.T) {
	chAddr, writerUser, writerPass, dashUser, dashPass := liveSharedBuildEnv(t)

	ctx := context.Background()
	db := dbtesting.OpenDB(t)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	siteID := site.ID

	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)

	// A closed, explicit 5-minute window — NOT derived from liveWindowBounds/time.Now() (see the
	// doc comment above). isOpenRange (sharedBuildOrDirect's own TTL classification) must come
	// out FALSE and IDENTICAL for both calls below, which end 2s in the past guarantees
	// regardless of the few microseconds each call's own database.ReadSnapshotAt(ctx) costs.
	end := time.Now().UTC().Add(-2 * time.Second)
	start := end.Add(-5 * time.Minute)

	// Fixture: 8 pageviews across 3 distinct paths, inside the window, directly in ClickHouse
	// (this test proves cache-sharing, not CDC — no Postgres-side event is needed at all).
	sessionID := "pul15-live-shared-" + siteID
	paths := []string{"/a", "/a", "/a", "/b", "/b", "/c", "/a", "/b"}
	insertSQL := `INSERT INTO pulse.events (` + e2eChEventCols + `, _version, _deleted) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	for i, p := range paths {
		ts := start.Add(time.Duration(i+1) * 30 * time.Second)
		if _, err := ch.ExecContext(ctx, insertSQL,
			uuid.New().String(), siteID, sessionID, sessionID, "pageview",
			p, nil,
			nil, nil, nil, "desktop", nil,
			nil, nil, nil, nil,
			nil, nil, nil, nil, nil,
			ts, nil, nil, nil, nil,
			false, nil, uint64(1), uint8(0),
		); err != nil {
			t.Fatalf("seed clickhouse event %d: %v", i, err)
		}
	}

	// Watermark well ahead of `end` so WaitForWatermark never blocks this test on CDC lag it has
	// no CDC stream to produce (e2eCHEnv's own sibling test does the identical seed).
	if err := precut.StampAhead(ctx, ch, 0); err != nil {
		t.Fatalf("seed watermark: %v", err)
	}

	cc, err := chdash.NewClient(ctx, chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{chAddr}, Database: "pulse", Username: dashUser, Password: dashPass,
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	deadline := time.Now().Add(5 * time.Second)
	for !cc.Available() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}

	store := chdash.NewSharedBuildStore()
	cfg := DashboardEngineConfig{
		Mode: "clickhouse", Client: cc, CHTimeout: 20 * time.Second, WatermarkBudget: 2 * time.Second,
		SharedBuilds: store,
	}
	// chListArm (unlike buildDashboardViaClickHouse, which takes cfg as a plain parameter) reads
	// the PACKAGE-LEVEL singleton via dashboardEngineConfig() — the exact thing cmd/server/main.go
	// installs once at boot via SetDashboardEngineConfig. A test that only builds its own local
	// cfg and never installs it would see chListArm fall through cfg.SharedBuilds == nil's
	// UNCACHED branch regardless of this fix, which would make this test pass OR fail for the
	// wrong reason — so the global must carry the SAME cfg the direct buildDashboardViaClickHouse
	// call below is given explicitly.
	prevCfg := dashboardEngineConfig()
	SetDashboardEngineConfig(cfg)
	t.Cleanup(func() { SetDashboardEngineConfig(prevCfg) })

	testStart := time.Now().UTC()

	// ── Call 1: the DASHBOARD route's own build — isLive=true, source=sharedBuildRawOnly, exactly
	// buildDashboardOnce's real call (stats.go:1683-1684) for a ?minutes= request. ──────────────
	dashIn := buildTodaySinglePassInputForCH(site, siteID, start, end, "minute", 10, false)
	globalSem := make(chan struct{}, 10)
	dashboardCache, _, _ := newWarmerDeps(t)
	dashResp, _, _, err := buildDashboardViaClickHouse(ctx, cfg, db, dashboardCache, siteID, dashIn,
		time.Now(), cfg.CHTimeout, cfg.WatermarkBudget, nil, globalSem, nil, database.PageFilters{}, true, &DashboardResponse{}, sharedBuildRawOnly)
	if err != nil {
		t.Fatalf("buildDashboardViaClickHouse: %v", err)
	}
	if len(dashResp.TopPages) == 0 {
		t.Fatal("dashboard build returned zero TopPages — fixture did not reach ClickHouse")
	}

	afterDashboard := liveSharedBuildChMarksCount(t, ch, testStart, dashUser)
	if afterDashboard != 1 {
		t.Fatalf("after the dashboard's own build: %d ch_marks CREATE statements, want exactly 1", afterDashboard)
	}

	// ── Call 2: a full-list card for the IDENTICAL [start, end) — chListArm itself, isLive=true
	// (what GetTopPagesHandler now passes via requestIsLiveWindow(c) for a real ?minutes=
	// request). Must be a CACHE HIT: zero additional ch_marks CREATE statements. ────────────────
	router := chread.NewClient(chread.Config{Client: cc})
	arm := chListArm(router, site, siteID, start, end, database.PageFilters{}, 100, true,
		func(d *database.TodayDashboard) []*database.TopPage { return d.TopPages })
	listPages, err := arm(ctx)
	if err != nil {
		t.Fatalf("chListArm: %v", err)
	}
	if len(listPages) == 0 {
		t.Fatal("chListArm returned zero TopPages")
	}

	afterList := liveSharedBuildChMarksCount(t, ch, testStart, dashUser)
	if afterList != afterDashboard {
		t.Fatalf("after the list card's build: %d ch_marks CREATE statements total, want still %d (unchanged) — "+
			"the live list card ran its own, REDUNDANT full build instead of joining the dashboard's", afterList, afterDashboard)
	}

	// Data fidelity: the list card's own (larger-limit) TopPages must agree with the dashboard's
	// on every row the dashboard itself carries — same shared build, same underlying rows.
	if len(listPages) < len(dashResp.TopPages) {
		t.Fatalf("list card returned %d pages, fewer than the dashboard's %d — a shared build must never serve FEWER rows to the bigger-limit reader", len(listPages), len(dashResp.TopPages))
	}
	for i, dp := range dashResp.TopPages {
		lp := listPages[i]
		if lp.Path != dp.Path || lp.Pageviews != dp.Pageviews || lp.Visitors != dp.Visitors {
			t.Fatalf("TopPages[%d]: dashboard={%s %d %d}, list card={%s %d %d} — want byte-identical rows from the shared build",
				i, dp.Path, dp.Pageviews, dp.Visitors, lp.Path, lp.Pageviews, lp.Visitors)
		}
	}
}
