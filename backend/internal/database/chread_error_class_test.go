package database

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// The shadow ch_error log carries chreadErrorClass's fixed vocabulary, never the error text.
// The two sentinel texts are chdash's own (internal/analytics/chdash/client.go
// ErrTooManyRows, ErrWatermarkStale), copied here so a rewording there fails this test.
func TestCHReadErrorClass(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{nil, "none"},
		{context.DeadlineExceeded, "timeout"},
		{fmt.Errorf("wrapped: %w", context.DeadlineExceeded), "timeout"},
		{context.Canceled, "canceled"},
		{errors.New("chdash: estimated row count exceeds DASHBOARD_CH_MAX_ROWS"), "row_guard"},
		{fmt.Errorf("x: %w", errors.New("chdash: cdc watermark has not reached the request snapshot")), "watermark_stale"},
		{errors.New("code: 241, message: Memory limit (for query) exceeded: MEMORY_LIMIT_EXCEEDED"), "memory_limit"},
		// code 241's TOTAL/server-wide OOM (the OvercommitTracker) — never carries the uppercase
		// MEMORY_LIMIT_EXCEEDED constant the per-query case above does, matched case-insensitively.
		{errors.New("code: 241, message: (total) memory limit exceeded"), "memory_limit"},
		{errors.New("Code: 241. DB::Exception: Memory limit (total) exceeded: would use 12.00 GiB, maximum: 12.00 GiB. OvercommitTracker decision: Query was selected to stop by OvercommitTracker."), "memory_limit"},
		{errors.New("code: 159, TIMEOUT_EXCEEDED"), "timeout"},
		{errors.New("billing: ClickHouse client not configured for billing_usage"), "unconfigured"},
		// internal/api's errDashboardCHBusy and analytics.ErrShadowLiveBusy (PULSE-296).
		{fmt.Errorf("x: %w", errors.New("chdash: live concurrency gate: no free slot within the queue-wait budget")), "busy"},
		{errors.New("chdash: shadow attempt declined the live-concurrency gate to keep a slot free for live traffic"), "busy"},
		// internal/api's errSharedBuildOverRange (PULSE-346), wrapped as a router arm returns it.
		{fmt.Errorf("x: %w", errors.New("daystate: per-day state cannot answer a range over DASHBOARD_CH_MAX_RANGE")), "daystate_ineligible"},
		// internal/api's errFilteredOverBudget (PUL-17, ruling Q5 Stage 1), as the shared build
		// returns it for either guard; never row_guard, which a filtered range inside the cap keeps.
		{fmt.Errorf("lists: %w", fmt.Errorf("%w (12000000 row versions in range, scan budget 10000000)",
			errors.New("filtered build: a range over DASHBOARD_CH_MAX_RANGE is over the raw build's budget"))), "filtered_over_budget"},
		{fmt.Errorf("%w (the filter's qualifying sessions are over DASHBOARD_CH_MAX_ROWS)",
			errors.New("filtered build: a range over DASHBOARD_CH_MAX_RANGE is over the raw build's budget")), "filtered_over_budget"},
		// An import whose ClickHouse copy is not ready (after the ingest cut): its own class, so the
		// router's error counter and log can tell a copy being made from a ClickHouse failure. The
		// label is spelled out: metrics.WarmAnalyticsRead warms it by this literal (it cannot import
		// ImportedNotReadyClass), so a rename here must fail this case.
		{fmt.Errorf("stats: %w", ErrImportedHistoryNotReady), "imported_not_ready"},
		{errors.New("something else"), "other"},
	}
	for _, c := range cases {
		if got := chreadErrorClass(c.err); got != c.want {
			t.Errorf("chreadErrorClass(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}
