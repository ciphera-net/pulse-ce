package api

import (
	"testing"
	"time"
)

// TestTodayInstantStaysInTheCurrentUTCDay pins the fixture clock the minute-series e2e tests use: a
// "today" read must contain the instant whatever the wall clock says, including just after 00:00 UTC.
//
// MUTATION CHECK: returning now.Add(-back) unconditionally fails the 00:01:47 case (it lands on
// 23:58:47 the previous day).
func TestTodayInstantStaysInTheCurrentUTCDay(t *testing.T) {
	day := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		now  time.Time
		back time.Duration
		want time.Time
	}{
		{day.Add(12 * time.Hour), 3 * time.Minute, day.Add(12*time.Hour - 3*time.Minute)},
		{day.Add(3 * time.Minute), 3 * time.Minute, day},
		{day.Add(time.Minute + 47*time.Second), 3 * time.Minute, day.Add(30 * time.Second)},
		{day.Add(time.Minute + 47*time.Second), 2 * time.Minute, day.Add(30 * time.Second)},
		{day.Add(time.Minute), 2 * time.Minute, day.Add(30 * time.Second)},
		{day.Add(24*time.Hour - time.Second), 3 * time.Minute, day.Add(24*time.Hour - time.Second - 3*time.Minute)},
		// A non-UTC now is read in UTC: 01:00:30 in UTC+1 is 00:00:30 UTC.
		{time.Date(2026, 11, 8, 1, 2, 0, 0, time.FixedZone("UTC+1", 3600)), 3 * time.Minute, day.Add(30 * time.Second)},
	} {
		got := todayInstant(tc.now, tc.back)
		if !got.Equal(tc.want) {
			t.Errorf("todayInstant(%s, %s) = %s, want %s", tc.now.Format(time.RFC3339), tc.back, got.Format(time.RFC3339), tc.want.Format(time.RFC3339))
		}
		if got.UTC().Format("2006-01-02") != tc.now.UTC().Format("2006-01-02") {
			t.Errorf("todayInstant(%s, %s) = %s is not on now's UTC day", tc.now.Format(time.RFC3339), tc.back, got.Format(time.RFC3339))
		}
		if got.After(tc.now) {
			t.Errorf("todayInstant(%s, %s) = %s is in the future", tc.now.Format(time.RFC3339), tc.back, got.Format(time.RFC3339))
		}
	}
}
