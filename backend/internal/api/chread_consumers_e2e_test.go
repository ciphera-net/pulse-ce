package api

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-298 Track G — end to end: the public API, MCP and export helpers reach ClickHouse through
// the router under their OWN consumer surface, and only when the consumer marked the context.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// Reuses chread_stats_e2e_test.go's fixture: one pageview copied into both engines plus a
// ClickHouse-ONLY marker event on its own path, so a ClickHouse-served answer is distinguishable
// from a Postgres one on the numbers themselves (a silent fallback would look identical on every
// other field). The leaves and arms are Track A's, already proven exact by the equivalence suites;
// what this file proves is the WIRING: which surface flag governs which consumer, and that an
// unmarked caller is never routed.

func trackGSetup(t *testing.T, surfaces map[string]config.CHReadMode) (*database.Client, *database.Site, int) {
	t.Helper()
	statsE2EResetRouter(t)
	db, _, siteID, cc, pgPageviews := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	e2eInsertCHOnlyEvent(t, context.Background(), ch, siteID, "pulse298-trackg-chonly-"+siteID, "/pulse298-trackg-chonly")

	site, err := db.GetSiteByID(context.Background(), siteID)
	if err != nil {
		t.Fatalf("GetSiteByID: %v", err)
	}
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	router := chread.NewClient(chread.Config{Client: cc, Surfaces: surfaces})
	database.SetCHReadModeResolver(router)
	SetCHReadRouterClient(router)
	return db, site, pgPageviews
}

func trackGToday(t *testing.T, site *database.Site) (time.Time, time.Time) {
	t.Helper()
	loc, err := time.LoadLocation(EffectiveSiteTimezone(site))
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	day := time.Now().In(loc).Format("2006-01-02")
	start, end, _, perr := ResolvePublicRangeValues("", day, day, EffectiveSiteTimezone(site))
	if perr != nil {
		t.Fatalf("ResolvePublicRangeValues: %+v", perr)
	}
	return start, end
}

// The public API's /stats (and MCP get_stats) helper: ClickHouse under CH_READ_PUBLIC_API when the
// caller marked public_api, Postgres when it did not. Mutation check: dropping the routedStats
// call in PublicImportedStats (calling the leaf directly) fails the marked case.
func TestTrackGPublicStatsRoutesOnlyAMarkedConsumer(t *testing.T) {
	db, site, pgPageviews := trackGSetup(t, map[string]config.CHReadMode{CHPublicAPISurface: config.CHReadOn})
	start, end := trackGToday(t, site)

	unmarked, _, err := PublicImportedStats(context.Background(), db, site, start, end, nil)
	if err != nil {
		t.Fatalf("unmarked PublicImportedStats: %v", err)
	}
	if unmarked.Pageviews != pgPageviews {
		t.Fatalf("unmarked caller pageviews = %d, want %d (Postgres; an unmarked context is never routed)", unmarked.Pageviews, pgPageviews)
	}

	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHPublicAPISurface, "clickhouse", "ok"))
	marked, _, err := PublicImportedStats(WithCHConsumer(context.Background(), CHPublicAPISurface), db, site, start, end, nil)
	if err != nil {
		t.Fatalf("marked PublicImportedStats: %v", err)
	}
	if marked.Pageviews != pgPageviews+1 {
		t.Fatalf("public_api pageviews = %d, want %d (the ClickHouse-only marker counted)", marked.Pageviews, pgPageviews+1)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHPublicAPISurface, "clickhouse", "ok")); after <= before {
		t.Fatal("pulse_analytics_read_total{surface=public_api,engine=clickhouse,result=ok} did not rise")
	}

	// The MCP consumer is governed by its OWN flag, off here: the same helper stays on Postgres.
	mcp, _, err := PublicImportedStats(WithCHConsumer(context.Background(), CHMCPSurface), db, site, start, end, nil)
	if err != nil {
		t.Fatalf("mcp PublicImportedStats: %v", err)
	}
	if mcp.Pageviews != pgPageviews {
		t.Fatalf("mcp pageviews with CH_READ_MCP off = %d, want %d (Postgres)", mcp.Pageviews, pgPageviews)
	}
}

