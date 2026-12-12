package database_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestCHDashboardScaleBench is a MANUAL, one-off measurement, not part of the regular CI
// selection — run directly with -run, against a ClickHouse already loaded from the 10M-row
// loadtest fixture (PULSE-236 step 5's scale verification). It prints latency, never asserts a
// bound: the DEFAULT skip (no TEST_CLICKHOUSE_ADDR) keeps it out of every other run.
func TestCHDashboardScaleBench(t *testing.T) {
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set")
	}
	siteID := os.Getenv("CH_SCALE_SITE_ID")
	if siteID == "" {
		t.Skip("CH_SCALE_SITE_ID not set")
	}
	// CLICKHOUSE_USERNAME/CLICKHOUSE_PASSWORD are optional here, same env vars config.go reads
	// for the real engine — lets this manual bench run AS the production-shaped restricted user
	// (readonly=2 + the CREATE TEMPORARY TABLE grant, PULSE-236 perf stream's own finding) instead
	// of always falling back to ClickHouse's unauthenticated `default` user.
	// CLICKHOUSE_MAX_QUERY_MEMORY_BYTES, same env var config.go reads for the real engine's own
	// cap (PULSE-236 perf stream) — 0/unset leaves it off, matching withQuerySettings' own
	// "maxMemoryBytes <= 0 is a no-op" contract.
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

	runOne := func(label string, start, end time.Time, interval string) {
		seriesEnd := end
		if now := time.Now(); now.Before(seriesEnd) {
			seriesEnd = now
		}
		in := database.TodaySinglePassInput{
			SiteID: siteID, StartDate: start, EndDate: end, Timezone: rrTZ, Loc: rrLoc,
			SeriesEnd: seriesEnd, Interval: interval, Limit: 10,
			CountryLimit: 250, GoalsLimit: 100, HideUnknownLocations: false,
		}
		for i := 0; i < 3; i++ {
			t0 := time.Now()
			dash, err := cc.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
			elapsed := time.Since(t0)
			if err != nil {
				// Logged, not Fatalf: a range that exceeds the memory cap above is a reportable
				// MEASUREMENT for this manual bench (exactly the "report the real numbers whether
				// met or not" instruction), not a reason to abort every OTHER range's runs.
				t.Logf("%s run %d: ERROR after %v: %v", label, i, elapsed, err)
				continue
			}
			t.Logf("%s run %d: %v (pageviews=%d visitors=%d)", label, i, elapsed, dash.Stats.Pageviews, dash.Stats.Visitors)
		}
	}

	day := bruDate(2026, time.September, 17)
	dayEnd := day.AddDate(0, 0, 1).Add(-time.Microsecond)
	runOne("single busiest day (hour)", day, dayEnd, "hour")

	if os.Getenv("CH_SCALE_WEEK") == "1" {
		weekStart := bruDate(2026, time.September, 11)
		weekEnd := bruDate(2026, time.September, 18).Add(-time.Microsecond)
		runOne("7-day range (day)", weekStart, weekEnd, "day")
	}
}
