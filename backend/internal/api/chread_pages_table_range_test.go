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

// The Pages table over DASHBOARD_CH_MAX_RANGE with a filter (chPagesTableRangeEligible,
// pagesTableArmWith). Until 20-11-2026 a filtered range over the cap had no ClickHouse rule, so the
// retired Postgres leaf refused it and the Pages page showed its error card on every filter over
// Last 30 days. No ClickHouse is needed here: the scan estimate is swapped (flGuardHarness) and
// the raw build is the test's own function, so "the build ran" is a call count and never a dial
// error. The wiring through the router and the handler is TestPagesListReadsRouteThroughClickHouse.

// TestPagesTableRangeEligible: the table's range rule. Inside the cap every range is admitted;
// over it a filtered range is admitted as the dashboard's filtered raw build, which needs a scan
// budget and a set without event_name, and an unfiltered one only as per-day state's (off here).
//
// MUTATIONS: drop chOverRangeFilteredEligible (the "over the cap, filtered, budget on" row is
// refused: the bug); drop chDashboardRangeEligible (every "inside the cap" row is refused).
func TestPagesTableRangeEligible(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(745*time.Hour, 0, 0)
	forty := fortyClosedDays(t, "00000000-0000-0000-0000-0000000f1020")
	seven := sevenClosedDays(t, "00000000-0000-0000-0000-0000000f1020")
	withEvent := append(append([]database.DimensionFilter{}, plPagePricing...),
		database.DimensionFilter{Dimension: "event_name", Operator: "is", Values: []string{"signup"}})

	for _, tc := range []struct {
		name       string
		budget     int64
		start, end time.Time
		filters    []database.DimensionFilter
		want       bool
	}{
		{"inside the cap, filtered, budget off", 0, seven.StartDate, seven.EndDate, plPagePricing, true},
		{"inside the cap, unfiltered", 0, seven.StartDate, seven.EndDate, nil, true},
		{"over the cap, filtered, budget on", 10_000_000, forty.StartDate, forty.EndDate, plPagePricing, true},
		{"over the cap, filtered, budget off: the shape is off", 0, forty.StartDate, forty.EndDate, plPagePricing, false},
		{"over the cap, event_name in the set: refused, as the dashboard refuses it", 10_000_000, forty.StartDate, forty.EndDate, withEvent, false},
		{"over the cap, unfiltered, per-day state off: no shape answers it", 10_000_000, forty.StartDate, forty.EndDate, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetDashboardCHFilteredMaxScanRows(tc.budget)
			defer SetDashboardCHFilteredMaxScanRows(0)
			if got := chPagesTableRangeEligible(tc.start, tc.end, tc.filters, seven.Loc); got != tc.want {
				t.Fatalf("chPagesTableRangeEligible = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestPagesTableArmOverTheCap: over DASHBOARD_CH_MAX_RANGE the table's raw build runs only under
// the dashboard's two guards.
//
//   - filtered, the scan guard admits the rows in range: the build runs once;
//   - it refuses them: errFilteredOverBudget, and the build never runs;
//   - the estimate fails: its own error, never an unguarded build;
//   - no scan budget: errSharedBuildOverRange, with no estimate;
//   - the build's own row guard refuses: errFilteredOverBudget over the cap (no answer for the
//     shape), ErrTooManyRows inside it (the 422 a filtered range inside the cap has always had);
//   - no filter, per-day state off: errSharedBuildOverRange, with no estimate and no build.
//
// MUTATIONS: drop the scan guard call (the over-budget case builds); drop
// filteredOverRangeBuildError (the over-the-cap row-guard case stays ErrTooManyRows); apply it
// inside the cap too (that case stops being ErrTooManyRows); drop the budget-off branch (the off
// case calls the estimate); restore the old unconditional over-the-cap refusal (the at-budget case
// is errSharedBuildOverRange: the bug).
func TestPagesTableArmOverTheCap(t *testing.T) {
	site := &database.Site{Timezone: "Asia/Tbilisi"}
	forty := fortyClosedDays(t, "00000000-0000-0000-0000-0000000f1021")
	seven := sevenClosedDays(t, "00000000-0000-0000-0000-0000000f1021")
	tooMany := fmt.Errorf("chdash: estimated 900000 rows in the filter's qualifying sessions exceeds the 750000-row cap (DASHBOARD_CH_MAX_ROWS): %w", chdash.ErrTooManyRows)
	row := &database.PageTableRow{Path: "/pricing", Pageviews: 3}

	run := func(cc *chdash.Client, in database.TodaySinglePassInput, filters []database.DimensionFilter, buildErr error) (builds int, rows []*database.PageTableRow, err error) {
		arm := pagesTableArmWith(chread.NewClient(chread.Config{Client: cc}), site, in.SiteID, in.StartDate, in.EndDate, filters, 500,
			func(_ context.Context, _ *chdash.Client, got database.TodaySinglePassInput, _ time.Time, _ time.Duration, where string, _ []any, limit int) ([]*database.PageTableRow, error) {
				builds++
				if where == "" && len(filters) > 0 {
					t.Errorf("the build was handed no filter for %v", filters)
				}
				if limit != 500 || !got.StartDate.Equal(in.StartDate) || !got.EndDate.Equal(in.EndDate) {
					t.Errorf("the build was handed limit %d over %s..%s, want 500 over %s..%s", limit, got.StartDate, got.EndDate, in.StartDate, in.EndDate)
				}
				if buildErr != nil {
					return nil, buildErr
				}
				return []*database.PageTableRow{row}, nil
			})
		rows, err = arm(context.Background())
		return builds, rows, err
	}

	t.Run("filtered, at the budget: the build runs and answers", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 10_000_000, nil)
		flSetBudget(t, 10_000_000)
		builds, rows, err := run(cc, forty, plPagePricing, nil)
		if err != nil || builds != 1 || estimates.Load() != 1 || len(rows) != 1 || rows[0] != row {
			t.Fatalf("err = %v, builds = %d, estimates = %d, rows = %v; want nil, 1, 1, the build's row", err, builds, estimates.Load(), rows)
		}
	})
	t.Run("filtered, over the budget: refused, the build never runs", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 10_000_001, nil)
		flSetBudget(t, 10_000_000)
		builds, _, err := run(cc, forty, plPagePricing, nil)
		if !errors.Is(err, errFilteredOverBudget) || errors.Is(err, chdash.ErrTooManyRows) || builds != 0 || estimates.Load() != 1 {
			t.Fatalf("err = %v, builds = %d, estimates = %d; want errFilteredOverBudget, 0, 1", err, builds, estimates.Load())
		}
	})
	t.Run("filtered, a failed estimate fails the read, never unguarded", func(t *testing.T) {
		estErr := errors.New("estimate failed")
		cc, _ := flGuardHarness(t, 0, estErr)
		flSetBudget(t, 10_000_000)
		builds, _, err := run(cc, forty, plPagePricing, nil)
		if !errors.Is(err, estErr) || builds != 0 {
			t.Fatalf("err = %v, builds = %d; want the estimate's own error, 0", err, builds)
		}
	})
	t.Run("filtered, budget off: no answer for the shape, no estimate", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 1, nil)
		builds, _, err := run(cc, forty, plPagePricing, nil)
		if !errors.Is(err, errSharedBuildOverRange) || builds != 0 || estimates.Load() != 0 {
			t.Fatalf("err = %v, builds = %d, estimates = %d; want errSharedBuildOverRange, 0, 0", err, builds, estimates.Load())
		}
	})
	t.Run("filtered, over the cap: the build's row guard is no answer for the shape", func(t *testing.T) {
		cc, _ := flGuardHarness(t, 1, nil)
		flSetBudget(t, 10_000_000)
		builds, _, err := run(cc, forty, plPagePricing, tooMany)
		if !errors.Is(err, errFilteredOverBudget) || errors.Is(err, chdash.ErrTooManyRows) || builds != 1 {
			t.Fatalf("err = %v, builds = %d; want errFilteredOverBudget and not ErrTooManyRows, 1", err, builds)
		}
	})
	t.Run("filtered, inside the cap: no estimate, and the row guard stays a 422", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 1<<40, nil)
		flSetBudget(t, 10_000_000)
		builds, _, err := run(cc, seven, plPagePricing, tooMany)
		if !errors.Is(err, chdash.ErrTooManyRows) || errors.Is(err, errFilteredOverBudget) || builds != 1 || estimates.Load() != 0 {
			t.Fatalf("err = %v, builds = %d, estimates = %d; want ErrTooManyRows, 1, 0", err, builds, estimates.Load())
		}
	})
	t.Run("no filter, over the cap, per-day state off: never a raw build", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 1, nil)
		flSetBudget(t, 10_000_000)
		builds, _, err := run(cc, forty, nil, nil)
		if !errors.Is(err, errSharedBuildOverRange) || builds != 0 || estimates.Load() != 0 {
			t.Fatalf("err = %v, builds = %d, estimates = %d; want errSharedBuildOverRange, 0, 0", err, builds, estimates.Load())
		}
	})
}
