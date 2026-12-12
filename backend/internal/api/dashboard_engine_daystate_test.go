package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestDaystateModeDefaults(t *testing.T) {
	if got := daystateMode(DaystateEngineConfig{}); got != "off" {
		t.Fatalf("daystateMode(zero value) = %q, want off", got)
	}
	if got := daystateMode(DaystateEngineConfig{Mode: "on"}); got != "on" {
		t.Fatalf("daystateMode(on) = %q, want on", got)
	}
	if got := daystateMode(DaystateEngineConfig{Mode: "shadow"}); got != "shadow" {
		t.Fatalf("daystateMode(shadow) = %q, want shadow", got)
	}
}

func TestDaystateOpenDayModeDefaults(t *testing.T) {
	if got := daystateOpenDayMode(DaystateEngineConfig{}); got != "off" {
		t.Fatalf("daystateOpenDayMode(zero value) = %q, want off (no background builder exists yet)", got)
	}
	if got := daystateOpenDayMode(DaystateEngineConfig{OpenDayMode: "on"}); got != "on" {
		t.Fatalf("daystateOpenDayMode(on) = %q, want on", got)
	}
}

func TestDaystateOutcomeReason(t *testing.T) {
	if got := daystateOutcomeReason(chdash.ErrDaystateIneligible); got != "fallback_ineligible" {
		t.Fatalf("daystateOutcomeReason(ErrDaystateIneligible) = %q, want fallback_ineligible", got)
	}
	wrapped := errors.New("wrapping: " + chdash.ErrDaystateIneligible.Error())
	if got := daystateOutcomeReason(wrapped); got != "fallback_error" {
		t.Fatalf("daystateOutcomeReason(a plain error with the same text, not errors.Is-wrapped) = %q, want fallback_error", got)
	}
	if got := daystateOutcomeReason(errors.New("some other failure")); got != "fallback_error" {
		t.Fatalf("daystateOutcomeReason(other) = %q, want fallback_error", got)
	}
}

func TestDaystateShapeEligible_OffAndNilClient(t *testing.T) {
	loc := time.UTC
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, loc)
	end := start.AddDate(0, 0, 7)

	if daystateShapeEligible(DaystateEngineConfig{Mode: "off"}, database.PageFilters{}, true, "day", start, end, loc) {
		t.Fatal("Mode=off must never be shape-eligible")
	}
	if daystateShapeEligible(DaystateEngineConfig{Mode: "on", Client: nil}, database.PageFilters{}, true, "day", start, end, loc) {
		t.Fatal("Mode=on with a nil Client must never be shape-eligible")
	}
}

func TestDaystateShapeEligible_UnreachableClientFailsTheBuildNotTheShape(t *testing.T) {
	// chdash.Open never dials; Available() stays false until a probe or query succeeds — exactly
	// the "configured but not yet known reachable" state this function must refuse outright,
	// the same precondition chDashboardEligible applies to the raw engine.
	c := chdash.Open(chdash.Config{PreCutWatermark: precut.Watermark, Addr: []string{"10.255.255.1:9000"}, Database: "pulse"})
	defer c.Close()

	loc := time.UTC
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, loc)
	end := start.AddDate(0, 0, 7)

	// * PUL-16: in "on" mode reachability is not a SHAPE property. An unreachable engine fails the
	// * build (buildDashboardOnce's dashboardCHAvailable), it never makes the request ineligible
	// * and silently served by Postgres. Shadow mode, which serves Postgres by configuration and
	// * only compares, still refuses an unreachable client.
	if !daystateShapeEligible(DaystateEngineConfig{Mode: "on", Client: c}, database.PageFilters{}, true, "day", start, end, loc) {
		t.Fatal(`"on" mode: an unreachable client made a valid 7-day shape ineligible; an outage must fail the build instead`)
	}
	if daystateShapeEligible(DaystateEngineConfig{Mode: "shadow", Client: c}, database.PageFilters{}, true, "day", start, end, loc) {
		t.Fatal(`"shadow" mode: an unreachable client must never be compared against`)
	}
}

