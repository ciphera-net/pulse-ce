package api

import (
	"testing"
	"time"
)

// A site-local day ends at its next local midnight, whatever its length. Europe/Brussels'
// 2026 days of 25 hours (25 October, clocks back) and 23 hours (29 March, clocks forward),
// at fixed instants, so the assertion does not wait for a DST day to come round: on
// 25-10-2026 `today + 24h - 1µs` ended "today" at 22:59:59.999999 and dropped the day's
// last hour from every preset ending today.
func TestADSTDayEndsAtItsOwnMidnight(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}
	for _, day := range []time.Time{
		time.Date(2026, time.October, 25, 15, 0, 0, 0, loc), // 25 hours
		time.Date(2026, time.March, 29, 15, 0, 0, 0, loc),   // 23 hours
	} {
		lastMicro := time.Date(day.Year(), day.Month(), day.Day(), 23, 59, 59, 999999000, loc)
		midnight := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)

		for _, p := range []string{"today", "7d", "30d", "week", "month", "year"} {
			_, end, err := resolvePeriodAt(p, "Europe/Brussels", day)
			if err != nil {
				t.Fatalf("%s: %v", p, err)
			}
			if !end.Equal(lastMicro) {
				t.Errorf("%s on %s ends at %s, want %s", p, day.Format("2006-01-02"), end.In(loc), lastMicro)
			}
		}

		// The next day's "yesterday" is the whole DST day.
		start, end, err := resolvePeriodAt("yesterday", "Europe/Brussels", day.AddDate(0, 0, 1))
		if err != nil {
			t.Fatalf("yesterday: %v", err)
		}
		if !start.Equal(midnight) || !end.Equal(lastMicro) {
			t.Errorf("yesterday after %s is %s..%s, want %s..%s", day.Format("2006-01-02"), start.In(loc), end.In(loc), midnight, lastMicro)
		}

		// An explicit range ending on the DST day, as the dashboard sends it.
		date := day.Format("2006-01-02")
		if _, end, err := parseDateRange("2026-01-05", date, "Europe/Brussels", ""); err != nil || !end.Equal(lastMicro) {
			t.Errorf("end_date=%s ends at %s (err %v), want %s", date, end.In(loc), err, lastMicro)
		}
		// And the export's `to`.
		if _, to, err := ParseDateRange("2026-01-05", date, "Europe/Brussels"); err != nil || !to.Equal(lastMicro) {
			t.Errorf("export to=%s ends at %s (err %v), want %s", date, to.In(loc), err, lastMicro)
		}
	}
}
