package database

// White-box tests (package database, not database_test) for L5's new boundary in the shared
// "confirmed day" gate (rollup_confirmed.go, disk-saturation audit 04-10-2026 §3/§5/§6 D2):
// package-internal because rollupConfirmedDays is unexported — same reasoning as
// funnels_rollup_read_internal_test.go, whose openInternalTestClient/seedInternalSite helpers
// (language_groups_internal_test.go) this file reuses rather than importing dbtesting (a cycle).
//
// These tests go straight at the gate function with a planted computed_at and a FIXED calendar
// date, rather than through a reader — the property under test ("the boundary is the site's
// real next local midnight, not computed_at + 24h") does not depend on real wall-clock time at
// all, so there is no need to wait for or fake "now".

import (
	"context"
	"testing"
	"time"
)

// setRollupStateComputedAt plants (or overwrites) one kind's computed_at for (site, date),
// clearing dirty_since the same way a real write would — these tests are about the gate's
// AT-OR-AFTER-close comparison, not about dirty-day handling, which rollup_confirmed_gate_test.go
// and funnels_rollup_read_internal_test.go already cover.
func setRollupStateComputedAt(t *testing.T, c *Client, siteID, date, kind string, computedAt time.Time) {
	t.Helper()
	if _, err := c.DB().Exec(`
		INSERT INTO rollup_state (site_id, date, kind, computed_at)
		VALUES ($1, $2::date, $3, $4)
		ON CONFLICT (site_id, date, kind) DO UPDATE SET computed_at = EXCLUDED.computed_at, dirty_since = NULL`,
		siteID, date, kind, computedAt,
	); err != nil {
		t.Fatalf("seed rollup_state computed_at: %v", err)
	}
}

// TestRollupConfirmedGateRequiresWriteAtOrAfterSiteLocalDayEnd pins L5 directly against the gate
// function for a NON-UTC site (Europe/Brussels, an ordinary summer day — no DST transition
// involved here, that is the next test's job): a write that landed before the day's own
// site-local end must NOT confirm it; a write at or after it must.
//
// MUTATION CHECK: reverting the query to `computed_at IS NOT NULL` (this gate's pre-L5 shape)
// makes the first assertion below red — the one-minute-before-close write would wrongly report
// confirmed.
func TestRollupConfirmedGateRequiresWriteAtOrAfterSiteLocalDayEnd(t *testing.T) {
	c := openInternalTestClient(t)
	siteID := seedInternalSite(t, c)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, siteID) })
	ctx := context.Background()

	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load Europe/Brussels: %v", err)
	}
	date := "2026-06-15" // ordinary CEST (UTC+2) day, no DST transition
	dayStart := time.Date(2026, 6, 15, 0, 0, 0, 0, brussels)
	dayEnd := dayStart.AddDate(0, 0, 1)

	setRollupStateComputedAt(t, c, siteID, date, "dashboard", dayEnd.Add(-1*time.Minute))
	confirmed, err := c.rollupConfirmedDays(ctx, siteID, "dashboard", []string{date}, brussels)
	if err != nil {
		t.Fatalf("rollupConfirmedDays (pre-close): %v", err)
	}
	if confirmed[date] {
		t.Errorf("a write 1 minute BEFORE the day's site-local end was reported confirmed — want unconfirmed (raw path)")
	}

	setRollupStateComputedAt(t, c, siteID, date, "dashboard", dayEnd)
	confirmed, err = c.rollupConfirmedDays(ctx, siteID, "dashboard", []string{date}, brussels)
	if err != nil {
		t.Fatalf("rollupConfirmedDays (at close): %v", err)
	}
	if !confirmed[date] {
		t.Errorf("a write AT the day's exact site-local end was reported unconfirmed — want confirmed")
	}

	setRollupStateComputedAt(t, c, siteID, date, "dashboard", dayEnd.Add(1*time.Minute))
	confirmed, err = c.rollupConfirmedDays(ctx, siteID, "dashboard", []string{date}, brussels)
	if err != nil {
		t.Fatalf("rollupConfirmedDays (post-close): %v", err)
	}
	if !confirmed[date] {
		t.Errorf("a write 1 minute AFTER the day's site-local end was reported unconfirmed — want confirmed")
	}
}

// TestRollupConfirmedGateDSTFallBackDayEndIsTwentyFiveHoursLater proves the boundary is computed
// the DST-correct way (AddDate on the calendar day, matching localDayStart/siteLocation
// elsewhere in this codebase) rather than a bare 24h offset. Europe/Brussels falls back on
// 2026-10-25 (03:00 CEST -> 02:00 CET), so that calendar day is 25 wall-clock hours long — the
// SAME fixture date funnels_dst_bucket_test.go uses for the identical reason.
//
// MUTATION CHECK: replacing `day.AddDate(0, 0, 1)` with `day.Add(24 * time.Hour)` in
// rollupConfirmedDays makes this red — a write made in the day's real 25th hour (still 30
// minutes before the real close) would wrongly report confirmed, because a 24h-offset boundary
// falls 30 minutes INSIDE that hour.
func TestRollupConfirmedGateDSTFallBackDayEndIsTwentyFiveHoursLater(t *testing.T) {
	c := openInternalTestClient(t)
	siteID := seedInternalSite(t, c)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, siteID) })
	ctx := context.Background()

	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load Europe/Brussels: %v", err)
	}
	date := "2026-10-25"
	dayStart := time.Date(2026, 10, 25, 0, 0, 0, 0, brussels)
	dayEnd := dayStart.AddDate(0, 0, 1)
	if got := dayEnd.Sub(dayStart); got != 25*time.Hour {
		t.Fatalf("fixture self-check: 25-10-2026 in Europe/Brussels must be a 25h day, got %s", got)
	}

	// A write made in the day's real 25th wall-clock hour: 24h30m after local midnight — AFTER
	// a naive dayStart+24h boundary, but 30 minutes BEFORE the real (25h) close.
	preCloseButPastNaiveBoundary := dayStart.Add(24*time.Hour + 30*time.Minute)
	if !preCloseButPastNaiveBoundary.Before(dayEnd) {
		t.Fatalf("fixture self-check: the planted write must fall before the real day-end")
	}
	setRollupStateComputedAt(t, c, siteID, date, "dashboard", preCloseButPastNaiveBoundary)

	confirmed, err := c.rollupConfirmedDays(ctx, siteID, "dashboard", []string{date}, brussels)
	if err != nil {
		t.Fatalf("rollupConfirmedDays (25th-hour write): %v", err)
	}
	if confirmed[date] {
		t.Errorf("a write made inside the DST fall-back day's real 25th hour was reported confirmed — want unconfirmed (the boundary must be the real close, not a 24h offset)")
	}

	setRollupStateComputedAt(t, c, siteID, date, "dashboard", dayEnd.Add(1*time.Minute))
	confirmed, err = c.rollupConfirmedDays(ctx, siteID, "dashboard", []string{date}, brussels)
	if err != nil {
		t.Fatalf("rollupConfirmedDays (post-close write): %v", err)
	}
	if !confirmed[date] {
		t.Errorf("a write made after the DST fall-back day's real end was reported unconfirmed")
	}
}
