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

// The standalone UTM breakdown over DASHBOARD_CH_MAX_RANGE (chUTMRangeEligible, utmDimensionArmWith). Until 20-11-2026 a
// range over the cap had no ClickHouse rule, so the retired Postgres leaf refused it and every campaign breakdown over
// 31 days failed for connected assistants, the public API and the export. No ClickHouse is needed here: the scan
// estimate is swapped (flGuardHarness) and the raw build is the test's own function, so "the build ran" is a call
// count and never a dial error. The statement itself is range-agnostic and proven equal to the Postgres leaf by
// internal/database's TestCHUTMDimensionEquivalence.

// TestUTMRangeEligible: the breakdown's range rule. Inside the cap every range is admitted; over it every range,
// filtered or not, once the scan budget is configured, because no per-day state answers this statement.
//
// MUTATIONS: drop the budget arm (both "over the cap, budget on" rows are refused: the bug); drop
// chDashboardRangeEligible (the "inside the cap" rows are refused); admit over the cap unconditionally (the "budget
// off" row is admitted).
func TestUTMRangeEligible(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(745*time.Hour, 0, 0)
	forty := fortyClosedDays(t, "00000000-0000-0000-0000-0000000f1030")
	seven := sevenClosedDays(t, "00000000-0000-0000-0000-0000000f1030")

	for _, tc := range []struct {
		name       string
		budget     int64
		start, end time.Time
		want       bool
	}{
		{"inside the cap, budget off", 0, seven.StartDate, seven.EndDate, true},
		{"inside the cap, budget on", 10_000_000, seven.StartDate, seven.EndDate, true},
		{"over the cap, budget on: the raw statement under the guards", 10_000_000, forty.StartDate, forty.EndDate, true},
		{"over the cap, budget off: the shape is off", 0, forty.StartDate, forty.EndDate, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetDashboardCHFilteredMaxScanRows(tc.budget)
			defer SetDashboardCHFilteredMaxScanRows(0)
			if got := chUTMRangeEligible(tc.start, tc.end); got != tc.want {
				t.Fatalf("chUTMRangeEligible = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestUTMDimensionArmOverTheCap: over DASHBOARD_CH_MAX_RANGE the breakdown's raw build runs only under the dashboard's
// two guards, filtered or not.
//
//   - unfiltered, the scan guard admits the rows in range: the build runs once, with the range and the limit asked;
//   - it refuses them: errFilteredOverBudget, and the build never runs;
//   - the estimate fails: its own error, never an unguarded build;
//   - each event condition is one more full read of the range: two conditions spend the budget three times;
//   - a filter is handed to the build;
//   - the build's own row guard refuses: errFilteredOverBudget over the cap, ErrTooManyRows inside it (the 422 a
//     range inside the cap has always had), and inside the cap no estimate is made.
//
// MUTATIONS: drop the scan guard call (the over-budget case builds); count one read whatever the event conditions
// (the two-condition case builds); drop filteredOverRangeBuildError (the over-the-cap row-guard case stays
// ErrTooManyRows); apply it inside the cap too (that case stops being ErrTooManyRows).
func TestUTMDimensionArmOverTheCap(t *testing.T) {
	site := &database.Site{Timezone: "Asia/Tbilisi"}
	forty := fortyClosedDays(t, "00000000-0000-0000-0000-0000000f1031")
	seven := sevenClosedDays(t, "00000000-0000-0000-0000-0000000f1031")
	tooMany := fmt.Errorf("chdash: estimated 1250000 rows in range exceeds the 750000-row cap (DASHBOARD_CH_MAX_ROWS): %w", chdash.ErrTooManyRows)
	row := &database.UTMStat{Value: "linkedin", Visitors: 43, Pageviews: 65}
	signup := []database.EventCondition{{Match: database.EventMatchIs, Events: []string{"signup"}}, {Match: database.EventMatchIs, Events: []string{"trial"}}}

	run := func(cc *chdash.Client, in database.TodaySinglePassInput, pf database.PageFilters, buildErr error) (builds int, rows []*database.UTMStat, err error) {
		arm := utmDimensionArmWith(chread.NewClient(chread.Config{Client: cc}), site, in.SiteID, "utm_source", in.StartDate, in.EndDate, pf, 20,
			func(_ context.Context, _ *chdash.Client, got database.TodaySinglePassInput, dimension string, _ time.Time, _ time.Duration, where string, _ []any, events []database.EventCondition, limit int) ([]*database.UTMStat, error) {
				builds++
				if where == "" && len(pf.Dimensions) > 0 {
					t.Errorf("the build was handed no filter for %v", pf.Dimensions)
				}
				if len(events) != len(pf.Events) {
					t.Errorf("the build was handed %d event conditions, want %d", len(events), len(pf.Events))
				}
				if dimension != "utm_source" || limit != 20 || !got.StartDate.Equal(in.StartDate) || !got.EndDate.Equal(in.EndDate) {
					t.Errorf("the build was handed %s, limit %d over %s..%s; want utm_source, 20 over %s..%s", dimension, limit, got.StartDate, got.EndDate, in.StartDate, in.EndDate)
				}
				if buildErr != nil {
					return nil, buildErr
				}
				return []*database.UTMStat{row}, nil
			})
		rows, err = arm(context.Background())
		return builds, rows, err
	}

	t.Run("unfiltered, at the budget: the build runs and answers", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 10_000_000, nil)
		flSetBudget(t, 10_000_000)
		builds, rows, err := run(cc, forty, database.PageFilters{}, nil)
		if err != nil || builds != 1 || estimates.Load() != 1 || len(rows) != 1 || rows[0] != row {
			t.Fatalf("err = %v, builds = %d, estimates = %d, rows = %v; want nil, 1, 1, the build's row", err, builds, estimates.Load(), rows)
		}
	})
	t.Run("unfiltered, over the budget: refused, the build never runs", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 10_000_001, nil)
		flSetBudget(t, 10_000_000)
		builds, _, err := run(cc, forty, database.PageFilters{}, nil)
		if !errors.Is(err, errFilteredOverBudget) || errors.Is(err, chdash.ErrTooManyRows) || builds != 0 || estimates.Load() != 1 {
			t.Fatalf("err = %v, builds = %d, estimates = %d; want errFilteredOverBudget, 0, 1", err, builds, estimates.Load())
		}
	})
	t.Run("a failed estimate fails the read, never unguarded", func(t *testing.T) {
		estErr := errors.New("estimate failed")
		cc, _ := flGuardHarness(t, 0, estErr)
		flSetBudget(t, 10_000_000)
		builds, _, err := run(cc, forty, database.PageFilters{}, nil)
		if !errors.Is(err, estErr) || builds != 0 {
			t.Fatalf("err = %v, builds = %d; want the estimate's own error, 0", err, builds)
		}
	})
	t.Run("two event conditions read the range three times", func(t *testing.T) {
		pf := database.PageFilters{Events: signup}
		cc, _ := flGuardHarness(t, 4_000_000, nil)
		flSetBudget(t, 10_000_000)
		builds, _, err := run(cc, forty, pf, nil)
		if !errors.Is(err, errFilteredOverBudget) || builds != 0 {
			t.Fatalf("4,000,000 versions read 3 times against 10,000,000: err = %v, builds = %d; want errFilteredOverBudget, 0", err, builds)
		}
		cc, _ = flGuardHarness(t, 3_000_000, nil)
		builds, _, err = run(cc, forty, pf, nil)
		if err != nil || builds != 1 {
			t.Fatalf("3,000,000 versions read 3 times against 10,000,000: err = %v, builds = %d; want nil, 1", err, builds)
		}
	})
	t.Run("filtered, at the budget: the filter reaches the build", func(t *testing.T) {
		cc, _ := flGuardHarness(t, 1_000, nil)
		flSetBudget(t, 10_000_000)
		builds, _, err := run(cc, forty, database.PageFilters{Dimensions: plPagePricing}, nil)
		if err != nil || builds != 1 {
			t.Fatalf("err = %v, builds = %d; want nil, 1", err, builds)
		}
	})
	t.Run("over the cap: the build's row guard is no answer for the shape", func(t *testing.T) {
		cc, _ := flGuardHarness(t, 1, nil)
		flSetBudget(t, 10_000_000)
		builds, _, err := run(cc, forty, database.PageFilters{}, tooMany)
		if !errors.Is(err, errFilteredOverBudget) || errors.Is(err, chdash.ErrTooManyRows) || builds != 1 {
			t.Fatalf("err = %v, builds = %d; want errFilteredOverBudget and not ErrTooManyRows, 1", err, builds)
		}
	})
	t.Run("inside the cap: no estimate, and the row guard stays a 422", func(t *testing.T) {
		cc, estimates := flGuardHarness(t, 1<<40, nil)
		flSetBudget(t, 10_000_000)
		builds, _, err := run(cc, seven, database.PageFilters{}, tooMany)
		if !errors.Is(err, chdash.ErrTooManyRows) || errors.Is(err, errFilteredOverBudget) || builds != 1 || estimates.Load() != 0 {
			t.Fatalf("err = %v, builds = %d, estimates = %d; want ErrTooManyRows, 1, 0", err, builds, estimates.Load())
		}
	})
}
