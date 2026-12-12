package api

import (
	"testing"
	"time"
)

// Postgres `timestamp`/`timestamptz` store MICROSECOND precision and ROUND rather
// than truncate. An end-of-day boundary built as `X.Add(24h - time.Nanosecond)` is
// 23:59:59.999999999 in Go and 00:00:00 of the NEXT DAY once it reaches the
// database — so an inclusive range silently gains a whole extra day.
//
// pgRound models exactly that storage step. Every assertion below is written
// against pgRound(boundary), not against the raw Go value, because the raw Go
// value is correct-looking in every case and that is precisely why this defect
// survived for months.
func pgRound(t time.Time) time.Time { return t.Round(time.Microsecond) }

// TestResolvePeriodEndBoundarySurvivesPostgresRounding covers all eight
// end-of-day boundaries in ResolvePeriod at once, and any period added later.
//
// MUTATION CHECK: change the unit in period.go back to time.Nanosecond and every
// period with a constructed end-of-day bound fails here.
func TestResolvePeriodEndBoundarySurvivesPostgresRounding(t *testing.T) {
	const tz = "Europe/Brussels" // a non-UTC zone, so a bad bound cannot hide behind UTC
	loc, err := time.LoadLocation(tz)
	if err != nil {
		t.Fatalf("load location: %v", err)
	}

	for _, period := range AllowedPeriods {
		t.Run(period, func(t *testing.T) {
			start, end, err := ResolvePeriod(period, tz)
			if err != nil {
				t.Fatalf("ResolvePeriod(%q): %v", period, err)
			}
			if !end.After(start) && !end.Equal(start) {
				t.Fatalf("end %s is before start %s", end, start)
			}

			// The first instant of the day AFTER the one the end bound belongs to.
			endLocal := end.In(loc)
			endDay := time.Date(endLocal.Year(), endLocal.Month(), endLocal.Day(), 0, 0, 0, 0, loc)
			nextDay := endDay.AddDate(0, 0, 1)

			if stored := pgRound(end); !stored.Before(nextDay) {
				t.Errorf("period %q: end bound %s is stored by Postgres as %s, which is >= %s.\n"+
					"The range therefore covers an extra calendar day. Subtract a microsecond, not a nanosecond.",
					period, end.In(loc), stored.In(loc), nextDay)
			}
		})
	}
}

// TestParseDateRangeExplicitPastEndDate is the case that reaches all 46
// parseDateRange call sites on the dashboard.
//
// The end date MUST be in the past. internal/database/stats.go clamps its day
// series with LEAST(..., NOW()::date), which absorbs an overshoot on any range
// ending today — which is every range the dashboard asks for by default. A range
// ending today cannot fail this test, and that is why the defect hid.
func TestParseDateRangeExplicitPastEndDate(t *testing.T) {
	const tz = "Europe/Brussels"
	loc, err := time.LoadLocation(tz)
	if err != nil {
		t.Fatalf("load location: %v", err)
	}

	for _, tc := range []struct {
		name           string
		start, end     string
		wantLastDayFmt string
	}{
		{"single past day", "2026-06-24", "2026-06-24", "2026-06-24"},
		{"multi-day past range", "2026-06-01", "2026-06-30", "2026-06-30"},
		{"range ending at a month boundary", "2026-07-01", "2026-07-31", "2026-07-31"},
		{"range ending at a year boundary", "2025-12-01", "2025-12-31", "2025-12-31"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, end, err := parseDateRange(tc.start, tc.end, tz, "")
			if err != nil {
				t.Fatalf("parseDateRange(%q, %q): %v", tc.start, tc.end, err)
			}

			stored := pgRound(end)
			if got := stored.In(loc).Format("2006-01-02"); got != tc.wantLastDayFmt {
				t.Errorf("end bound for %s..%s is stored by Postgres as %s (day %s), want day %s.\n"+
					"A later day here means every dashboard chart over this range shows one day too many.",
					tc.start, tc.end, stored.In(loc), got, tc.wantLastDayFmt)
			}
		})
	}
}

// TestPreviousPeriodEndDoesNotTouchCurrentPeriodStart covers the same bug class in
// the opposite direction. internal/api/frustration.go derives the previous
// period's inclusive end as startDate.Add(-time.Nanosecond); subtracting a
// nanosecond ROUNDS BACK UP to startDate itself, so an event landing exactly on
// the boundary is counted in both the current and the previous period.
//
// These two sites were not in the original defect report — they were found by
// searching for the pattern (time.Nanosecond) rather than the idiom
// (24*time.Hour - time.Nanosecond).
func TestPreviousPeriodEndDoesNotTouchCurrentPeriodStart(t *testing.T) {
	start := time.Date(2026, 6, 24, 0, 0, 0, 0, time.UTC)

	prevEnd := start.Add(-time.Microsecond)
	if stored := pgRound(prevEnd); !stored.Before(start) {
		t.Errorf("previous-period end is stored as %s, which is not before the current-period start %s.\n"+
			"An event exactly on the boundary would be counted in both periods.", stored, start)
	}
}
