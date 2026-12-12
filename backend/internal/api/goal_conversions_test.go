package api

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestGoalConversionsCountsTheGoalsOwnMeasuredEvents: one goals read over the window, its end exclusive (the read's end
// is inclusive, so a microsecond earlier), and the count of the goal's own event name, what Pulse measured of it.
func TestGoalConversionsCountsTheGoalsOwnMeasuredEvents(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	site := &database.Site{ID: "site-1", Domain: "example.com", Timezone: "Europe/Brussels"}
	start := time.Date(2026, 11, 7, 9, 50, 0, 0, time.UTC)
	end := time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)
	f := newFakeReportStore(t, loc, time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC))
	f.curStart = start
	f.goalsCur = []*database.GoalCountStat{
		{EventName: "download", Count: 9, NativeCount: 9},
		{EventName: "signup", Count: 5, NativeCount: 3}, // two of them imported
	}
	n, err := goalConversions(context.Background(), f, site, "signup", start, end)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("signup conversions = %d, want 3 (measured only, the goal's own event)", n)
	}
	if f.calls["goals"] != 1 || !f.curEnds["goals"].Equal(end.Add(-time.Microsecond)) {
		t.Errorf("goals reads %d ending %v, want one ending a microsecond before %v", f.calls["goals"], f.curEnds["goals"], end)
	}
	if n, err := goalConversions(context.Background(), f, site, "purchase", start, end); err != nil || n != 0 {
		t.Errorf("an event with no row: %d %v, want 0", n, err)
	}
	if _, err := goalConversions(context.Background(), f, site, "signup", end, end); err == nil {
		t.Error("an empty window was read")
	}
}
