package api

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-282 Track A10 — chGoalsEligible's own baseline-guard AND limit-ceiling unit tests.
// ══════════════════════════════════════════════════════════════════════════════════════════════

// TestChGoalsLimitEligibleBoundary is the mutation-sensitive pin on this file's one lane-specific
// guard: exactly chGoalsBuiltLimit is still eligible (a build made AT the ceiling fully answers a
// request asking for exactly that many rows — never off-by-one too strict), one above it is not.
// Also pins the ceiling's own CONCRETE value (LimitMaxPages, 1,000 since PUL-17) and that
// buildTodaySinglePassInputForCH builds AT it — a mismatch would make chGoalsEligible declare a
// request "fits" when the shared build it would read was never made that big.
func TestChGoalsLimitEligibleBoundary(t *testing.T) {
	if chGoalsBuiltLimit != LimitMaxPages { // LimitMaxPages itself is pinned at 1,000 (chread_lists_limit_test.go)
		t.Fatalf("chGoalsBuiltLimit = %d, want LimitMaxPages (1000)", chGoalsBuiltLimit)
	}
	if got := buildTodaySinglePassInputForCH(&database.Site{Timezone: "UTC"}, "s", time.Now().Add(-time.Hour), time.Now(), "", 20, false).GoalsLimit; got != chGoalsBuiltLimit {
		t.Fatalf("buildTodaySinglePassInputForCH builds GoalsLimit %d, want chGoalsBuiltLimit %d", got, chGoalsBuiltLimit)
	}
	cases := []struct {
		limit int
		want  bool
	}{
		{0, true},
		{1, true},
		{20, true},  // GetGoalStatsHandler's own default
		{100, true}, // the dashboard's own goals card
		{999, true},
		{1000, true},  // exactly the ceiling (the growth report's ranking): still eligible
		{1001, false}, // one above: must never short-serve
	}
	for _, tc := range cases {
		if got := chGoalsLimitEligible(tc.limit); got != tc.want {
			t.Errorf("chGoalsLimitEligible(%d) = %v, want %v", tc.limit, got, tc.want)
		}
	}
}

// TestChGoalsEligibleRejectsOffEngine mirrors TestChListsEligibleRejectsOffEngine/
// TestChCampaignsEligibleRejectsOffEngine: every baseline guard must reject BEFORE touching db
// (nil here doubles as the proof), independent of the limit-ceiling guard this surface adds on top
// (a small, in-ceiling limit is used throughout so the NEW guard is never what causes the
// rejection in this test — TestChGoalsLimitEligibleBoundary above is where that guard is pinned
// on its own).
func TestChGoalsEligibleRejectsOffEngine(t *testing.T) {
	site := &database.Site{ID: "33333333-3333-3333-3333-333333333333"}
	start, end := time.Now().Add(-time.Hour), time.Now()
	const inCeilingLimit = 20

	t.Run("mode postgres", func(t *testing.T) {
		cfg := DashboardEngineConfig{Mode: "postgres"}
		if chGoalsEligible(context.Background(), cfg, nil, site, site.ID, start, end, database.PageFilters{}, inCeilingLimit) {
			t.Fatal("Mode=postgres must never be eligible")
		}
	})
	t.Run("mode unset", func(t *testing.T) {
		cfg := DashboardEngineConfig{}
		if chGoalsEligible(context.Background(), cfg, nil, site, site.ID, start, end, database.PageFilters{}, inCeilingLimit) {
			t.Fatal("the zero-value config must never be eligible")
		}
	})
	t.Run("mode clickhouse but no client", func(t *testing.T) {
		cfg := DashboardEngineConfig{Mode: "clickhouse", Client: nil}
		if chGoalsEligible(context.Background(), cfg, nil, site, site.ID, start, end, database.PageFilters{}, inCeilingLimit) {
			t.Fatal("Mode=clickhouse with a nil Client must never be eligible")
		}
	})
	t.Run("limit above ceiling short-circuits before touching db", func(t *testing.T) {
		// cfg is the zero value (already ineligible on its own) — this case's whole point is that
		// the limit guard rejects FIRST, with no db call, even if every other guard had passed; nil
		// db would panic on LoadImportScope if control ever reached it.
		cfg := DashboardEngineConfig{Mode: "clickhouse"}
		if chGoalsEligible(context.Background(), cfg, nil, site, site.ID, start, end, database.PageFilters{}, 1001) {
			t.Fatal("a request above chGoalsBuiltLimit must never be eligible")
		}
	})
}

// TestChGoalsSurfaceCtxLeavesIneligibleRequestsUntagged is
// TestChCampaignsSurfaceCtxLeavesIneligibleRequestsUntagged's twin for goals, including the
// limit-ceiling path specifically (an otherwise-unconfigured engine is already ineligible, so this
// proves the UNTAGGED-ctx CONTRACT holds for a limit-driven rejection too, not just an
// off-engine one).
func TestChGoalsSurfaceCtxLeavesIneligibleRequestsUntagged(t *testing.T) {
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "postgres"})
	defer SetDashboardEngineConfig(DashboardEngineConfig{})

	site := &database.Site{ID: "44444444-4444-4444-4444-444444444444"}
	start, end := time.Now().Add(-time.Hour), time.Now()

	t.Run("off engine", func(t *testing.T) {
		ctx := chGoalsSurfaceCtx(context.Background(), nil, site, site.ID, start, end, database.PageFilters{}, 20)
		if _, ok := analytics.SurfaceFrom(ctx); ok {
			t.Fatal("an ineligible goals request must not be tagged with a surface")
		}
	})
	t.Run("limit above ceiling", func(t *testing.T) {
		ctx := chGoalsSurfaceCtx(context.Background(), nil, site, site.ID, start, end, database.PageFilters{}, 1001)
		if _, ok := analytics.SurfaceFrom(ctx); ok {
			t.Fatal("a goals request above chGoalsBuiltLimit must not be tagged with a surface")
		}
	})
}

// TestDashboardGoalCardStaysAtOneHundredRows pins dashboardGoalRows: the dashboard's goals card is
// the 100 rows the per-card Postgres path served, even though every build now carries up to
// chGoalsBuiltLimit (1,000); both assembly paths (raw shared build, per-day state) truncate.
func TestDashboardGoalCardStaysAtOneHundredRows(t *testing.T) {
	if dashboardGoalRows != 100 {
		t.Fatalf("dashboardGoalRows = %d, want 100", dashboardGoalRows)
	}
	rows := make([]*database.GoalCountStat, 150)
	for i := range rows {
		rows[i] = &database.GoalCountStat{EventName: fmt.Sprintf("e%03d", i), Count: 150 - i}
	}
	got := assembleDaystateDashboardResponse(&DashboardResponse{}, &database.TodayDashboard{GoalCounts: rows}, 0, nil)
	if len(got.GoalCounts) != dashboardGoalRows || got.GoalCounts[0].EventName != "e000" || got.GoalCounts[99].EventName != "e099" {
		t.Fatalf("day-state dashboard goals card: %d rows, want the first %d", len(got.GoalCounts), dashboardGoalRows)
	}
	if got := assembleDaystateDashboardResponse(&DashboardResponse{}, &database.TodayDashboard{}, 0, nil); got.GoalCounts != nil {
		t.Fatalf("an empty goals card must stay nil, got %v", got.GoalCounts)
	}
}