// MCP get_breakdown (and the public /breakdown): the page ranking comes from the shared build's
// pages card under CH_READ_MCP. Mutation check: routing RunBreakdown's page case to the leaf
// directly drops the marker path.
func TestTrackGBreakdownPagesFromClickHouseUnderMCP(t *testing.T) {
	db, site, _ := trackGSetup(t, map[string]config.CHReadMode{CHMCPSurface: config.CHReadOn})
	start, end := trackGToday(t, site)

	has := func(rows []publicv1.BreakdownRow) bool {
		for _, r := range rows {
			if r.Value == "/pulse298-trackg-chonly" {
				return true
			}
		}
		return false
	}
	q := BreakdownQuery{Dimension: publicv1.DimensionPage, Start: start, End: end, Limit: 10}
	pgRows, _, err := RunImportedBreakdown(context.Background(), db, site, q)
	if err != nil {
		t.Fatalf("unmarked RunImportedBreakdown: %v", err)
	}
	if has(pgRows) {
		t.Fatal("unmarked breakdown contains the ClickHouse-only path — it was routed")
	}
	chRows, _, err := RunImportedBreakdown(WithCHConsumer(context.Background(), CHMCPSurface), db, site, q)
	if err != nil {
		t.Fatalf("mcp RunImportedBreakdown: %v", err)
	}
	if !has(chRows) {
		t.Fatalf("mcp breakdown rows %+v lack the ClickHouse-only path — not served by ClickHouse", chRows)
	}
}

// The daily export (member and key) and MCP get_daily_series helper: the day series from the
// shared build under CH_READ_EXPORT.
func TestTrackGDailySeriesFromClickHouseUnderExport(t *testing.T) {
	db, site, pgPageviews := trackGSetup(t, map[string]config.CHReadMode{CHExportSurface: config.CHReadOn})
	start, end := trackGToday(t, site)

	sum := func(rows []*database.DailyStat) int {
		n := 0
		for _, r := range rows {
			n += r.Pageviews
		}
		return n
	}
	pgRows, _, _, err := PublicDailySeries(context.Background(), db, site, start, end)
	if err != nil {
		t.Fatalf("unmarked PublicDailySeries: %v", err)
	}
	if got := sum(pgRows); got != pgPageviews {
		t.Fatalf("unmarked series pageviews = %d, want %d", got, pgPageviews)
	}
	chRows, _, _, err := PublicDailySeries(WithCHConsumer(context.Background(), CHExportSurface), db, site, start, end)
	if err != nil {
		t.Fatalf("export PublicDailySeries: %v", err)
	}
	if got := sum(chRows); got != pgPageviews+1 {
		t.Fatalf("export series pageviews = %d, want %d (the ClickHouse-only marker counted)", got, pgPageviews+1)
	}
}

// The member export's named_events and events tables: the dashboard's goals card under CH_READ_EXPORT. A
// custom event only ClickHouse holds is ranked in both tables, its goal named from Postgres. Until
// 16-11-2026 both tables read GetGoalCounts' Postgres statement directly, outside the router, and
// Postgres `events` was dropped at the ingest cut, so any export with either table failed.
// Mutation check: calling db.GetGoalCounts directly in customEventCounts again leaves both tables
// without the event.
func TestTrackGExportCustomEventTablesFromClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'UTC' WHERE id = $1`, siteID); err != nil {
		t.Fatal(err)
	}
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	now := time.Now().UTC()
	session := "export-goals-chonly-" + siteID
	if _, err := ch.ExecContext(context.Background(), `INSERT INTO pulse.events
		(id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp, created_at, excluded, properties, _version, _deleted)
		VALUES (?, ?, ?, ?, 'signup', '/pricing', 'desktop', ?, ?, false, ?, 1, 0)`,
		uuid.New().String(), siteID, session, session, now, now, `{"plan":"pro"}`); err != nil {
		t.Fatalf("insert the ClickHouse-only signup: %v", err)
	}
	if _, err := db.CreateGoal(dbtesting.FixtureCtx(context.Background()), siteID, "Sign-ups", "signup"); err != nil {
		t.Fatalf("create goal: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM goals WHERE site_id = $1`, siteID) })
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	router := chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{CHExportSurface: config.CHReadOn}})
	database.SetCHReadModeResolver(router)
	SetCHReadRouterClient(router)

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/export", ExportSiteHandler(db))
	day := now.Format("2006-01-02")
	w := exportGet(t, r, siteID, url.Values{"tables": {"named_events,events"}, "from": {day}, "to": {day}, "format": {"json"}})
	if w.Code != http.StatusOK {
		t.Fatalf("export of the named_events and events tables: %d %s", w.Code, w.Body.String())
	}
	doc := decodeExportJSON(t, w)
	if got := rowStrings(doc.Tables["named_events"].Rows); len(got) != 1 || got[0] != "signup|Sign-ups|1|1" {
		t.Errorf("named_events rows = %q, want the ClickHouse-only signup under the name the team gave it", got)
	}
	if got := rowStrings(doc.Tables["events"].Rows); len(got) != 1 || got[0] != "signup|1|1" {
		t.Errorf("events rows = %q, want the ClickHouse-only signup", got)
	}
}
