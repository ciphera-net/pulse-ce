package daystatebuilder

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// TestBuiltBeforeClose pins the builder's half of the Visitors state contract
// (an internal note §3.2): a generation built before its
// day ended carries no ds_visit rows, so a CLOSED day whose current build predates its end must be
// rebuilt. The boundary is inclusive the way the reader's is (chdash.VisitorStatePin serves a day
// whose built_at is AT or after its end).
func TestBuiltBeforeClose(t *testing.T) {
	dayEnd := time.Date(2026, 10, 9, 22, 0, 0, 0, time.UTC) // Brussels midnight, summer time
	for _, tc := range []struct {
		name string
		meta MetaSnapshot
		want bool
	}{
		{"built a second before the day ended", MetaSnapshot{Exists: true, BuiltAt: dayEnd.Add(-time.Second)}, true},
		{"built exactly at the day's end", MetaSnapshot{Exists: true, BuiltAt: dayEnd}, false},
		{"built after the day ended", MetaSnapshot{Exists: true, BuiltAt: dayEnd.Add(time.Minute)}, false},
		{"never built (no_meta's case, not this one)", MetaSnapshot{}, false},
	} {
		if got := BuiltBeforeClose(tc.meta, dayEnd); got != tc.want {
			t.Errorf("%s: BuiltBeforeClose = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestBuildPlan_RebuildsAClosedDayBuiltWhileOpen: yesterday's only build ran at 23:59:40 local,
// while it was still the open day, and nothing has touched it since (no marker, tz and DefHash
// current) — IsStale alone calls it fresh. The plan must still rebuild it, once, with reason
// built_open; the day before, built after its own end, stays untouched.
//
// Mutation: drop the BuiltBeforeClose rule from BuildPlan — the plan comes back nil.
func TestBuildPlan_RebuildsAClosedDayBuiltWhileOpen(t *testing.T) {
	loc := mustLoc(t, "Europe/Brussels")
	now := time.Date(2026, 10, 10, 0, 5, 0, 0, loc)
	yesterday := time.Date(2026, 10, 9, 0, 0, 0, 0, loc)
	sites := []SiteSchedulingInput{{SiteID: "site-a", TZ: "Europe/Brussels"}}

	statusFn := func(ctx context.Context, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]DayStatus, error) {
		out := make([]DayStatus, len(days))
		for i, d := range days {
			builtAt := d.AddDate(0, 0, 1).Add(10 * time.Minute) // after its own end
			if d.Equal(yesterday) {
				builtAt = d.AddDate(0, 0, 1).Add(-20 * time.Second) // 23:59:40, still open
			}
			out[i] = DayStatus{Day: d, Settling: true, Meta: MetaSnapshot{Exists: true, BuiltLSN: 10,
				TZ: "Europe/Brussels", DefHash: daystate.DefHash(), BuiltAt: builtAt}}
		}
		return out, nil
	}
	plan, err := BuildPlan(context.Background(), Deps{
		Sites: sites, Now: func() time.Time { return now }, OpenDayEnabled: false,
		Params:      SchedulingParams{RecentClosedDays: 5, BackfillDays: 10},
		StatusFn:    statusFn,
		EstimateFn:  func(ctx context.Context, siteID string, s, e time.Time) (uint64, error) { return 100, nil },
		WatermarkFn: func(ctx context.Context) (uint64, time.Time, error) { return 11, now, nil },
	})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if plan == nil {
		t.Fatal("no plan: a closed day built while it was open must be rebuilt (it carries no ds_visit rows)")
	}
	if plan.Tier != TierYesterday || plan.Reasons["2026-10-09"] != StaleReasonBuiltOpen {
		t.Fatalf("tier %s, reason %q; want yesterday, %q", plan.Tier, plan.Reasons["2026-10-09"], StaleReasonBuiltOpen)
	}
	if len(plan.Chunks) != 1 || len(plan.Chunks[0].Days) != 1 || !plan.Chunks[0].Days[0].Equal(yesterday) {
		t.Fatalf("chunks %+v; want one chunk holding only 2026-10-09", plan.Chunks)
	}
}
