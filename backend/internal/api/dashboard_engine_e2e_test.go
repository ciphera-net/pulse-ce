package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/cdc"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-236 — end-to-end regression: a ClickHouse-served dashboard carries
// the same top-level (non-card) response fields as the Postgres-served one.
// ══════════════════════════════════════════════════════════════════════════
//
// Fixed by 1b661638: buildDashboardViaClickHouse (dashboard_engine.go) used to build the
// response from an empty &DashboardResponse{} instead of the base response buildDashboardOnce
// (stats.go) already built with Site/Imported/ImportedCards/ImportedGoals, so every
// ClickHouse-served dashboard shipped "site": null on HTTP 200 and the frontend's
// `dashboard?.site` read rendered "Site not found".
//
// internal/database/chdash_equivalence_test.go is NOT this test: it compares only
// database.TodayDashboard (the cards) between the two engines, via chBuild/GetDashboardCH
// directly — never the full HTTP response, which is exactly why the empty-base-response
// regression shipped despite that suite being green. This test drives the real wiring
// (GetDashboardHandler, through httptest) so the base-response plumbing is actually exercised.
//
// Env (any unset skips, same convention as internal/database's chdash suite):
//   TEST_DATABASE_URL                        — Postgres fixture
//   TEST_CLICKHOUSE_ADDR                     — ClickHouse native, host:port
//   CLICKHOUSE_USERNAME / CLICKHOUSE_PASSWORD           — the restricted engine-under-test user
//   CLICKHOUSE_TEST_WRITER_USERNAME / _PASSWORD         — fixture-loading writer (DDL + INSERT)

func e2eCHEnv(t *testing.T) (addr, writerUser, writerPass, dashUser, dashPass string) {
	t.Helper()
	addr = os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping ClickHouse dashboard engine e2e test")
	}
	writerUser = os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME")
	writerPass = os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")
	dashUser = os.Getenv("CLICKHOUSE_USERNAME")
	dashPass = os.Getenv("CLICKHOUSE_PASSWORD")
	return
}

