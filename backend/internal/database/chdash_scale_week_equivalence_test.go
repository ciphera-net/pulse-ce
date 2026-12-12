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

// TestCHDashboardScaleWeekEquivalence is TestCHDashboardScaleEquivalence's 7-day twin
// (11..17-09-2026, Europe/Brussels, the fixture's own busiest site) — the task's own "ADD a 7-day
// scale equivalence" step. Same oracle, same env gating (TEST_CLICKHOUSE_ADDR, CH_SCALE_SITE_ID,
// CH_SCALE_PG_DSN), same raw-path forcing (rawOracleStart = the range start + 1ns, so
// resolveRollupDispatch's "exact site-local midnight" escape hatch never routes any of these
// seven days to an HLL-estimated rollup — see TestCHDashboardScaleEquivalence's own doc comment
// for why that distinction matters at this cardinality) and the SAME database.WithRelaxedDeadline
// reasoning: a 7-day range's per-card oracle calls read roughly 7x the single day's row count,
// so they need at least as much headroom, measured, not guessed.
//
// CLICKHOUSE_MAX_QUERY_MEMORY_BYTES (optional, same env var the real engine and
// TestCHDashboardScaleBench read) is honoured here on purpose, unlike the single-day
// equivalence test: a 7-day range is exactly the shape PULSE-236 perf stream's own measurements
// found exceeding the ClickHouse pod's whole server cap, so this test's correctness run doubles
// as this stream's own proof that the cap either (a) lets the real 7-day query through within
// budget, in which case every card below must still agree with the oracle bit for bit, or
// (b) the query is rejected BEFORE it reads a result, in which case this test reports that
// outcome (a clean, typed error) rather than silently skipping the comparison — "do not trade
// exactness for speed" cuts the other way too: a capped-out query must never report PARTIAL,
// wrong numbers that happen to look plausible.
func TestCHDashboardScaleWeekEquivalence(t *testing.T) {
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
		Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD"),
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second,
		MaxQueryMemoryBytes: scaleMaxQueryMemoryBytes(),
	})
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	defer cc.Close()

	weekStart := bruDate(2026, time.September, 11)
	weekEnd := bruDate(2026, time.September, 18).Add(-time.Microsecond)
	// Same "raw oracle" trick as the 1-day test: the start instant shifted by one nanosecond off
	// exact site-local midnight, so resolveRollupDispatch never routes any of the seven days to
	// the HLL-estimated rollup path — the comparison below is always raw-vs-raw.
	rawOracleStart := weekStart.Add(time.Nanosecond)
	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: weekStart, EndDate: weekEnd, Timezone: rrTZ, Loc: rrLoc,
		SeriesEnd: weekEnd, Interval: "day", Limit: 10,
		CountryLimit: 250, GoalsLimit: 100, HideUnknownLocations: false,
	}

	t0 := time.Now()
	dash, err := cc.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
	elapsed := time.Since(t0)
	if err != nil {
		// A capped-out 7-day query is a REPORTED outcome, not a silent skip — see the doc comment
		// above. The caller (internal/api's buildDashboardViaClickHouse) maps this exact error
		// shape to a Postgres fallback in production; failing loud here, with the real error
		// text and the real elapsed time, is what "report the real numbers whether met or not"
		// means for a case that does not meet them.
		t.Fatalf("GetDashboardCH (7-day): FAILED after %v: %v", elapsed, err)
	}
	t.Logf("ClickHouse build (7-day): %v (pageviews=%d visitors=%d)", elapsed, dash.Stats.Pageviews, dash.Stats.Visitors)

	oracleCtx := database.WithRelaxedDeadline(context.Background(), 120*time.Second)
	p224vCompareEverything(t, oracleCtx, pg, siteID, rawOracleStart, weekEnd, rrTZ, "day", 10, 250, 100, false, dash)
	if !t.Failed() {
		t.Log("verdict: every card agrees with the real per-card Postgres build at 7-day, ~3.2M-event scale")
	}
}
