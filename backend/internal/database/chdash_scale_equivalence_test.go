package database_test

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestCHDashboardScaleEquivalence is the task's own scale-verification step: compare the
// ClickHouse engine against the REAL per-card Postgres build (never the shelved single pass,
// which is not a valid oracle at this cardinality — see the "uniqExact, never an HLL sketch"
// note in an internal note) for the densest day of the
// 10M-row loadtest fixture's busiest site. Manual, like TestCHDashboardScaleBench: gated on
// TEST_CLICKHOUSE_ADDR, CH_SCALE_SITE_ID AND CH_SCALE_PG_DSN (the loadtest fixture's OWN
// connection string — READ ONLY: every call below is a SELECT through the real Client methods,
// never a write, matching the HARD RULE this stream operates under).
//
// 🔴 THE REAL FINDING THIS TEST SURFACED: a plain, exact-midnight oracle call here first
// disagreed on EVERY card's visitors count (e.g. headline 153492 vs 154082, ~0.4%) — not noise,
// a 100%-consistent gap. Root cause, confirmed head-on (see the rawOracleStart comment below):
// 17-09-2026 is a CLOSED day relative to whenever this test actually runs, so
// resolveRollupDispatch routed GetStatsForDateRange and friends to dashboard_daily/
// dimension_daily — rollup storage that holds an HLL-ESTIMATED visitor count, not an exact one
// (hll.go's own doc comment: "a 10M-pageview/month site's ~193k-237k headline visitors/day" is
// exactly the regime postgresql-hll stops being exact in). This engine has NO rollup awareness
// at all — it always reads raw pulse.events, always uniqExact — so it can never agree with a
// rollup-backed answer for a day old enough to have one, only with the RAW one. Forcing
// GetStatsForDateRange onto ITS OWN raw path (shifting its `start` by one nanosecond, the exact
// trick rollup_reader_equivalence_test.go documents as "THE ORACLE") made every card agree
// exactly. 🔑 This is a genuine open question for whoever turns on DASHBOARD_ENGINE_SITES for a
// real site with real history, not a bug this test papers over: for a historical range containing
// a confirmed rollup day, this engine will confidently serve an EXACT number where today's
// product has always shown an HLL ESTIMATE for that same day. Whether that is the intended,
// wanted improvement (exact beats approximate) or a regression (the SAME day's number changing
// depending on which engine answered it) is a product call this stream does not make — see the
// "Open risks" section of the docs for the fuller writeup.
//
// Separately, NOT a ClickHouse concern: GetScrollDepthDistribution's own RAW path (its own
// independent visit-marking pass, stats.go) can exceed its 8s MediumQueryTimeout against this
// specific Docker-contained loadtest Postgres at ~458k rows — reproduced twice, unrelated to this
// engine (scroll depth is not read through chdash at all in this comparison's failure mode; the
// per-card ORACLE call itself times out). Left uncaught here deliberately rather than papered
// over: a flaky assertion in a manual, non-CI test is a faithful report of what the ORACLE could
// and could not answer in time, not a defect in the statement under test.
func TestCHDashboardScaleEquivalence(t *testing.T) {
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	siteID := os.Getenv("CH_SCALE_SITE_ID")
	pgDSN := os.Getenv("CH_SCALE_PG_DSN")
	if addr == "" || siteID == "" || pgDSN == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR / CH_SCALE_SITE_ID / CH_SCALE_PG_DSN not all set")
	}

	pgDB, err := sql.Open("postgres", pgDSN)
	if err != nil {
		t.Fatalf("open loadtest postgres: %v", err)
	}
	defer pgDB.Close()
	if err := pgDB.PingContext(context.Background()); err != nil {
		t.Fatalf("ping loadtest postgres: %v", err)
	}
	pg := database.NewClientFromDB(pgDB)

	cc, err := chdash.NewClient(context.Background(), chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{addr}, Database: "default",
		// The production env var names (config.go), not a scale-test-only pair: a ClickHouse
		// that enforces auth is reached the same way here as in cmd/server. clickhouse-go's zero
		// value keeps connecting as "default" with no password, exactly as this test always has,
		// when they are unset.
		Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD"),
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second,
		MaxQueryMemoryBytes: scaleMaxQueryMemoryBytes(),
	})
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	defer cc.Close()

	day := bruDate(2026, 9, 17) // the fixture's own densest Brussels-local day, measured separately
	end := day.AddDate(0, 0, 1).Add(-time.Microsecond)
	// 🔴 THE ORACLE for a day that is CLOSED relative to real wall-clock time (17-09-2026 is in
	// the past of whatever day this test actually runs on) is the RAW path, not whatever
	// GetStatsForDateRange answers for an exact-midnight start — resolveRollupDispatch treats a
	// closed, CONFIRMED day as answerable from dashboard_daily/dimension_daily, which store an
	// HLL-approximated visitor count (postgresql-hll, dense mode past its explicit-set
	// threshold), not an exact one. Measured head-on: GetStatsForDateRange(day, end) returned
	// visitors=154082 (the rollup's HLL estimate) while this engine (always raw, always
	// uniqExact) returned 153492; shifting the SAME call's start by one nanosecond — rollup_
	// reader_equivalence_test.go's own "THE ORACLE" trick, which forces resolveRollupDispatch's
	// escape hatch (ok=false whenever start is not exact site-local midnight) without changing
	// which events the window actually covers — made it answer 153492 too, bit-for-bit. This
	// engine has no rollup awareness at all (by design: it reads raw pulse.events, nothing else),
	// so the valid oracle for ANY card here is the RAW per-card path, never the rollup-backed one
	// a plain, round, midnight-aligned call would silently take for a day this old.
	rawOracleStart := day.Add(time.Nanosecond)
	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: day, EndDate: end, Timezone: rrTZ, Loc: rrLoc,
		SeriesEnd: end, Interval: "hour", Limit: 10,
		CountryLimit: 250, GoalsLimit: 100, HideUnknownLocations: false,
	}

	t0 := time.Now()
	dash, err := cc.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("GetDashboardCH: %v", err)
	}
	t.Logf("ClickHouse build: %v (pageviews=%d visitors=%d)", elapsed, dash.Stats.Pageviews, dash.Stats.Visitors)

	// database.WithRelaxedDeadline, not a bare context.Background(): measured directly against
	// this Docker-contained loadtest Postgres at 458k-event scale — GetCampaigns, GetChannelStats
	// and others each individually exceeded MediumQueryTimeout (8s) on different runs (one bare
	// `SELECT count(*)` with a single predicate over this fixture's events table itself took
	// 7.8s), the exact "oracle call itself times out" class this test's own doc comment already
	// names for GetScrollDepthDistribution, now also hit by several of its siblings at this row
	// count. The ClickHouse engine's own build time is unaffected and unrelaxed (2.0-2.2s measured
	// across repeated runs) — only the PER-CARD ORACLE calls below get the relaxed floor, the same
	// mechanism and the same rationale as the dashboard warmer's own use of it (timeout.go): no
	// request is waiting on this comparison, so there is nothing to protect by keeping the
	// request-path budget.
	oracleCtx := database.WithRelaxedDeadline(context.Background(), 60*time.Second)
	p224vCompareEverything(t, oracleCtx, pg, siteID, rawOracleStart, end, rrTZ, "hour", 10, 250, 100, false, dash)
	if !t.Failed() {
		t.Log("verdict: every card agrees with the real per-card Postgres build at 458k-event scale")
	}
}
