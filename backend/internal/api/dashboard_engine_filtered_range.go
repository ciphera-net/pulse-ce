package api

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PUL-17: filtered ranges over DASHBOARD_CH_MAX_RANGE on the raw build (ruling Q5, Stage 1) ──
//
// Design and measurements: an internal note
// Before this, a filtered range over the cap (production 745h) had no ClickHouse answer: the raw
// build's range gate refused it and per-day state refuses every filter, so the dashboard took the
// 21-query per-card Postgres path (dashboard_per_card) and every card reader of the same view was
// counted ineligible on its own surface. Ruling Q5 (04-10-2026): "selective filters raw; broad
// filters per-day filtered state on demand". This file is the first half.
//
// 🔑 "Selective" is measured on the two quantities that actually bound the raw filtered build, not
// on the filter's share of the traffic. Measured on production 10-10-2026, the largest site's 10
// days of history (6.7 M row versions): a filter keeping 0.19 % of the pageviews and one keeping
// 5.2 % both cost ~10 s, because `pulse.events FINAL` reads every column of every version in range
// BEFORE the filter can apply (setup stage 0 read 3.12 GiB for both). So:
//   - TIME is bounded by the rows in range: chFilteredOverRangeScanGuard, against
//     DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS (default 10,000,000 versions, ~15 s at the measured
//     ~0.7 M versions a second, half of DASHBOARD_CH_TIMEOUT);
//   - MEMORY is bounded by the rows of the filter's qualifying sessions: the filtered row guard
//     GetDashboardCHFiltered already runs (DASHBOARD_CH_MAX_ROWS, 750,000 in production).
// A request either guard refuses is errFilteredOverBudget: no ClickHouse answer for this shape yet,
// so the Postgres per-card path (the dashboard) or leaf (a card read) answers it, counted, exactly as
// before this file existed. Whether the largest sites' filtered long ranges become a background
// build, a refusal or something else is the open question in the design doc's §4.3.

// dashboardCHFilteredMaxScanRows is DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS (config.Config.
// DashboardCHFilteredMaxScanRows), installed once at boot. Zero, the value every test that never
// calls the setter sees, turns this whole file off: a filtered range over the cap keeps the
// per-card path, byte for byte the behaviour before it.
var dashboardCHFilteredMaxScanRows atomic.Int64

// SetDashboardCHFilteredMaxScanRows installs the scan budget; n <= 0 turns the shape off.
func SetDashboardCHFilteredMaxScanRows(n int64) {
	if n < 0 {
		n = 0
	}
	dashboardCHFilteredMaxScanRows.Store(n)
}

// errFilteredOverBudget is a filtered build over DASHBOARD_CH_MAX_RANGE that one of the two guards
// refused. Not a failure: ClickHouse has no answer for this shape yet (Stage 2, the design doc's
// §4.3), so routeRead runs the Postgres leaf for it (database.chreadErrorClass matches this text as
// "filtered_over_budget", the same treatment errSharedBuildOverRange gets as "daystate_ineligible")
// and buildDashboardOnce takes the counted per-card path. Its text must never contain chdash.
// ErrTooManyRows' own ("estimated row count exceeds"), which the classifier checks first and which
// respondAnalyticsReadError answers with a 422: a filtered range ≤ 31 days keeps that 422, a longer
// one keeps the Postgres answer it had.
var errFilteredOverBudget = errors.New("filtered build: a range over DASHBOARD_CH_MAX_RANGE is over the raw build's budget")

