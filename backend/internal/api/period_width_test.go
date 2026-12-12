package api

import (
	"testing"
	"time"
)

// TestResolvePeriodWindowWidth asserts the WIDTH of every allowlisted period, not
// just its boundaries. period_boundary_test.go proves each end bound survives
// Postgres rounding; nothing before this asserted how wide the window is — which
// is how "24h" shipped as a 48-hour window (yesterday 00:00 → today 23:59:59.999999)
// and overstated every "Last 24 hours" figure by up to 2x, time-of-day dependent.
//
// A period named for a DURATION ("1h", "24h") must be a rolling window of exactly
// that duration ending now. A period named for a CALENDAR unit ("today", "7d",
// "month") is measured in local calendar days and its width is asserted against
// the day arithmetic of the zone, DST included.
//
// MUTATION CHECK: revert period.go's "24h" case to the calendar form and this
// fails with a measured width of ~48h.
func TestResolvePeriodWindowWidth(t *testing.T) {
	const tz = "Europe/Brussels" // non-UTC so a UTC-midnight bug cannot hide
	loc, err := time.LoadLocation(tz)
	if err != nil {
		t.Fatalf("load location: %v", err)
	}
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)

	// calendarWidth returns the exact expected width of a window starting at
	// 00:00 on `start` and ending at end-of-day today (23:59:59.999999).
	calendarWidth := func(start time.Time) time.Duration {
		return today.AddDate(0, 0, 1).Sub(start) - time.Microsecond
	}

	weekday := int(now.Weekday())
	if weekday == 0 {
		weekday = 7
	}
	monday := today.AddDate(0, 0, -(weekday - 1))

	cases := map[string]struct {
		width   time.Duration
		rolling bool // rolling windows must END at now (within tolerance)
	}{
		"1h":        {width: time.Hour, rolling: true},
		"24h":       {width: 24 * time.Hour, rolling: true},
		"today":     {width: calendarWidth(today)},
		"yesterday": {width: today.Sub(today.AddDate(0, 0, -1)) - time.Microsecond}, // 23 or 25 h after a DST change
		"7d":        {width: calendarWidth(today.AddDate(0, 0, -6))},
		"30d":       {width: calendarWidth(today.AddDate(0, 0, -29))},
		"week":      {width: calendarWidth(monday)},
		"month":     {width: calendarWidth(time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc))},
		"year":      {width: calendarWidth(time.Date(now.Year(), 1, 1, 0, 0, 0, 0, loc))},
	}

	// Every allowlisted period must have an expectation — a period added without
	// a width assertion is how the last width bug went unnoticed.
	for _, p := range AllowedPeriods {
		if _, ok := cases[p]; !ok {
			t.Fatalf("period %q is in AllowedPeriods but has no width expectation here — add one", p)
		}
	}

	const tolerance = 5 * time.Second // now() moves between the expectation and the call

	for period, want := range cases {
		t.Run(period, func(t *testing.T) {
			start, end, err := ResolvePeriod(period, tz)
			if err != nil {
				t.Fatalf("ResolvePeriod(%q): %v", period, err)
			}
			got := end.Sub(start)
			diff := got - want.width
			if diff < 0 {
				diff = -diff
			}
			if diff > tolerance {
				t.Errorf("period %q: window is %s wide, want %s (±%s).\nstart=%s\nend=%s",
					period, got, want.width, tolerance, start.In(loc), end.In(loc))
			}
			if want.rolling {
				sinceEnd := time.Since(end)
				if sinceEnd < 0 {
					sinceEnd = -sinceEnd
				}
				if sinceEnd > tolerance {
					t.Errorf("period %q is a duration-named preset and must be a rolling window ending now; end=%s is %s away from now",
						period, end.In(loc), sinceEnd)
				}
			}
		})
	}
}
