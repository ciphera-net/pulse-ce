package api

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/cache"
)

// * These tests pin dashboardRangeIsClosed/dashboardTTLClass (PULSE-232): the decision that
// * gives a dashboard cache entry a longer TTL once its date range can no longer gain a new
// * raw event. The server derives it from the range it already resolved for the request
// * (ResolvePeriod/parseDateRange), in the SITE's own timezone — never UTC, never the client.
//
// MUTATION CHECK (reported in the commit, not re-run here): replacing `time.LoadLocation(timezone)`
// with `time.UTC` in dashboardRangeIsClosed fails
// TestDashboardRangeIsClosed_NonWholeHourOffsetTimezone's second case, where UTC and the site's
// zone disagree about which calendar day "now" falls on. Replacing `.Before` with
// `!endDate.After(todayStart)` (i.e. `<=` instead of `<`) fails
// TestDashboardRangeIsClosed_BothSidesOfSiteLocalMidnight's "exactly at the boundary" case, which
// must stay open.

// TestDashboardRangeIsClosed_BothSidesOfSiteLocalMidnight pins the boundary itself, in a
// whole-hour zone so only the day arithmetic is in play: a range ending any time before the
// site's current day started is closed; a range ending AT or after that instant is open.
func TestDashboardRangeIsClosed_BothSidesOfSiteLocalMidnight(t *testing.T) {
	const tz = "Europe/Brussels" // UTC+2 in October (summer time still in effect until the last Sunday)
	// * "now" is well inside 2026-10-03, Brussels-local.
	now := mustTime(t, "2026-10-03T10:00:00+02:00")

	cases := []struct {
		name   string
		end    time.Time
		closed bool
	}{
		{
			name:   "yesterday's end-of-day (period=yesterday's actual endDate) is closed",
			end:    mustTime(t, "2026-10-02T23:59:59.999999+02:00"),
			closed: true,
		},
		{
			name:   "exactly at the site-local boundary is NOT closed (strict <, not <=)",
			end:    mustTime(t, "2026-10-03T00:00:00+02:00"),
			closed: false,
		},
		{
			name:   "one microsecond after the boundary is open",
			end:    mustTime(t, "2026-10-03T00:00:00.000001+02:00"),
			closed: false,
		},
		{
			name:   "a range ending well into today is open",
			end:    mustTime(t, "2026-10-03T09:00:00+02:00"),
			closed: false,
		},
		{
			name:   "a range ending days in the past is closed",
			end:    mustTime(t, "2026-09-20T23:59:59.999999+02:00"),
			closed: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := dashboardRangeIsClosed(now, tc.end, tz); got != tc.closed {
				t.Fatalf("dashboardRangeIsClosed(now=%s, end=%s, %s) = %v, want %v", now, tc.end, tz, got, tc.closed)
			}
		})
	}
}

// TestDashboardRangeIsClosed_NonWholeHourOffsetTimezone uses Asia/Kathmandu (UTC+5:45) to prove
// the decision resolves "today" in the SITE's own zone, not by truncating a UTC instant to a
// day — a whole-hour zone cannot distinguish the two bugs from each other, a +5:45 zone can.
func TestDashboardRangeIsClosed_NonWholeHourOffsetTimezone(t *testing.T) {
	const tz = "Asia/Kathmandu"

	// * Kathmandu's 2026-10-03 00:00:00 local is 2026-10-02T18:15:00Z. Pick "now" just after
	// * that instant, so Kathmandu's calendar day is already the 3rd while UTC's is still the
	// * 2nd — any implementation that floors by UTC's calendar day instead of the site's
	// * disagrees with this test.
	now := mustTime(t, "2026-10-02T19:00:00Z") // 2026-10-03T00:45:00 in Kathmandu

	t.Run("a range ending just before Kathmandu's own midnight is closed, even though UTC's day has not turned over", func(t *testing.T) {
		// * 2026-10-02T18:14:59.999999Z = 2026-10-02T23:59:59.999999 Kathmandu-local — the
		// * instant just before the site's current day started.
		end := mustTime(t, "2026-10-02T18:14:59.999999Z")
		if !dashboardRangeIsClosed(now, end, tz) {
			t.Fatal("expected closed: this instant is before Kathmandu's own midnight, even though it is still 2026-10-02 in UTC " +
				"(a UTC-day implementation would wrongly call this open, since UTC's 2026-10-02 00:00:00Z is even earlier)")
		}
	})

	t.Run("a range ending exactly at Kathmandu's midnight is open", func(t *testing.T) {
		end := mustTime(t, "2026-10-02T18:15:00Z") // 2026-10-03T00:00:00 Kathmandu-local
		if dashboardRangeIsClosed(now, end, tz) {
			t.Fatal("expected open: this instant IS the start of Kathmandu's current day")
		}
	})

	t.Run("an invalid/empty timezone falls back to UTC, same as every other range parser", func(t *testing.T) {
		// * now in UTC is still 2026-10-02 (19:00Z); an end during 2026-10-02 UTC must be open
		// * under the UTC fallback, even though it would be "yesterday" under Kathmandu.
		end := mustTime(t, "2026-10-02T20:00:00Z")
		if dashboardRangeIsClosed(now, end, "not-a-real-zone") {
			t.Fatal("expected open under the UTC fallback for an invalid timezone")
		}
		if dashboardRangeIsClosed(now, end, "") {
			t.Fatal("expected open under the UTC fallback for an empty timezone")
		}
	})
}