func TestDaystateShapeEligible_ShapeChecksWithNilClientNeverReached(t *testing.T) {
	// These assert the SHAPE logic itself (filters, imported history, interval, Today-alone)
	// rather than the client-availability short-circuit — exercised with Mode="off" so the
	// function returns false at the very first check regardless, proving these would-be-shape
	// failures are each independently sufficient is not possible without a reachable client; this
	// test instead documents the shape contract directly against DaystateDays, which is what
	// daystateShapeEligible delegates the "is this Today alone" decision to.
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	yesterday := today.AddDate(0, 0, -1)

	// Today alone: exactly one day, and it IS today — must be excluded by the day-set itself.
	todayDays := chdash.DaystateDays(today, today.AddDate(0, 0, 1).Add(-time.Microsecond), loc)
	if len(todayDays) != 1 || !todayDays[0].Equal(today) {
		t.Fatalf("fixture sanity: expected exactly [today], got %v", todayDays)
	}

	// Yesterday alone: exactly one day, and it is NOT today — the one-day case this flag DOES
	// cover.
	yesterdayDays := chdash.DaystateDays(yesterday, today.Add(-time.Microsecond), loc)
	if len(yesterdayDays) != 1 || yesterdayDays[0].Equal(today) {
		t.Fatalf("fixture sanity: expected exactly [yesterday], not today: %v", yesterdayDays)
	}
}

func TestDaystateShapeEligible_FiltersAndImportedHistoryRefuse(t *testing.T) {
	c := chdash.Open(chdash.Config{PreCutWatermark: precut.Watermark, Addr: []string{"10.255.255.1:9000"}, Database: "pulse"})
	defer c.Close()
	cfg := DaystateEngineConfig{Mode: "on", Client: c}
	loc := time.UTC
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, loc)
	end := start.AddDate(0, 0, 7)

	// Both of these are refused by the unreachable-client short-circuit too, but the ORDER
	// documented in daystateShapeEligible's own doc comment checks Client.Available() first —
	// these cases exist to pin that filters/imports are checked AT ALL (even though this
	// unreachable-client fixture can never reach them in practice without a live ClickHouse to
	// prove the client IS available first).
	if daystateShapeEligible(cfg, database.PageFilters{Dimensions: []database.DimensionFilter{{Dimension: "country"}}}, true, "day", start, end, loc) {
		t.Fatal("a filtered request must never be shape-eligible (Q5, a later phase)")
	}
	if daystateShapeEligible(cfg, database.PageFilters{}, false, "day", start, end, loc) {
		t.Fatal("a range with imported history must never be shape-eligible")
	}
	if daystateShapeEligible(cfg, database.PageFilters{}, true, "minute", start, end, loc) {
		t.Fatal("an interval other than hour/day must never be shape-eligible")
	}
}

