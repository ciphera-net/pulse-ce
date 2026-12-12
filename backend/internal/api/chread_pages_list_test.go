package api

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The Pages list's hours and scroll reads over DASHBOARD_CH_MAX_RANGE (chPagesListArm,
// chPageScrollRangeEligible). No ClickHouse is needed: the scan estimate is swapped
// (flGuardHarness) and the read is the test's own function, so "the read ran" is a call count
// and never a dial error. The wiring through the router is chread_pages_list_e2e_test.go.

var plPagePricing = []database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/pricing"}}}

// TestPageScrollRangeEligible: the scroll read's range rule. Inside the cap it is always
// admitted; over it only as the filtered shape the raw build may try, which needs a scan budget
// and a filter set without event_name.
//
// MUTATIONS: drop chOverRangeFilteredEligible (the "over the cap, budget on" row is refused: a
// page's scroll depth has no answer on any range over 31 days); drop chDashboardRangeEligible
// (both "inside the cap" rows are refused).
func TestPageScrollRangeEligible(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(745*time.Hour, 0, 0)
	forty := fortyClosedDays(t, "00000000-0000-0000-0000-0000000f1010")
	seven := sevenClosedDays(t, "00000000-0000-0000-0000-0000000f1010")
	withEvent := append(append([]database.DimensionFilter{}, plPagePricing...),
		database.DimensionFilter{Dimension: "event_name", Operator: "is", Values: []string{"signup"}})

	for _, tc := range []struct {
		name       string
		budget     int64
		start, end time.Time
		filters    []database.DimensionFilter
		want       bool
	}{
		{"inside the cap, budget off", 0, seven.StartDate, seven.EndDate, plPagePricing, true},
		{"inside the cap, budget on", 10_000_000, seven.StartDate, seven.EndDate, plPagePricing, true},
		{"over the cap, budget on", 10_000_000, forty.StartDate, forty.EndDate, plPagePricing, true},
		{"over the cap, budget off: the shape is off", 0, forty.StartDate, forty.EndDate, plPagePricing, false},
		{"over the cap, event_name in the set: refused, as the dashboard refuses it", 10_000_000, forty.StartDate, forty.EndDate, withEvent, false},
		{"over the cap, no filter: per-day state's shape, never this read's", 10_000_000, forty.StartDate, forty.EndDate, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetDashboardCHFilteredMaxScanRows(tc.budget)
			defer SetDashboardCHFilteredMaxScanRows(0)
			if got := chPageScrollRangeEligible(tc.start, tc.end, tc.filters); got != tc.want {
				t.Fatalf("chPageScrollRangeEligible = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestPagesListArmOverTheCap: over DASHBOARD_CH_MAX_RANGE the scroll read runs only under the
// dashboard's two guards, and the hours read never runs.
//
//   - the scan guard admits the rows in range: the read runs once;
//   - it refuses them: errFilteredOverBudget, and the read never runs;
//   - the estimate fails: its own error, never an unguarded read;
//   - no scan budget: errSharedBuildOverRange, with no estimate;
//   - the read's own row guard refuses: errFilteredOverBudget over the cap (no answer for the
//     shape), ErrTooManyRows inside it (the 422 a filtered range inside the cap has always had);
//   - the hours read, or a read with no filter: errSharedBuildOverRange, with no estimate.
//
// MUTATIONS: drop the scan guard call (the over-budget case runs the read); drop the
// overRangeFiltered check (the hours case pays an estimate and runs); drop
// filteredOverRangeBuildError (the over-the-cap row-guard case stays ErrTooManyRows); apply it
// inside the cap too (that case stops being ErrTooManyRows); drop the budget-off branch (the off
// case calls the estimate).
func TestPagesListArmOverTheCap(t *testing.T) {
	site := &database.Site{Timezone: "Asia/Tbilisi"}
	forty := fortyClosedDays(t, "00000000-0000-0000-0000-0000000f1011")
	seven := sevenClosedDays(t, "00000000-0000-0000-0000-0000000f1011")
	tooMany := fmt.Errorf("chdash: estimated 900000 rows in the filter's qualifying sessions exceeds the 750000-row cap (DASHBOARD_CH_MAX_ROWS): %w", chdash.ErrTooManyRows)

	run := func(cc *chdash.Client, in database.TodaySinglePassInput, filters []database.DimensionFilter, overRangeFiltered bool, readErr error) (reads int, err error) {
		arm := chPagesListArm(chread.NewClient(chread.Config{Client: cc}), site, in.SiteID, in.StartDate, in.EndDate, filters, overRangeFiltered,
			func(context.Context, *chdash.Client, database.TodaySinglePassInput, time.Time, time.Duration, string, []any) (int, error) {
				reads++
				return 1, readErr
			})
		_, err = arm(context.Background())
		return reads, err
	}

	t.Run("scroll, at the budget: the read runs", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 10_000_000, nil)
		flSetBudget(t, 10_000_000)
		reads, err := run(cc, forty, plPagePricing, true, nil)
		if err != nil || reads != 1 || estimates.Load() != 1 {
			t.Fatalf("err = %v, reads = %d, estimates = %d; want nil, 1, 1", err, reads, estimates.Load())
		}
	})
	t.Run("scroll, over the budget: refused, the read never runs", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 10_000_001, nil)
		flSetBudget(t, 10_000_000)
		reads, err := run(cc, forty, plPagePricing, true, nil)
		if !errors.Is(err, errFilteredOverBudget) || errors.Is(err, chdash.ErrTooManyRows) || reads != 0 || estimates.Load() != 1 {
			t.Fatalf("err = %v, reads = %d, estimates = %d; want errFilteredOverBudget, 0, 1", err, reads, estimates.Load())
		}
	})
	t.Run("scroll, a failed estimate fails the read, never unguarded", func(t *testing.T) {
		estErr := errors.New("estimate failed")
		cc, _ := flGuardHarness(t, 0, estErr)
		flSetBudget(t, 10_000_000)
		reads, err := run(cc, forty, plPagePricing, true, nil)
		if !errors.Is(err, estErr) || reads != 0 {
			t.Fatalf("err = %v, reads = %d; want the estimate's own error, 0", err, reads)
		}
	})
	t.Run("scroll, budget off: no answer for the shape, no estimate", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 1, nil)
		reads, err := run(cc, forty, plPagePricing, true, nil)
		if !errors.Is(err, errSharedBuildOverRange) || reads != 0 || estimates.Load() != 0 {
			t.Fatalf("err = %v, reads = %d, estimates = %d; want errSharedBuildOverRange, 0, 0", err, reads, estimates.Load())
		}
	})
	t.Run("scroll, over the cap: the read's row guard is no answer for the shape", func(t *testing.T) {
		cc, _ := flGuardHarness(t, 1, nil)
		flSetBudget(t, 10_000_000)
		reads, err := run(cc, forty, plPagePricing, true, tooMany)
		if !errors.Is(err, errFilteredOverBudget) || errors.Is(err, chdash.ErrTooManyRows) || reads != 1 {
			t.Fatalf("err = %v, reads = %d; want errFilteredOverBudget and not ErrTooManyRows, 1", err, reads)
		}
	})
	t.Run("scroll, inside the cap: no estimate, and the row guard stays a 422", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 1<<40, nil)
		flSetBudget(t, 10_000_000)
		reads, err := run(cc, seven, plPagePricing, true, tooMany)
		if !errors.Is(err, chdash.ErrTooManyRows) || errors.Is(err, errFilteredOverBudget) || reads != 1 || estimates.Load() != 0 {
			t.Fatalf("err = %v, reads = %d, estimates = %d; want ErrTooManyRows, 1, 0", err, reads, estimates.Load())
		}
	})
	t.Run("hours, over the cap: never runs, whatever the budget", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 1, nil)
		flSetBudget(t, 10_000_000)
		reads, err := run(cc, forty, plPagePricing, false, nil)
		if !errors.Is(err, errSharedBuildOverRange) || reads != 0 || estimates.Load() != 0 {
			t.Fatalf("err = %v, reads = %d, estimates = %d; want errSharedBuildOverRange, 0, 0", err, reads, estimates.Load())
		}
	})
	t.Run("no filter, over the cap: per-day state's shape, never a raw read", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 1, nil)
		flSetBudget(t, 10_000_000)
		reads, err := run(cc, forty, nil, true, nil)
		if !errors.Is(err, errSharedBuildOverRange) || reads != 0 || estimates.Load() != 0 {
			t.Fatalf("err = %v, reads = %d, estimates = %d; want errSharedBuildOverRange, 0, 0", err, reads, estimates.Load())
		}
	})
	t.Run("hours, inside the cap: runs, with no estimate", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 1<<40, nil)
		reads, err := run(cc, seven, nil, false, nil)
		if err != nil || reads != 1 || estimates.Load() != 0 {
			t.Fatalf("err = %v, reads = %d, estimates = %d; want nil, 1, 0", err, reads, estimates.Load())
		}
	})
}
