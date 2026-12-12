package daystatebuilder

import (
	"testing"
	"time"
)

func TestStaleAgeMeasuresFromThePreviousBuildNotMidnight(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Tbilisi")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 5, 11, 30, 0, 0, loc) // 11.5 h into the site-local day
	today := time.Date(2026, 10, 5, 0, 0, 0, 0, loc)
	yesterday := today.AddDate(0, 0, -1)

	cases := []struct {
		name      string
		lastBuilt time.Time
		built     bool
		day       time.Time
		want      time.Duration
	}{
		// The open day rebuilt 35 s ago is 35 s stale, not 11.5 h (time since midnight).
		{"open day, built 35 s ago", now.Add(-35 * time.Second), true, today, 35 * time.Second},
		{"closed day, built 4 min ago", now.Add(-4 * time.Minute), true, yesterday, 4 * time.Minute},
		{"open day never built: since its start", time.Time{}, false, today, 11*time.Hour + 30*time.Minute},
		{"closed day never built: since its close", time.Time{}, false, yesterday, 11*time.Hour + 30*time.Minute},
		{"build stamped in the future: zero", now.Add(time.Second), true, today, 0},
	}
	for _, c := range cases {
		if got := staleAge(c.lastBuilt, c.built, c.day, loc, now); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