// TestBuildDashboardViaDaystateHonoursTheCHLiveGate is the review-finding regression test:
// before this fix, buildDashboardViaDaystate called cc.GetDashboardDaystate (which internally
// fans out to daystateMergeConcurrency=4 concurrent ClickHouse queries) with NO pod-wide bound
// at all — the same CLICKHOUSE_LIVE_CONCURRENCY gate buildDashboardViaClickHouse's own
// single-pass query has carried since the PULSE-236 gate fixer was completely absent from this
// path. Saturating the gate's one slot and passing cc=nil proves the gate is checked BEFORE the
// daystate engine is ever touched: the OLD code would nil-pointer-panic calling
// cc.GetDashboardDaystate on a nil client; this one returns errDashboardCHBusy without ever
// reaching it. db is a real Postgres connection (dbtesting.OpenDB) so the realtime-count/
// goal-names goroutine genuinely succeeds and never masks the gate's own error.
//
// MUTATION CHECK: reverting the gate wrap around cc.GetDashboardDaystate back to a bare call
// panics this test (nil pointer dereference) instead of returning errDashboardCHBusy.
func TestBuildDashboardViaDaystateHonoursTheCHLiveGate(t *testing.T) {
	db := dbtesting.OpenDB(t)
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(time.Hour, 1, 20*time.Millisecond)

	releaseFirst, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatalf("saturate the gate: %v", err)
	}
	defer releaseFirst()

	siteSem := make(chan struct{}, 1)
	globalSem := make(chan struct{}, 1)
	siteID := uuid.New().String()
	in := database.TodaySinglePassInput{SiteID: siteID}
	base := &DashboardResponse{}

	start := time.Now()
	resp, result, dsErr := buildDashboardViaDaystate(context.Background(), nil /* cc: must never be dereferenced */, db, nil, siteID, in, "off", siteSem, globalSem, base)
	elapsed := time.Since(start)

	if resp != nil || result != nil {
		t.Fatalf("expected a nil response/result when the gate is busy, got resp=%v result=%v", resp, result)
	}
	if !errors.Is(dsErr, errDashboardCHBusy) {
		t.Fatalf("buildDashboardViaDaystate error = %v, want errDashboardCHBusy", dsErr)
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("took %s, want roughly the 20ms queue-wait budget — too slow to have been gated promptly", elapsed)
	}
}

// TestDaystateRangeShapeAdmitsOnlyTheRangesLongRangeInterval (PUL-17): "All time" past a year asks
// for week or month, and per-day state answers it — but only the grain the range itself resolves to
// (database.LongRangeInterval), the one grain the shared build merges beside its cards. Week over a
// range that resolves to months, month over one that resolves to weeks, and either over a range the
// day grain still covers are refused, as are filters and imported history at any interval.
//
// MUTATION CHECKS: dropping the week/month case refuses the first two (and every e2e in
// dashboard_week_month_clickhouse_e2e_test.go takes the per-card path); dropping the
// LongRangeInterval comparison admits the three mismatched pairings.
func TestDaystateRangeShapeAdmitsOnlyTheRangesLongRangeInterval(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	endOfToday := today.AddDate(0, 0, 1).Add(-time.Microsecond)
	weeks := today.AddDate(0, 0, -400)   // All time over ~401 days: weeks
	months := today.AddDate(0, 0, -1200) // over ~1,201 days: months
	year := today.AddDate(0, 0, -200)    // inside the day grain's cap
	if database.LongRangeInterval(weeks, endOfToday) != "week" || database.LongRangeInterval(months, endOfToday) != "month" ||
		database.LongRangeInterval(year, endOfToday) != "" {
		t.Fatal("fixture: the three ranges do not resolve to week, month and nothing")
	}

	for _, tc := range []struct {
		name     string
		interval string
		start    time.Time
		filters  []database.DimensionFilter
		imported bool
		want     bool
	}{
		{"week over a range that resolves to weeks", "week", weeks, nil, false, true},
		{"month over a range that resolves to months", "month", months, nil, false, true},
		{"week over a range that resolves to months", "week", months, nil, false, false},
		{"month over a range that resolves to weeks", "month", weeks, nil, false, false},
		{"week over a range the day grain covers", "week", year, nil, false, false},
		{"day over a range the day grain covers (unchanged)", "day", year, nil, false, true},
		{"a filtered week", "week", weeks, []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}, false, false},
		{"a week with imported history in range", "week", weeks, nil, true, false},
		{"minute (unchanged)", "minute", year, nil, false, false},
	} {
		if got := daystateRangeShapeOK(database.PageFilters{Dimensions: tc.filters}, !tc.imported, tc.interval, tc.start, endOfToday, loc); got != tc.want {
			t.Errorf("%s: daystateRangeShapeOK = %v, want %v", tc.name, got, tc.want)
		}
	}
}
