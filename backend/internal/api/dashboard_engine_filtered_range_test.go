package api

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// PUL-17 (ruling Q5, Stage 1): filtered ranges over DASHBOARD_CH_MAX_RANGE on the raw build.
// Design: an internal note These tests prove the
// gate and the two guards without ClickHouse: the scan estimate is swapped, the watermark pre-wait
// is a no-op, and the raw build runs against an unreachable ClickHouse, so "the raw build ran" is
// observable as its dial error and "the raw build never ran" as any other answer. The end-to-end
// equivalence against the per-card Postgres oracle is dashboard_filtered_long_range_e2e_test.go.

var flCountryBE = []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}

// flSetBudget installs DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS for one test and restores "off".
func flSetBudget(t *testing.T, n int64) {
	t.Helper()
	SetDashboardCHFilteredMaxScanRows(n)
	t.Cleanup(func() { SetDashboardCHFilteredMaxScanRows(0) })
}

// TestOverRangeFilteredEligible: which reads the Stage 1 gate admits — exactly a filtered range
// over the cap, with the scan budget configured, at an hour or day interval — and that the
// dashboard route's form also requires "clickhouse" mode (shadow mode's comparison calls the build
// directly, without the scan guard).
//
// MUTATIONS: drop the len(filters) check (the unfiltered row is admitted); drop the over-the-cap
// check (the seven-day row is admitted); drop the budget check (the "budget off" row is admitted);
// drop the interval check (week and month are admitted); drop the event_name check (both event_name
// rows are admitted); drop the mode check from the dashboard form (shadow is admitted).
func TestOverRangeFilteredEligible(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(745*time.Hour, 0, 0)
	forty := fortyClosedDays(t, "00000000-0000-0000-0000-0000000f1001")
	seven := sevenClosedDays(t, "00000000-0000-0000-0000-0000000f1001")

	for _, tc := range []struct {
		name       string
		budget     int64
		start, end time.Time
		filters    []database.DimensionFilter
		interval   string
		want       bool
	}{
		{"filtered, over the cap, day", 10_000_000, forty.StartDate, forty.EndDate, flCountryBE, "day", true},
		{"filtered, over the cap, hour", 10_000_000, forty.StartDate, forty.EndDate, flCountryBE, "hour", true},
		{"unfiltered over the cap: per-day state's shape, not this one", 10_000_000, forty.StartDate, forty.EndDate, nil, "day", false},
		{"inside the cap: the ordinary gate decides", 10_000_000, seven.StartDate, seven.EndDate, flCountryBE, "day", false},
		{"budget off", 0, forty.StartDate, forty.EndDate, flCountryBE, "day", false},
		{"week: the raw statement has no week series", 10_000_000, forty.StartDate, forty.EndDate, flCountryBE, "week", false},
		{"month", 10_000_000, forty.StartDate, forty.EndDate, flCountryBE, "month", false},
		{"minute", 10_000_000, forty.StartDate, forty.EndDate, flCountryBE, "minute", false},
		{"event_name: refused over the cap (the stripped half would be an unfiltered over-range build)", 10_000_000, forty.StartDate, forty.EndDate,
			[]database.DimensionFilter{{Dimension: "event_name", Operator: "is", Values: []string{"signup"}}}, "day", false},
		{"event_name beside another filter", 10_000_000, forty.StartDate, forty.EndDate,
			append(append([]database.DimensionFilter{}, flCountryBE...), database.DimensionFilter{Dimension: "event_name", Operator: "is_not", Values: []string{"signup"}}), "day", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetDashboardCHFilteredMaxScanRows(tc.budget)
			defer SetDashboardCHFilteredMaxScanRows(0)
			if got := chOverRangeFilteredEligible(tc.start, tc.end, database.PageFilters{Dimensions: tc.filters}, tc.interval); got != tc.want {
				t.Fatalf("chOverRangeFilteredEligible = %v, want %v", got, tc.want)
			}
			for _, mode := range []string{"clickhouse", "shadow", "postgres", ""} {
				want := tc.want && mode == "clickhouse"
				if got := chDashboardFilteredOverRangeEligible(DashboardEngineConfig{Mode: mode}, tc.start, tc.end, database.PageFilters{Dimensions: tc.filters}, tc.interval); got != want {
					t.Fatalf("mode %q: chDashboardFilteredOverRangeEligible = %v, want %v", mode, got, want)
				}
			}
		})
	}
}

