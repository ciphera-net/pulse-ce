package api

import (
	"os"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestDaystateAssemblyKeepsTheDayStateSeries pins why the day-state path has its own response
// assembly: a day-state merge fills TodayDashboard.DailyStats for the request's interval and never
// SeriesHour/SeriesDay, while the raw engine's assembleCHDashboardResponse reads the series through
// SharedBuild.SeriesForInterval. Routing a day-state result through the raw assembly would serve an
// empty series; the day-state assembly must carry DailyStats through unchanged.
func TestDaystateAssemblyKeepsTheDayStateSeries(t *testing.T) {
	v := 7
	dash := &database.TodayDashboard{
		DailyStats: []*database.DailyStat{{Pageviews: 3, Visitors: 2, Visits: &v}, {Pageviews: 5, Visitors: 4, Visits: &v}},
	}

	got := assembleDaystateDashboardResponse(&DashboardResponse{}, dash, 9, nil)
	if len(got.DailyStats) != 2 || got.DailyStats[1].Pageviews != 5 {
		t.Fatalf("day-state assembly DailyStats = %+v, want the merge's two buckets carried through", got.DailyStats)
	}
	if got.RealtimeVisitors != 9 {
		t.Fatalf("RealtimeVisitors = %d, want 9", got.RealtimeVisitors)
	}

	// The trap this guards: the raw engine's assembly reads SeriesHour/SeriesDay, which a day-state
	// result leaves empty.
	raw := assembleCHDashboardResponse(&DashboardResponse{}, &chdash.SharedBuild{Dash: dash, BuiltLimit: 10}, "day", 10, 9, nil)
	if len(raw.DailyStats) != 0 {
		t.Fatalf("expected the raw assembly to drop a day-state series (SeriesDay unset); got %d buckets — if this changed, re-check whether the day-state path still needs its own assembly", len(raw.DailyStats))
	}
}

// TestDaystatePathDoesNotUseTheRawAssembly pins the call site the test above cannot reach without a
// live ClickHouse: buildDashboardViaDaystate must assemble through assembleDaystateDashboardResponse.
// Same source-text convention as TestSharedBuildsWiring_GatedOnConfigFlag.
func TestDaystatePathDoesNotUseTheRawAssembly(t *testing.T) {
	src, err := os.ReadFile("dashboard_engine_daystate.go")
	if err != nil {
		t.Fatalf("read dashboard_engine_daystate.go: %v", err)
	}
	if strings.Contains(string(src), "assembleCHDashboardResponse(") {
		t.Fatal("dashboard_engine_daystate.go calls assembleCHDashboardResponse: a day-state result has no SeriesHour/SeriesDay, so the raw assembly would serve an empty series; use assembleDaystateDashboardResponse")
	}
	if !strings.Contains(string(src), "assembleDaystateDashboardResponse(base, result.Dash") {
		t.Fatal("buildDashboardViaDaystate no longer assembles through assembleDaystateDashboardResponse")
	}
}
