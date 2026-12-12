package chdash

import (
	"testing"
	"time"
)

// TestWeekMonthBucketStartAndNext pins the pure date-arithmetic weekMonthBucketStart/
// weekMonthBucketNext use to generate the expected bucket grid in mergeSeriesWeekMonth's own
// zero-fill pass — no ClickHouse or Postgres needed, so this runs even when both are
// unavailable. Four things matter: the week bucket is Monday-anchored (Postgres's
// DATE_TRUNC('week', ...) ISO default), the month bucket is the 1st, a date already ON a
// boundary stays put, and stepping forward crosses Brussels' 2026 DST transitions by a REAL
// calendar week/month rather than a fixed 7×24h/30×24h duration.
func TestWeekMonthBucketStartAndNext(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	mustDate := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, loc) }

	t.Run("week: Monday-anchored, mid-week date rounds back", func(t *testing.T) {
		// 25-10-2026 is the fall-back Sunday itself — its own week starts the preceding Monday.
		got := weekMonthBucketStart(mustDate(2026, time.October, 25).Add(14*time.Hour), "week", loc)
		want := mustDate(2026, time.October, 19)
		if !got.Equal(want) {
			t.Errorf("got %s, want %s", got, want)
		}
	})
	t.Run("week: a date already on the Monday boundary stays put", func(t *testing.T) {
		got := weekMonthBucketStart(mustDate(2026, time.October, 19), "week", loc)
		want := mustDate(2026, time.October, 19)
		if !got.Equal(want) {
			t.Errorf("got %s, want %s", got, want)
		}
	})
	t.Run("week: a Sunday belongs to the week that started the preceding Monday", func(t *testing.T) {
		got := weekMonthBucketStart(mustDate(2026, time.November, 1), "week", loc)
		want := mustDate(2026, time.October, 26)
		if !got.Equal(want) {
			t.Errorf("got %s, want %s", got, want)
		}
	})
	t.Run("month: any day rounds back to the 1st", func(t *testing.T) {
		got := weekMonthBucketStart(mustDate(2026, time.October, 28).Add(23*time.Hour), "month", loc)
		want := mustDate(2026, time.October, 1)
		if !got.Equal(want) {
			t.Errorf("got %s, want %s", got, want)
		}
	})
	t.Run("week next: steps a real calendar week across the fall-back transition", func(t *testing.T) {
		got := weekMonthBucketNext(mustDate(2026, time.October, 19), "week")
		want := mustDate(2026, time.October, 26)
		if !got.Equal(want) {
			t.Errorf("got %s, want %s", got, want)
		}
		// The two Mondays are a real 7×24h apart in UTC terms EXCEPT across the fall-back, where
		// the local wall-clock week is 7 days but the elapsed absolute time is 7 days + 1 hour —
		// AddDate (calendar, not duration) must still land on the right LOCAL midnight.
		if got.Hour() != 0 || got.Minute() != 0 {
			t.Errorf("week-next across the fall-back must still land on local midnight, got %s", got)
		}
	})
	t.Run("month next: steps a real calendar month regardless of day count", func(t *testing.T) {
		got := weekMonthBucketNext(mustDate(2026, time.October, 1), "month")
		want := mustDate(2026, time.November, 1)
		if !got.Equal(want) {
			t.Errorf("got %s, want %s", got, want)
		}
	})
}