// e2eCHRawConn opens a bare clickhouse-go connection with the WRITER credentials — fixture
// setup only, never the production chdash.Client under test (mirrors
// internal/database/chdash_test_helper_test.go's chRawConn, duplicated here rather than
// imported because it is unexported in a different package's _test.go file).
func e2eCHRawConn(t *testing.T, addr, user, pass string) *sql.DB {
	t.Helper()
	db := chdriver.OpenDB(&chdriver.Options{
		Addr: []string{addr},
		Auth: chdriver.Auth{Database: "pulse", Username: user, Password: pass},
	})
	if err := db.Ping(); err != nil {
		t.Fatalf("e2eCHRawConn: ping: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

const e2eChEventCols = `id, site_id, session_id, visitor_id, event_name, path, referrer,
	country, city, region, device_type, screen_resolution, browser, os, language, timezone,
	utm_source, utm_medium, utm_campaign, utm_term, utm_content,
	timestamp, duration, visible_duration, engaged_duration, scroll_depth,
	excluded, cerberus_verdict_id`

// e2eCopyEventsIntoClickHouse copies siteID's current Postgres events into ClickHouse's
// pulse.events, _version=1 _deleted=0 — the same shape the real CDC stream's INSERT path
// produces for a brand new row. Simplified from chLoadSiteFixture (no tombstone step): this
// fixture is always fresh, never re-seeded mid-test.
func e2eCopyEventsIntoClickHouse(t *testing.T, ctx context.Context, pg interface {
	DB() *sql.DB
}, ch *sql.DB, siteID string) int {
	t.Helper()
	rows, err := pg.DB().QueryContext(ctx, `SELECT `+e2eChEventCols+` FROM events WHERE site_id = $1 ORDER BY timestamp, id`, siteID)
	if err != nil {
		t.Fatalf("e2eCopyEventsIntoClickHouse: read postgres: %v", err)
	}
	defer rows.Close()

	insertSQL := `INSERT INTO pulse.events (` + e2eChEventCols + `, _version, _deleted) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	n := 0
	for rows.Next() {
		var (
			id, sid, sessionID, eventName, deviceType  sql.NullString
			visitorID, path, referrer                  sql.NullString
			country, city, region, screenRes           sql.NullString
			browser, osName, language, timezone        sql.NullString
			utmSource, utmMedium, utmCampaign          sql.NullString
			utmTerm, utmContent                        sql.NullString
			ts                                         time.Time
			duration, visibleDuration, engagedDuration sql.NullFloat64
			scrollDepth                                sql.NullInt64
			excluded                                   bool
			cerberusVerdictID                          sql.NullString
		)
		if err := rows.Scan(&id, &sid, &sessionID, &visitorID, &eventName, &path, &referrer,
			&country, &city, &region, &deviceType, &screenRes, &browser, &osName, &language, &timezone,
			&utmSource, &utmMedium, &utmCampaign, &utmTerm, &utmContent,
			&ts, &duration, &visibleDuration, &engagedDuration, &scrollDepth,
			&excluded, &cerberusVerdictID); err != nil {
			t.Fatalf("e2eCopyEventsIntoClickHouse: scan: %v", err)
		}
		if _, err := ch.ExecContext(ctx, insertSQL,
			e2eNullStr(id), e2eNullStr(sid), e2eNullStr(sessionID), e2eNullStr(visitorID), e2eNullStr(eventName),
			e2eNullStr(path), e2eNullStr(referrer),
			e2eNullStr(country), e2eNullStr(city), e2eNullStr(region), e2eNullStr(deviceType), e2eNullStr(screenRes),
			e2eNullStr(browser), e2eNullStr(osName), e2eNullStr(language), e2eNullStr(timezone),
			e2eNullStr(utmSource), e2eNullStr(utmMedium), e2eNullStr(utmCampaign), e2eNullStr(utmTerm), e2eNullStr(utmContent),
			ts, e2eNullF64(duration), e2eNullF64(visibleDuration), e2eNullF64(engagedDuration), e2eNullI64(scrollDepth),
			excluded, e2eNullStr(cerberusVerdictID), uint64(1), uint8(0),
		); err != nil {
			t.Fatalf("e2eCopyEventsIntoClickHouse: insert row %d: %v", n, err)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("e2eCopyEventsIntoClickHouse: rows: %v", err)
	}
	e2eCopyHoldsIntoClickHouse(t, ctx, pg, ch, siteID)
	return n
}

// e2eCopyHoldsIntoClickHouse gives every session with a marked row a hold in pulse.conviction_holds
// (invariant H: the verdict of its earliest marked row, over its marked rows' range), plus every hold
// Postgres already has for the site. Since Phase 4 §4A.15 the hold is the only conviction record a
// ClickHouse read filters on, so a fixture that marks a row without its hold would show the row on
// ClickHouse while the Postgres oracle hides it.
func e2eCopyHoldsIntoClickHouse(t *testing.T, ctx context.Context, pg interface {
	DB() *sql.DB
}, ch *sql.DB, siteID string) {
	t.Helper()
	rows, err := pg.DB().QueryContext(ctx, `
		SELECT session_id, verdict_id::text, first_at, last_at FROM cerberus_session_holds WHERE site_id = $1
		UNION ALL
		SELECT session_id, (array_agg(cerberus_verdict_id::text ORDER BY timestamp, id))[1], min(timestamp), max(timestamp)
		  FROM events
		 WHERE site_id = $1 AND cerberus_verdict_id IS NOT NULL
		   AND session_id NOT IN (SELECT session_id FROM cerberus_session_holds WHERE site_id = $1)
		 GROUP BY session_id`, siteID)
	if err != nil {
		t.Fatalf("e2eCopyHoldsIntoClickHouse: read postgres: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var session, verdict string
		var first, last time.Time
		if err := rows.Scan(&session, &verdict, &first, &last); err != nil {
			t.Fatalf("e2eCopyHoldsIntoClickHouse: scan: %v", err)
		}
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.conviction_holds
			(site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted) VALUES (?, ?, ?, ?, ?, ?, 1, 0)`,
			siteID, session, verdict, first, last, first); err != nil {
			t.Fatalf("e2eCopyHoldsIntoClickHouse: insert: %v", err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("e2eCopyHoldsIntoClickHouse: rows: %v", err)
	}
}

// e2eInsertCHOnlyEvent writes ONE event directly into ClickHouse, with no corresponding
// Postgres row — the observable proof that a response containing `path` was actually built by
// the ClickHouse engine. A silent fallback to Postgres cannot produce this row under any
// circumstance, because Postgres never has it.
func e2eInsertCHOnlyEvent(t *testing.T, ctx context.Context, ch *sql.DB, siteID, sessionID, path string) {
	t.Helper()
	e2eInsertCHOnlyEventAt(t, ctx, ch, siteID, sessionID, path, time.Now().UTC())
}

// e2eInsertCHOnlyEventAt is e2eInsertCHOnlyEvent at a chosen instant (the overview's earlier days, 24-11-2026).
func e2eInsertCHOnlyEventAt(t *testing.T, ctx context.Context, ch *sql.DB, siteID, sessionID, path string, at time.Time) {
	t.Helper()
	insertSQL := `INSERT INTO pulse.events (` + e2eChEventCols + `, _version, _deleted) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if _, err := ch.ExecContext(ctx, insertSQL,
		uuid.New().String(), siteID, sessionID, sessionID, "pageview",
		path, nil,
		nil, nil, nil, "desktop", nil,
		nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		at.UTC(), nil, nil, nil, nil,
		false, nil, uint64(1), uint8(0),
	); err != nil {
		t.Fatalf("e2eInsertCHOnlyEvent: %v", err)
	}
}

func e2eNullStr(v sql.NullString) any {
	if !v.Valid {
		return nil
	}
	return v.String
}
func e2eNullF64(v sql.NullFloat64) any {
	if !v.Valid {
		return nil
	}
	return v.Float64
}
func e2eNullI64(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return int16(v.Int64)
}

// e2eFallbackTotal sums pulse_dashboard_engine_fallback_total across every reason
// chdash.ClassifyError (plus the "busy"/no-free-slot and "unavailable" gates
// chDashboardEligible/buildDashboardViaClickHouse themselves use) can produce — see
// dashboard_engine.go's chFallbackReason and chdash.ClassifyError's own doc comment for the
// full set. A rise in this sum across a request proves the engine fell back to Postgres,
// whatever the specific reason; holding steady is this test's secondary proof (alongside the
// CH-only marker) that the response was actually ClickHouse-served.
func e2eFallbackTotal() float64 {
	// Exactly the label strings chFallbackReason (dashboard_engine.go) and
	// buildDashboardOnce's call site (stats.go) can produce: bare "busy" (the live-concurrency
	// gate), bare "unavailable" (chDashboardEligible's own pre-dial check), "skipped_watermark"
	// (ErrorClassStaleWatermark's remap), "ch_error" (ErrorClassOther, already "ch_"-shaped),
	// and "ch_" + every other ErrorClass.
	reasons := []string{
		"busy", "unavailable", "skipped_watermark", string(chdash.ErrorClassOther),
		"ch_" + string(chdash.ErrorClassMemoryLimit), "ch_" + string(chdash.ErrorClassTimeout),
		"ch_" + string(chdash.ErrorClassBusy), "ch_" + string(chdash.ErrorClassConfig),
		"ch_" + string(chdash.ErrorClassUnavailable),
		// PULSE-254: too_many_rows is chFallbackReason's own bare label on this metric (the real
		// fallback path, not shadow mode's "ch_"-prefixed remap) — both spellings are summed so
		// this stays a safe superset regardless of which convention a given call site uses.
		string(chdash.ErrorClassTooManyRows), "ch_" + string(chdash.ErrorClassTooManyRows),
	}
	var total float64
	for _, r := range reasons {
		total += testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues(r))
	}
	return total
}

func e2eHasPath(resp DashboardResponse, path string) bool {
	for _, p := range resp.TopPages {
		if p.Path == path {
			return true
		}
	}
	return false
}

func e2eKeySet(raw map[string]json.RawMessage) map[string]bool {
	set := make(map[string]bool, len(raw))
	for k := range raw {
		set[k] = true
	}
	return set
}

func e2eKeyDiff(want, got map[string]bool) (missing, extra []string) {
	for k := range want {
		if !got[k] {
			missing = append(missing, k)
		}
	}
	for k := range got {
		if !want[k] {
			extra = append(extra, k)
		}
	}
	return
}

func TestClickHouseDashboardServesSameTopLevelFieldsAsPostgres(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	chAddr, writerUser, writerPass, dashUser, dashPass := e2eCHEnv(t)

	ctx := context.Background()
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	dashboardCache, _, _ := newWarmerDeps(t)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	// events is partitioned by month and migration 037's step 4 only creates partitions for
	// months that already HAD data at migrate time — a freshly migrated test database has
	// none, so "today"'s partition does not exist yet. create_monthly_partition(0) is the same
	// function the production partition manager calls ahead of time; months_ahead=0 is this
	// month (see internal/api/data_window_db_test.go's ensurePartitionsBack for the pattern).
	if _, err := db.DB().ExecContext(ctx, `SELECT create_monthly_partition($1)`, 0); err != nil {
		t.Fatalf("create current month's events partition: %v", err)
	}

	sharedSessionID := "pulse236-e2e-shared-" + site.ID
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp)
		VALUES (gen_random_uuid(), $1, $2, $2, 'pageview', '/pulse236-e2e-shared', 'desktop', now())`,
		site.ID, sharedSessionID); err != nil {
		t.Fatalf("seed shared pageview: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().ExecContext(context.Background(), `DELETE FROM events WHERE site_id = $1`, site.ID)
	})

	// A custom event with a configured goal name: the goal card's display_name comes from the
	// Postgres goals table on both engines (ClickHouse holds no goals table).
	const goalEvent, goalName = "pulse236_e2e_goal", "PULSE-236 e2e goal"
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp)
		VALUES (gen_random_uuid(), $1, $2, $2, $3, '/pulse236-e2e-shared', 'desktop', now())`,
		site.ID, sharedSessionID, goalEvent); err != nil {
		t.Fatalf("seed goal event: %v", err)
	}
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO goals (site_id, name, event_name) VALUES ($1, $2, $3)`,
		site.ID, goalName, goalEvent); err != nil {
		t.Fatalf("seed goal: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().ExecContext(context.Background(), `DELETE FROM goals WHERE site_id = $1`, site.ID)
	})

	// Apply the real ClickHouse schema. ApplySchema's CREATE TABLE IF NOT EXISTS is idempotent,
	// safe against a shared throwaway ClickHouse that other tests/processes may also be using.
	chSchemaConn, err := cdc.ConnectClickHouse(ctx, &cdc.Config{
		ClickHouseAddr: chAddr, ClickHouseUser: writerUser, ClickHousePassword: writerPass, ClickHouseDatabase: "pulse",
	})
	if err != nil {
		t.Fatalf("connect clickhouse (writer, schema): %v", err)
	}
	if err := chSchemaConn.ApplySchema(ctx); err != nil {
		t.Fatalf("apply clickhouse schema: %v", err)
	}
	if err := chSchemaConn.Close(); err != nil {
		t.Fatalf("close schema connection: %v", err)
	}

	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	if n := e2eCopyEventsIntoClickHouse(t, ctx, db, ch, site.ID); n == 0 {
		t.Fatal("e2eCopyEventsIntoClickHouse copied zero rows — the shared pageview did not make it into clickhouse")
	}

	const chOnlyPath = "/pulse236-e2e-chonly-marker"
	e2eInsertCHOnlyEvent(t, ctx, ch, site.ID, "pulse236-e2e-chonly-"+site.ID, chOnlyPath)

	if err := precut.StampAhead(ctx, ch, 0); err != nil {
		t.Fatalf("seed watermark: %v", err)
	}

	cc, err := chdash.NewClient(ctx, chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{chAddr}, Database: "pulse", Username: dashUser, Password: dashPass,
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })

	// Available() starts false until the first probe/query succeeds. chDashboardEligible would
	// otherwise treat this freshly opened client as unreachable and silently take the Postgres
	// path on the very first request — the exact boot-time race this probe exists to survive.
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	deadline := time.Now().Add(5 * time.Second)
	for !cc.Available() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}

	// Two SEPARATE routers, each with its own dashboardCache backed by its OWN fresh
	// miniredis (newWarmerDeps starts a new instance every call) — deliberately, so the
	// clickhouse-served request can never be answered from a cache entry the postgres-served
	// baseline request already wrote for the identical cache key (same site, same
	// period/interval/limit). Reusing one cache across both requests was tried first and made
	// this test pass VACUOUSLY: the second call returned the first call's cached (postgres)
	// body without the engine running at all, which is exactly the silent-fallback shape this
	// test exists to catch — just produced by the test's own harness instead of by the code
	// under test.
	newRouter := func(cache *cache.DashboardCache) *gin.Engine {
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/dashboard", ReadReplicaMiddleware(db), GetDashboardHandler(db, cache))
		return r
	}

	doRequest := func(r *gin.Engine) (int, map[string]json.RawMessage, DashboardResponse) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?period=today&interval=hour&limit=10", nil)
		r.ServeHTTP(w, req)
		var raw map[string]json.RawMessage
		var resp DashboardResponse
		if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode raw response (status %d, body %s): %v", w.Code, w.Body.String(), err)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode typed response: %v", err)
		}
		return w.Code, raw, resp
	}

	// Baseline: the zero-value engine config (Mode "" => postgres), same as production before
	// any DASHBOARD_ENGINE configuration.
	SetDashboardEngineConfig(DashboardEngineConfig{})
	t.Cleanup(func() { SetDashboardEngineConfig(DashboardEngineConfig{}) })

	pgCode, pgRaw, pgResp := doRequest(newRouter(dashboardCache))
	if pgCode != http.StatusOK {
		t.Fatalf("postgres-served baseline request returned %d", pgCode)
	}
	if pgResp.Site == nil || pgResp.Site.ID != site.ID {
		t.Fatalf("postgres-served baseline has no site: %+v", pgResp.Site)
	}
	if e2eHasPath(pgResp, chOnlyPath) {
		t.Fatalf("the CH-only marker %q is visible from the POSTGRES-served baseline — fixture setup is wrong, "+
			"it must exist in ClickHouse only", chOnlyPath)
	}

	fallbackBefore := e2eFallbackTotal()

	SetDashboardEngineConfig(DashboardEngineConfig{
		Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second,
	})

	chCacheDeps, _, _ := newWarmerDeps(t)
	chCode, chRaw, chResp := doRequest(newRouter(chCacheDeps))
	if chCode != http.StatusOK {
		t.Fatalf("clickhouse-served request returned %d: %v", chCode, chRaw)
	}

	if fallbackAfter := e2eFallbackTotal(); fallbackAfter != fallbackBefore {
		t.Fatalf("pulse_dashboard_engine_fallback_total rose by %v across the clickhouse-served request — "+
			"the engine silently fell back to postgres instead of actually being served by clickhouse",
			fallbackAfter-fallbackBefore)
	}
	if !e2eHasPath(chResp, chOnlyPath) {
		t.Fatalf("the CH-only marker %q is ABSENT from the clickhouse-served response's top_pages — this response "+
			"was not actually served by ClickHouse (a silent postgres fallback would look identical on every "+
			"other field this test checks, which is exactly the vacuous-pass this marker exists to rule out)",
			chOnlyPath)
	}

	// ─── The actual PULSE-236 regression: every non-card top-level field ───────────────────────
	if chResp.Site == nil {
		t.Fatal("clickhouse-served response has site == nil (the PULSE-236 regression: an empty base response)")
	}
	if chResp.Site.ID != site.ID {
		t.Errorf("clickhouse-served site.id = %q, want %q", chResp.Site.ID, site.ID)
	}
	if chResp.Site.Domain == "" || chResp.Site.Domain != pgResp.Site.Domain {
		t.Errorf("clickhouse-served site.domain = %q, postgres-served site.domain = %q, want equal and non-empty",
			chResp.Site.Domain, pgResp.Site.Domain)
	}
	if chResp.Imported != pgResp.Imported {
		t.Errorf("clickhouse-served imported = %+v, postgres-served = %+v, want equal", chResp.Imported, pgResp.Imported)
	}
	if len(chResp.ImportedCards) != len(pgResp.ImportedCards) {
		t.Errorf("clickhouse-served imported_cards has %d entries, postgres-served has %d (both from the same base "+
			"response, so these must match)", len(chResp.ImportedCards), len(pgResp.ImportedCards))
	}
	if chResp.ImportedGoals != pgResp.ImportedGoals {
		t.Errorf("clickhouse-served imported_goals = %+v, postgres-served = %+v, want equal", chResp.ImportedGoals, pgResp.ImportedGoals)
	}
	if chResp.DateRange != pgResp.DateRange {
		t.Errorf("clickhouse-served date_range = %+v, postgres-served = %+v, want equal", chResp.DateRange, pgResp.DateRange)
	}
	if chResp.Interval != pgResp.Interval {
		t.Errorf("clickhouse-served interval = %q, postgres-served = %q, want equal", chResp.Interval, pgResp.Interval)
	}

	// The goal card's configured display name, on both engines.
	goalDisplayName := func(resp DashboardResponse) string {
		for _, g := range resp.GoalCounts {
			if g != nil && g.EventName == goalEvent {
				if g.DisplayName == nil {
					return "<nil>"
				}
				return *g.DisplayName
			}
		}
		return "<row absent>"
	}
	if pg, chv := goalDisplayName(pgResp), goalDisplayName(chResp); pg != goalName || chv != goalName {
		t.Errorf("goal display_name: postgres-served %q, clickhouse-served %q, want both %q", pg, chv, goalName)
	}

	// The SET of top-level JSON keys must be identical. Several fields (GoalCounts/ScrollDepth)
	// are `omitempty`; comparing key sets, not just the fields this test names explicitly,
	// catches a future regression that drops a field this test did not think to check by value.
	pgKeys, chKeys := e2eKeySet(pgRaw), e2eKeySet(chRaw)
	if missing, extra := e2eKeyDiff(pgKeys, chKeys); len(missing) > 0 || len(extra) > 0 {
		t.Errorf("clickhouse-served response's top-level JSON keys differ from postgres-served: missing %v, extra %v",
			missing, extra)
	}
}
