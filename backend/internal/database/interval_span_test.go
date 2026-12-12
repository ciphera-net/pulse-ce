package database

import (
	"testing"
	"time"
)

func TestValidateIntervalSpan(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	span := func(days int) (time.Time, time.Time) {
		return base, base.AddDate(0, 0, days)
	}

	cases := []struct {
		name      string
		interval  string
		days      int
		wantError bool
	}{
		// * minute is the granularity that made this a vulnerability: at 366 days it
		// * expands to 527,040 generate_series rows across twelve monthly partitions,
		// * and the public dual routes made that reachable unauthenticated.
		{"minute at the cap", "minute", 7, false},
		{"minute one day over", "minute", 8, true},
		{"minute across a month", "minute", 31, true},
		{"minute across a year — the original hole", "minute", 366, true},

		// * hour is deliberately NOT capped tighter than the global range limit: the
		// * dashboard offers hourly granularity on multi-month ranges like "This year",
		// * and 366 days hourly is 8,784 rows — a heavy chart, not an abuse vector.
		// * If this assertion is ever changed, the multi-day interval Select in
		// * pulse-frontend's Chart.tsx has to be constrained in the same change.
		{"hour across a quarter", "hour", 90, false},
		{"hour across a year", "hour", 366, false},
		{"hour beyond the global range cap", "hour", 400, true},

		{"day across a year", "day", 366, false},
		{"day beyond the global range cap", "day", 400, true},

		// * week/month exist only for "All time" past a year (server-picked).
		{"week across three years", "week", 1098, false},
		{"week beyond its cap", "week", 1200, true},
		{"month across ten years", "month", 3660, false},
		{"month beyond its cap", "month", 5000, true},

		// * Unknown intervals are rejected by the allowlist upstream; this function
		// * must not invent a second, conflicting rejection path for them. ("week" was
		// * this row's example until week became a real bucket on 25-09-2026.)
		{"unknown interval passes through", "fortnight", 5000, false},
		{"empty interval passes through", "", 5000, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start, end := span(tc.days)
			err := ValidateIntervalSpan(tc.interval, start, end)
			if tc.wantError && err == nil {
				t.Errorf("interval=%q over %d days: expected an error, got nil", tc.interval, tc.days)
			}
			if !tc.wantError && err != nil {
				t.Errorf("interval=%q over %d days: expected no error, got %v", tc.interval, tc.days, err)
			}
		})
	}
}

// * The caps are a security boundary, not a tuning knob — assert the values directly
// * so loosening one is a deliberate, reviewable edit rather than a silent drift.
func TestMaxDaysPerIntervalValues(t *testing.T) {
	want := map[string]int{
		"minute": 7, "hour": MaxDateRangeDays, "day": MaxDateRangeDays,
		// week/month serve only "All time" past a year (IntervalForSpan), server-picked.
		"week": 3 * MaxDateRangeDays, "month": 10 * MaxDateRangeDays,
	}
	for interval, expected := range want {
		if got := MaxDaysPerInterval[interval]; got != expected {
			t.Errorf("MaxDaysPerInterval[%q] = %d, want %d", interval, got, expected)
		}
	}
	if len(MaxDaysPerInterval) != len(want) {
		t.Errorf("MaxDaysPerInterval has %d entries, want %d — a new granularity needs a cap and a test",
			len(MaxDaysPerInterval), len(want))
	}
}

// * IntervalForSpan is how "All time" past a year still answers: the server climbs to
// * the finest bucket whose cap covers the range, and a range that already fits keeps
// * the interval it asked for.
// *
// * MUTATION CHECK: make IntervalForSpan return `requested` unconditionally and the
// * 400-day and 1,500-day rows go red; make it start the climb at "day" regardless of
// * `requested` and the hour-over-a-quarter row goes red.
func TestIntervalForSpan(t *testing.T) {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		requested string
		days      int
		want      string
	}{
		{"day within a year stays day", "day", 300, "day"},
		{"day across exactly the cap stays day", "day", 366, "day"},
		{"day past a year climbs to week", "day", 400, "week"},
		{"day past three years climbs to month", "day", 1500, "month"},
		{"hour across a quarter stays hour", "hour", 90, "hour"},
		{"hour past a year climbs to week", "hour", 400, "week"},
		{"minute past its week climbs to hour", "minute", 30, "hour"},
		{"an unknown interval is left for the allowlist", "fortnight", 400, "fortnight"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := IntervalForSpan(tc.requested, start, start.AddDate(0, 0, tc.days))
			if got != tc.want {
				t.Errorf("IntervalForSpan(%q, %d days) = %q, want %q", tc.requested, tc.days, got, tc.want)
			}
			if got == tc.requested && tc.requested == "fortnight" {
				return
			}
			if err := ValidateIntervalSpan(got, start, start.AddDate(0, 0, tc.days)); err != nil {
				t.Errorf("the picked interval %q still fails its own cap: %v", got, err)
			}
		})
	}
}

// TestLongRangeInterval (PUL-17): the long-range grain is exactly what IntervalForSpan picks for a
// range past the day grain's cap, from any finer request, and nothing for a range the day grain
// covers — the one function the per-day-state shared build (which grain to merge) and the dashboard
// route (which week/month request it admits) both read, so the two cannot disagree. Spans are in
// ValidateIntervalSpan's own measure (whole days of end - start).
func TestLongRangeInterval(t *testing.T) {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		days int
		want string
	}{
		{30, ""}, {366, ""}, {367, "week"}, {400, "week"}, {1098, "week"}, {1099, "month"}, {3660, "month"},
	} {
		end := start.AddDate(0, 0, tc.days)
		if got := LongRangeInterval(start, end); got != tc.want {
			t.Errorf("LongRangeInterval over %d days = %q, want %q", tc.days, got, tc.want)
		}
		if tc.want == "" {
			continue
		}
		for _, req := range []string{"minute", "hour", "day"} {
			if got := IntervalForSpan(req, start, end); got != tc.want {
				t.Errorf("over %d days IntervalForSpan(%s) = %q, want the long-range grain %q", tc.days, req, got, tc.want)
			}
		}
	}
}