// TestDashboardRangeIsClosed_DSTTransitionDay proves the boundary survives a clock change: a
// site-local midnight is constructed with time.Date, never derived by adding/truncating a fixed
// 24h duration, so it must land correctly even on the one day of the year that is not 24 hours
// long. Europe/Brussels falls back (25h day) on the last Sunday of October and springs forward
// (23h day) on the last Sunday of March; 2026 has those on 2026-10-25 and 2026-03-29.
func TestDashboardRangeIsClosed_DSTTransitionDay(t *testing.T) {
	const tz = "Europe/Brussels"

	t.Run("fall-back day (25h): the day after is closed, the transition day itself stays open", func(t *testing.T) {
		// * now is the morning after the 25-hour day.
		now := mustTime(t, "2026-10-26T08:00:00+01:00")
		closedEnd := mustTime(t, "2026-10-25T23:59:59.999999+01:00") // the long day's last instant
		if !dashboardRangeIsClosed(now, closedEnd, tz) {
			t.Fatal("expected the 25-hour transition day to read as closed the day after it ends")
		}
		openEnd := mustTime(t, "2026-10-26T00:00:00+01:00") // exactly this morning's own midnight
		if dashboardRangeIsClosed(now, openEnd, tz) {
			t.Fatal("expected today's own midnight to stay open")
		}
	})

	t.Run("spring-forward day (23h): the day after is closed, the transition day itself stays open", func(t *testing.T) {
		now := mustTime(t, "2026-03-30T08:00:00+02:00")
		closedEnd := mustTime(t, "2026-03-29T23:59:59.999999+02:00") // the short day's last instant
		if !dashboardRangeIsClosed(now, closedEnd, tz) {
			t.Fatal("expected the 23-hour transition day to read as closed the day after it ends")
		}
		openEnd := mustTime(t, "2026-03-30T00:00:00+02:00")
		if dashboardRangeIsClosed(now, openEnd, tz) {
			t.Fatal("expected today's own midnight to stay open")
		}
	})
}

// TestDashboardTTLClass_LiveAndTodayRangesKeepTheirExistingTTLClass pins that PULSE-232 changes
// NOTHING for the two cases the incident did not touch: a live rolling window (always
// DashboardRangeLive, whatever its nominal end date), and a range that still touches the site's
// current day (DashboardRangeOpen — SetDashboard applies the existing 30s/60s split to that
// class unchanged).
func TestDashboardTTLClass_LiveAndTodayRangesKeepTheirExistingTTLClass(t *testing.T) {
	const tz = "Europe/Brussels"
	now := mustTime(t, "2026-10-03T10:00:00+02:00")

	t.Run("isLive always wins, even over an otherwise-closed end date", func(t *testing.T) {
		// * A live window's endDate is always "now" in practice (liveWindowBounds), but the
		// * class function must not derive liveness FROM the date — isLive is the server's own
		// * decision from parseLiveWindow, resolved independently. Feeding it a deliberately
		// * past end date proves isLive is checked first and unconditionally.
		pastEnd := mustTime(t, "2026-01-01T00:00:00+01:00")
		if got := dashboardTTLClass(true, now, pastEnd, tz); got != cache.DashboardRangeLive {
			t.Fatalf("got %v, want DashboardRangeLive", got)
		}
	})

	t.Run("a range touching today stays open", func(t *testing.T) {
		todayEnd := mustTime(t, "2026-10-03T23:59:59.999999+02:00") // period=today's real endDate
		if got := dashboardTTLClass(false, now, todayEnd, tz); got != cache.DashboardRangeOpen {
			t.Fatalf("got %v, want DashboardRangeOpen", got)
		}
	})

	t.Run("a range ending before today is closed", func(t *testing.T) {
		yesterdayEnd := mustTime(t, "2026-10-02T23:59:59.999999+02:00")
		if got := dashboardTTLClass(false, now, yesterdayEnd, tz); got != cache.DashboardRangeClosed {
			t.Fatalf("got %v, want DashboardRangeClosed", got)
		}
	})
}
