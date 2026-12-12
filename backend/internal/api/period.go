package api

import (
	"fmt"
	"time"
)

var AllowedPeriods = []string{"1h", "24h", "today", "yesterday", "7d", "30d", "week", "month", "year"}

// End-of-day boundaries subtract a MICROSECOND, never a nanosecond.
//
// Postgres `timestamp`/`timestamptz` store microsecond precision and ROUND rather
// than truncate, so a Go time of 23:59:59.999999999 is stored as 00:00:00 of the
// NEXT day. An inclusive `<=` comparison against that value therefore silently
// widens the range by a full day. Subtracting a microsecond lands on
// 23:59:59.999999, which round-trips exactly.
//
// This is invisible for any range ending today, because a downstream
// LEAST(..., NOW()::date) clamp in internal/database/stats.go absorbs the extra
// day. It is only observable on a range whose end date is in the PAST — which is
// why any regression test for this MUST use a past end date.
//
// 🔴 And the end of a site-local day is the NEXT LOCAL MIDNIGHT, never +24h. A day is
// 23 or 25 hours long when its zone changes offset: on 25-10-2026, Europe's fall-back
// day, `endOfLocalDay(today)` ended Europe/Brussels' "today" at
// 22:59:59.999999 and dropped the day's last hour from every preset ending today, and
// the next day's "yesterday" lost the same hour. endOfLocalDay is the one construction.

// endOfLocalDay is the last microsecond of the local day that starts at midnight.
func endOfLocalDay(midnight time.Time) time.Time {
	return midnight.AddDate(0, 0, 1).Add(-time.Microsecond)
}

func ResolvePeriod(period, timezone string) (time.Time, time.Time, error) {
	return resolvePeriodAt(period, timezone, time.Now())
}

// resolvePeriodAt is ResolvePeriod at an injected instant: the clock seam for tests that
// need a fixed "now" (a site-local midnight, a timezone ahead of UTC).
func resolvePeriodAt(period, timezone string, at time.Time) (time.Time, time.Time, error) {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		loc = time.UTC
	}

	now := at.In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)

	var startDate, endDate time.Time

	switch period {
	case "today":
		startDate = today
		endDate = endOfLocalDay(today)
	case "yesterday":
		yesterday := today.AddDate(0, 0, -1)
		startDate = yesterday
		endDate = endOfLocalDay(yesterday)
	case "1h":
		startDate = now.Add(-1 * time.Hour)
		endDate = now
	case "24h":
		// A duration-named preset is a ROLLING window, like "1h" below. The previous
		// calendar form (yesterday 00:00 → end of today) was up to 48h wide and
		// overstated every "Last 24 hours" figure, time-of-day dependent (D3, 18-08-2026).
		startDate = now.Add(-24 * time.Hour)
		endDate = now
	case "7d":
		startDate = today.AddDate(0, 0, -6)
		endDate = endOfLocalDay(today)
	case "30d":
		startDate = today.AddDate(0, 0, -29)
		endDate = endOfLocalDay(today)
	case "week":
		weekday := int(now.Weekday())
		if weekday == 0 {
			weekday = 7
		}
		monday := today.AddDate(0, 0, -(weekday - 1))
		startDate = monday
		endDate = endOfLocalDay(today)
	case "month":
		startDate = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
		endDate = endOfLocalDay(today)
	case "year":
		startDate = time.Date(now.Year(), 1, 1, 0, 0, 0, 0, loc)
		endDate = endOfLocalDay(today)
	default:
		return time.Time{}, time.Time{}, fmt.Errorf("unknown period: %s", period)
	}

	return startDate, endDate, nil
}

func FormatDateInTimezone(t time.Time, timezone string) string {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		loc = time.UTC
	}
	return t.In(loc).Format("2006-01-02")
}