// TestChStatsEligibleAdmitsFilteredOverRange: the stats surface (and so the public API, MCP, export
// and report consumers that share its gate) admits a filtered range over the cap only with the
// budget on, never with imported history in range.
//
// MUTATION: drop chOverRangeFilteredEligible from chStatsEligible (the budget-on case is refused).
func TestChStatsEligibleAdmitsFilteredOverRange(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(745*time.Hour, 0, 0)
	cfg := DashboardEngineConfig{Mode: "clickhouse", Client: newUnreachableCHClient(t)}
	forty := fortyClosedDays(t, "00000000-0000-0000-0000-0000000f1002")

	if chStatsEligible(cfg, forty.SiteID, forty.StartDate, forty.EndDate, database.PageFilters{Dimensions: flCountryBE}, nil, forty.Loc) {
		t.Fatal("budget off: a filtered range over the cap is admitted")
	}
	flSetBudget(t, 10_000_000)
	if !chStatsEligible(cfg, forty.SiteID, forty.StartDate, forty.EndDate, database.PageFilters{Dimensions: flCountryBE}, nil, forty.Loc) {
		t.Fatal("budget on: a filtered range over the cap is refused")
	}
	imported := chStatsImportScopeCovering(forty.StartDate.Format("2006-01-02"), forty.EndDate.Format("2006-01-02"))
	if chStatsEligible(cfg, forty.SiteID, forty.StartDate, forty.EndDate, database.PageFilters{Dimensions: flCountryBE}, imported, forty.Loc) {
		t.Fatal("imported history in range is admitted")
	}
}

// flGuardHarness installs a 745 h cap, an unreachable ClickHouse, a no-op watermark pre-wait and a
// stubbed scan estimate answering rows (or estErr), and returns the estimate's call counter.
func flGuardHarness(t *testing.T, rows int64, estErr error) (*chdash.Client, *atomic.Int32) {
	t.Helper()
	cergResetLiveGate()
	t.Cleanup(cergResetLiveGate)
	SetDashboardCHGateConfig(745*time.Hour, 2, time.Second)
	prevDS := daystateEngineConfig()
	SetDaystateEngineConfig(DaystateEngineConfig{})
	t.Cleanup(func() { SetDaystateEngineConfig(prevDS) })

	origWait := dashboardCHPreWait
	dashboardCHPreWait = func(context.Context, *chdash.Client, time.Time, time.Duration) error { return nil }
	t.Cleanup(func() { dashboardCHPreWait = origWait })

	calls := &atomic.Int32{}
	orig := filteredOverRangeRowCount
	filteredOverRangeRowCount = func(context.Context, *chdash.Client, string, time.Time, time.Time) (int64, error) {
		calls.Add(1)
		return rows, estErr
	}
	t.Cleanup(func() { filteredOverRangeRowCount = orig })
	return newUnreachableCHClient(t), calls
}

func flShared(cc *chdash.Client, in database.TodaySinglePassInput, filters []database.DimensionFilter) error {
	var filter *CompiledDashboardFilter
	if len(filters) > 0 {
		compiled, ok := compileDashboardFilter(filters, false)
		if !ok {
			return errors.New("filter does not compile")
		}
		filter = &compiled
	}
	_, err := sharedBuildOrDirect(context.Background(), DashboardEngineConfig{}, cc, in.SiteID, in, time.Now(), time.Second, filter, database.PageFilters{Dimensions: filters}, false, sharedBuildDaystateFirst)
	return err
}

// flIsBudgetOrRange reports whether err is one of the two "no answer for this shape" refusals, i.e.
// the raw build never ran.
func flIsBudgetOrRange(err error) bool {
	return errors.Is(err, errFilteredOverBudget) || errors.Is(err, errSharedBuildOverRange)
}

