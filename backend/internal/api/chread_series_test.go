package api

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-282 Track A5/A13 — chread_series.go's own eligibility guards, unit-tested without a DB or
// a live ClickHouse connection (mirrors TestChListsEligibleRejectsOffEngine's own shape,
// dashboard_engine_shared_build_test.go). Interval-shape and range-eligibility proofs (chread.
// Eligible's "hour"|"day" set, chDashboardRangeEligible's own range cap) need a reachable
// *chdash.Client to get past the Available() guard below and are exercised by the DB-backed
// equivalence suite instead (internal/database/chread_series_equivalence_test.go), the same split
// chread_lists.go's own test coverage already draws.
// ══════════════════════════════════════════════════════════════════════════════════════════════

// TestChSeriesEligibleRejectsOffEngine pins chSeriesEligible's own first two guards (cfg.Mode and
// cfg.Client) — both must short-circuit BEFORE touching db or scope at all (a nil *database.Client
// or a nil *database.ImportScope would panic on the very first real call otherwise), so passing
// nil for both here doubles as the proof that neither guard needs a live database or a loaded
// import scope to reject an off/unconfigured engine.
func TestChSeriesEligibleRejectsOffEngine(t *testing.T) {
	siteID := "11111111-1111-1111-1111-111111111111"
	start, end := time.Now().Add(-time.Hour), time.Now()

	t.Run("mode postgres", func(t *testing.T) {
		cfg := DashboardEngineConfig{Mode: "postgres"}
		if chSeriesEligible(context.Background(), cfg, nil, nil, siteID, start, end, "hour", database.PageFilters{}, nil) {
			t.Fatal("Mode=postgres must never be eligible")
		}
	})
	t.Run("mode unset", func(t *testing.T) {
		cfg := DashboardEngineConfig{}
		if chSeriesEligible(context.Background(), cfg, nil, nil, siteID, start, end, "hour", database.PageFilters{}, nil) {
			t.Fatal("the zero-value config must never be eligible")
		}
	})
	t.Run("mode clickhouse but no client", func(t *testing.T) {
		cfg := DashboardEngineConfig{Mode: "clickhouse", Client: nil}
		if chSeriesEligible(context.Background(), cfg, nil, nil, siteID, start, end, "hour", database.PageFilters{}, nil) {
			t.Fatal("Mode=clickhouse with a nil Client must never be eligible")
		}
	})
}

// TestChSeriesSurfaceCtxMarksAnIneligibleRequestPostgresOnly proves chSeriesSurfaceCtx's own
// contract directly: an ineligible request's ctx carries NO surface tag (a surface tag here would
// route a postgres-mode request through a dead ClickHouse arm), and since PUL-16 Phase 2 it
// carries the ineligible mark instead (analytics.WithIneligible), so routeRead counts the
// Postgres-only read on pulse_analytics_read_ineligible_total before running the leaf.
func TestChSeriesSurfaceCtxMarksAnIneligibleRequestPostgresOnly(t *testing.T) {
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "postgres"})
	t.Cleanup(func() { SetDashboardEngineConfig(DashboardEngineConfig{}) })

	siteID := "11111111-1111-1111-1111-111111111111"
	start, end := time.Now().Add(-time.Hour), time.Now()

	got := chSeriesSurfaceCtx(context.Background(), nil, nil, siteID, start, end, "hour", database.PageFilters{}, nil)
	if _, tagged := analytics.SurfaceFrom(got); tagged {
		t.Fatal("an ineligible request must carry no surface tag")
	}
	if s, marked := analytics.IneligibleFrom(got); !marked || s != CHSeriesSurface {
		t.Fatalf("an ineligible request must carry the ineligible mark for %q, got %q (marked=%v)", CHSeriesSurface, s, marked)
	}
}

// TestChSeriesArmRefusesAnUnsupportedIntervalWithoutDialingClickHouse proves chSeriesArm's own
// defensive interval check runs BEFORE it ever reaches the router client — router is nil here
// (would itself fail on CHClient() if reached, chread.Client.CHClient's own nil-receiver doc
// comment makes that safe, but the point is this never needs to: chSeriesEligible's own
// chread.Eligible check already refuses any grain the statement has no card for before a real
// request's ctx is ever tagged, so this arm is defence in depth, not a path a real request
// takes). "week"/"month" are a SEPARATE branch of chSeriesArm (chSeriesWeekMonthArm) that never
// reaches this inner check at all, and "minute" is a real grain since PUL-16 Phase 2.
func TestChSeriesArmRefusesAnUnsupportedIntervalWithoutDialingClickHouse(t *testing.T) {
	site := &database.Site{ID: "11111111-1111-1111-1111-111111111111"}
	start, end := time.Now().Add(-time.Hour), time.Now()

	arm := chSeriesArm(nil, site, site.ID, start, end, "quarter", database.PageFilters{})
	_, err := arm(context.Background())
	if err != errCHSeriesUnsupportedInterval {
		t.Fatalf("interval=quarter: got err=%v, want errCHSeriesUnsupportedInterval", err)
	}
}

// TestChSeriesWeekMonthDaystateEligibleRejectsFilteredAndOffDaystate pins
// chSeriesWeekMonthDaystateEligible's own guards without a live ClickHouse or Postgres
// connection: day-state mode off, and a filtered request, must both refuse regardless of range
// shape (unlike the raw hour/day branch, which only refuses a filter that fails to COMPILE — see
// chSeriesEligible's own doc comment on why week/month's rule is stricter).
func TestChSeriesWeekMonthDaystateEligibleRejectsFilteredAndOffDaystate(t *testing.T) {
	site := &database.Site{ID: "11111111-1111-1111-1111-111111111111", Timezone: "Europe/Brussels"}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	t.Run("nil site", func(t *testing.T) {
		if chSeriesWeekMonthDaystateEligible(nil, start, end, database.PageFilters{}, nil) {
			t.Fatal("a nil site must never be eligible")
		}
	})
	t.Run("daystate off", func(t *testing.T) {
		SetDaystateEngineConfig(DaystateEngineConfig{})
		t.Cleanup(func() { SetDaystateEngineConfig(DaystateEngineConfig{}) })
		if chSeriesWeekMonthDaystateEligible(site, start, end, database.PageFilters{}, nil) {
			t.Fatal("daystate mode off must never be eligible, regardless of range shape")
		}
	})
	t.Run("filtered, even with daystate nominally on", func(t *testing.T) {
		// Mode "on" alone cannot make this true (sharedBuildDaystateAvailable's own Client==nil
		// check fails first), so this also proves filters are checked no later than that —
		// not that it is reachable in production with no client.
		SetDaystateEngineConfig(DaystateEngineConfig{Mode: "on"})
		t.Cleanup(func() { SetDaystateEngineConfig(DaystateEngineConfig{}) })
		filters := []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}
		if chSeriesWeekMonthDaystateEligible(site, start, end, database.PageFilters{Dimensions: filters}, nil) {
			t.Fatal("a filtered request must never be eligible for week/month day-state")
		}
	})
}