// chOverRangeFilteredEligible admits a FILTERED read whose range is over DASHBOARD_CH_MAX_RANGE to
// the raw filtered build, the twin of chOverRangeDaystateEligible (which admits the unfiltered
// ones to per-day state): a filter set, the scan budget configured, and an hour or day interval —
// the raw statement's only series grains, so a filtered "All time" past a year (week or month)
// stays on the per-card path. A range inside the cap returns false: the caller's ordinary range
// gate decides it. Every caller checks the rest itself, before or beside this: the engine on and
// the site allowed, the filter compiling, no imported history in range. The guards that decide
// whether the build may actually run need ClickHouse and run inside the build
// (chFilteredOverRangeScanGuard, then GetDashboardCHFiltered's own row guard).
//
// 🔴 A filter set naming event_name is refused here, and stays refused. The Postgres per-card path
// strips event_name from every pageview card (database.StripEventNameFilter) and applies it to
// goals and campaigns only; the raw statement splices the whole filter into its one row source, so
// a single raw build with event_name empties every pageview card (measured on this lane's fixture,
// 10-10-2026: 8 pageviews from Postgres, 0 from ClickHouse, over 31 days AND over 7 days). Inside
// the cap that is fixed by running two builds and merging them (sharedBuildForFilters,
// dashboard_engine_event_name.go; plan §10). Over the cap the stripped half of an event_name-only
// request is an UNFILTERED over-range build, which only per-day state may answer (the raw build is
// refused there, errSharedBuildOverRange), so such a range keeps the exact per-card path.
func chOverRangeFilteredEligible(start, end time.Time, pf database.PageFilters, interval string) bool {
	if pf.Empty() || chStatsRangeEligible(start, end) {
		return false
	}
	if len(database.StripEventNameFilter(pf.Dimensions)) != len(pf.Dimensions) {
		return false
	}
	if dashboardCHFilteredMaxScanRows.Load() <= 0 {
		return false
	}
	return interval == "hour" || interval == "day"
}

// chDashboardFilteredOverRangeEligible is the dashboard route's form of chOverRangeFilteredEligible:
// "clickhouse" mode only. Shadow mode compares through shadowCompareDashboardEngine, which calls
// GetDashboardCHFiltered directly and so would run the build without the scan guard; the card
// readers' shadow arms go through sharedBuildOrDirect and keep it.
func chDashboardFilteredOverRangeEligible(cfg DashboardEngineConfig, start, end time.Time, pf database.PageFilters, interval string) bool {
	return cfg.Mode == "clickhouse" && chOverRangeFilteredEligible(start, end, pf, interval)
}

// filteredOverRangeRowCount is the scan guard's estimate, chdash.Client.RangeRowCount, swappable
// only by a test in this package so the guard can be proven without a live ClickHouse.
var filteredOverRangeRowCount = func(ctx context.Context, cc *chdash.Client, siteID string, start, end time.Time) (int64, error) {
	return cc.RangeRowCount(ctx, siteID, start, end)
}

// chFilteredOverRangeScanGuard refuses a filtered build over DASHBOARD_CH_MAX_RANGE whose range
// holds more row versions than DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS, before the build acquires its
// pinned connection or runs a setup stage. The estimate is the raw build's own unfiltered row
// count (no FINAL, an upper bound on what setup stage 0 reads), 11-12 ms on the largest site's
// 6.7 M versions. A failed estimate fails the build with its own error, classified as any other
// ClickHouse error: it never proceeds unguarded, because a skipped guard on a large site is a
// 30 s timeout holding a live slot. A budget of zero or less refuses everything (the shape is off
// and the gates never admit it; reaching here then is a bug, and refusing is the safe answer).
//
// reads is how many full reads of the range the build makes: 1, plus one per event condition (each
// is a subquery over every row of the site in range; measured 15-11-2026, design
// 15-11-2026-event-and-outbound-link-filter-design.md §9). The budget is spent on reads × versions.
func chFilteredOverRangeScanGuard(ctx context.Context, cc *chdash.Client, siteID string, start, end time.Time, reads int) error {
	budget := dashboardCHFilteredMaxScanRows.Load()
	if budget <= 0 {
		return fmt.Errorf("%w (DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS is off)", errFilteredOverBudget)
	}
	rows, err := filteredOverRangeRowCount(ctx, cc, siteID, start, end)
	if err != nil {
		return err
	}
	if reads < 1 {
		reads = 1
	}
	if rows*int64(reads) > budget {
		return fmt.Errorf("%w (%d row versions in range read %d times, scan budget %d)", errFilteredOverBudget, rows, reads, budget)
	}
	return nil
}

// filteredOverRangeBuildError maps a filtered over-range build's own row-guard refusal onto
// errFilteredOverBudget. Every other error is returned unchanged: a ClickHouse failure is a failed
// read (PUL-16), never a reason to serve Postgres.
func filteredOverRangeBuildError(err error) error {
	if errors.Is(err, chdash.ErrTooManyRows) {
		return fmt.Errorf("%w (the filter's qualifying sessions are over DASHBOARD_CH_MAX_ROWS)", errFilteredOverBudget)
	}
	return err
}