// TestSharedBuildFilteredOverRangeScanGuard: inside sharedBuildOrDirect's build, a filtered build
// over the cap runs the raw build only when the rows in range fit DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS,
// refuses with errFilteredOverBudget (never the raw build) when they do not, fails with the
// estimate's own error when the estimate fails (never unguarded), and is errSharedBuildOverRange
// with the budget off. A build inside the cap never pays the estimate.
//
// MUTATIONS: drop the scan guard call (the over-budget case runs the raw build: a dial error);
// compare with >= instead of > (the at-budget case is refused); proceed on an estimate error (the
// raw build runs: a dial error instead of the estimate's error); drop the budget-off branch at the
// top of the closure (the off case calls the estimate); run the guard for every filtered build
// (the inside-the-cap case calls the estimate).
func TestSharedBuildFilteredOverRangeScanGuard(t *testing.T) {
	forty := fortyClosedDays(t, "00000000-0000-0000-0000-0000000f1003")
	seven := sevenClosedDays(t, "00000000-0000-0000-0000-0000000f1003")

	t.Run("over the budget: refused, the raw build never runs", func(t *testing.T) {
		cc, calls := flGuardHarness(t, 10_000_001, nil)
		flSetBudget(t, 10_000_000)
		err := flShared(cc, forty, flCountryBE)
		if !errors.Is(err, errFilteredOverBudget) || errors.Is(err, chdash.ErrTooManyRows) {
			t.Fatalf("err = %v, want errFilteredOverBudget (and never ErrTooManyRows, which is a 422)", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("scan estimates = %d, want 1", calls.Load())
		}
	})
	t.Run("at the budget: the raw build runs", func(t *testing.T) {
		cc, calls := flGuardHarness(t, 10_000_000, nil)
		flSetBudget(t, 10_000_000)
		err := flShared(cc, forty, flCountryBE)
		if err == nil || flIsBudgetOrRange(err) {
			t.Fatalf("err = %v, want the raw build's own (dial) error", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("scan estimates = %d, want 1", calls.Load())
		}
	})
	t.Run("a failed estimate fails the build, never unguarded", func(t *testing.T) {
		estErr := errors.New("estimate failed")
		cc, _ := flGuardHarness(t, 0, estErr)
		flSetBudget(t, 10_000_000)
		if err := flShared(cc, forty, flCountryBE); !errors.Is(err, estErr) {
			t.Fatalf("err = %v, want the estimate's own error", err)
		}
	})
	t.Run("budget off: no answer for the shape, no estimate", func(t *testing.T) {
		cc, calls := flGuardHarness(t, 1, nil)
		if err := flShared(cc, forty, flCountryBE); !errors.Is(err, errSharedBuildOverRange) {
			t.Fatalf("err = %v, want errSharedBuildOverRange", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("scan estimates = %d, want 0", calls.Load())
		}
	})
	t.Run("inside the cap: no estimate, the raw build runs", func(t *testing.T) {
		cc, calls := flGuardHarness(t, 1<<40, nil)
		flSetBudget(t, 10_000_000)
		if err := flShared(cc, seven, flCountryBE); err == nil || flIsBudgetOrRange(err) {
			t.Fatalf("err = %v, want the raw build's own (dial) error", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("scan estimates = %d, want 0", calls.Load())
		}
	})
	t.Run("unfiltered over the cap: per-day state or nothing, unchanged", func(t *testing.T) {
		cc, calls := flGuardHarness(t, 1, nil)
		flSetBudget(t, 10_000_000)
		if err := flShared(cc, forty, nil); !errors.Is(err, errSharedBuildOverRange) {
			t.Fatalf("err = %v, want errSharedBuildOverRange", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("scan estimates = %d, want 0", calls.Load())
		}
	})
}

// TestFilteredOverRangeBuildError: the over-range build's own row-guard refusal becomes
// errFilteredOverBudget and stops being ErrTooManyRows (which respondAnalyticsReadError answers
// with a 422 and the router classifies as row_guard); every other error passes through unchanged.
//
// MUTATION: return err unchanged (the ErrTooManyRows case stays a row_guard refusal).
func TestFilteredOverRangeBuildError(t *testing.T) {
	tooMany := fmt.Errorf("chdash: estimated 900000 rows in the filter's qualifying sessions exceeds the 750000-row cap (DASHBOARD_CH_MAX_ROWS): %w", chdash.ErrTooManyRows)
	got := filteredOverRangeBuildError(tooMany)
	if !errors.Is(got, errFilteredOverBudget) || errors.Is(got, chdash.ErrTooManyRows) {
		t.Fatalf("row guard refusal mapped to %v, want errFilteredOverBudget and not ErrTooManyRows", got)
	}
	other := errors.New("code: 159, TIMEOUT_EXCEEDED")
	if got := filteredOverRangeBuildError(other); got != other {
		t.Fatalf("a ClickHouse failure mapped to %v, want it unchanged (PUL-16: a failed read)", got)
	}
	if got := filteredOverRangeBuildError(nil); got != nil {
		t.Fatalf("nil mapped to %v", got)
	}
}
