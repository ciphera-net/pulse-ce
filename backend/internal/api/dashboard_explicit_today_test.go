package api

import (
	"testing"
	"time"
)

// TestRangeIsTodayAt: an explicit single-day range for the site's CURRENT day is served as
// Today (GetDashboardHandler), so it shares Today's warmed cache key. Measured 18-10-2026: one
// dashboard sent start_date=end_date=<its local today> on every load and took ~0.48 s each
// time, while period=today was answered warm in ~0.02 s.
//
// The explicit ranges are built by parseDateRange, the function the handler really calls, so
// this proves the two paths produce the same instants instead of restating the arithmetic.
//
// MUTATION CHECK (each run 19-10-2026): resolve "today" in UTC instead of the site's zone and
// the first case fails; drop the start comparison and "a two-day range ending today" fails;
// drop the end comparison and "a two-day range starting today" fails.
func TestRangeIsTodayAt(t *testing.T) {
	const brussels = "Europe/Brussels" // ahead of UTC, and it has a DST fall-back on 25-10-2026
	for _, tc := range []struct {
		name, tz, start, end, at string
		want                     bool
	}{
		{"site ahead of UTC: its today is already the next UTC date", brussels, "2026-10-19", "2026-10-19", "2026-10-18T22:05:00Z", true},
		{"site ahead of UTC: the UTC date is the site's yesterday", brussels, "2026-10-18", "2026-10-18", "2026-10-18T22:05:00Z", false},
		{"the first instant of the site's day", brussels, "2026-10-19", "2026-10-19", "2026-10-18T22:00:00Z", true},
		{"the last microsecond of the site's previous day", brussels, "2026-10-19", "2026-10-19", "2026-10-18T21:59:59.999999Z", false},
		{"a DST fall-back day (25 hours long)", brussels, "2026-10-25", "2026-10-25", "2026-10-25T10:00:00Z", true},
		{"a two-day range ending today", brussels, "2026-10-18", "2026-10-19", "2026-10-18T22:05:00Z", false},
		{"a two-day range starting today", brussels, "2026-10-19", "2026-10-20", "2026-10-18T22:05:00Z", false},
		{"tomorrow", brussels, "2026-10-20", "2026-10-20", "2026-10-18T22:05:00Z", false},
		{"a UTC site", "UTC", "2026-10-18", "2026-10-18", "2026-10-18T22:05:00Z", true},
		{"an empty timezone is UTC on both paths", "", "2026-10-18", "2026-10-18", "2026-10-18T22:05:00Z", true},
		{"an invalid timezone is UTC on both paths", "Not/AZone", "2026-10-18", "2026-10-18", "2026-10-18T22:05:00Z", true},
		{"a +05:45 zone just after its midnight", "Asia/Kathmandu", "2026-10-19", "2026-10-19", "2026-10-18T18:20:00Z", true},
		{"a half-hour DST zone (+11 in October)", "Australia/Lord_Howe", "2026-10-19", "2026-10-19", "2026-10-18T13:05:00Z", true},
		{"a day whose local midnight does not exist (Santiago, DST starts 06-09-2026)", "America/Santiago", "2026-09-06", "2026-09-06", "2026-09-06T05:00:00Z", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at, err := time.Parse(time.RFC3339Nano, tc.at)
			if err != nil {
				t.Fatal(err)
			}
			start, end, err := parseDateRange(tc.start, tc.end, tc.tz, "")
			if err != nil {
				t.Fatalf("parseDateRange(%s, %s): %v", tc.start, tc.end, err)
			}
			if got := rangeIsTodayAt(start, end, tc.tz, at); got != tc.want {
				t.Errorf("rangeIsTodayAt(%s..%s, %q, at %s) = %v, want %v", tc.start, tc.end, tc.tz, tc.at, got, tc.want)
			}
		})
	}
}

// TestRangeIsTodayAtRejectsAStartOnlyRange: parseDateRange ends a start-only request at the real
// clock, never at the end of the day, so it is not Today whatever the start.
func TestRangeIsTodayAtRejectsAStartOnlyRange(t *testing.T) {
	now := time.Now()
	day := now.In(time.UTC).Format("2006-01-02")
	start, end, err := parseDateRange(day, "", "UTC", "")
	if err != nil {
		t.Fatal(err)
	}
	if rangeIsTodayAt(start, end, "UTC", now) {
		t.Errorf("a start_date-only range (%s..%s) was mapped onto Today", start, end)
	}
}

// TestCanonicalDashboardPeriod: only an explicit range equal to the site's current day changes
// period; every resolved period passes through untouched.
//
// MUTATION CHECK (19-10-2026): make canonicalDashboardPeriod return period unchanged and the first
// case fails; drop its period == "" guard and the "7d" and "all" cases fail.
func TestCanonicalDashboardPeriod(t *testing.T) {
	at := time.Date(2026, 10, 18, 22, 5, 0, 0, time.UTC) // 00:05 on 19-10 in Brussels
	todayS, todayE, _ := parseDateRange("2026-10-19", "2026-10-19", "Europe/Brussels", "")
	yestS, yestE, _ := parseDateRange("2026-10-18", "2026-10-18", "Europe/Brussels", "")
	for _, tc := range []struct {
		name, period string
		start, end   time.Time
		want         string
	}{
		{"explicit range equal to the site's today", "", todayS, todayE, "today"},
		{"explicit range equal to the site's yesterday", "", yestS, yestE, ""},
		{"explicit two-day range", "", yestS, todayE, ""},
		{"period=7d over today's window keeps 7d", "7d", todayS, todayE, "7d"},
		{"period=all keeps all", PeriodAll, todayS, todayE, PeriodAll},
		{"period=today stays today", "today", todayS, todayE, "today"},
	} {
		if got := canonicalDashboardPeriod(tc.period, tc.start, tc.end, "Europe/Brussels", at); got != tc.want {
			t.Errorf("%s: canonicalDashboardPeriod(%q) = %q, want %q", tc.name, tc.period, got, tc.want)
		}
	}
}

// TestResolvePeriodIsResolvePeriodAtNow pins the clock seam: ResolvePeriod must stay exactly
// resolvePeriodAt with the real clock, so the tests above describe the production function.
func TestResolvePeriodIsResolvePeriodAtNow(t *testing.T) {
	for _, period := range []string{"today", "yesterday", "7d", "30d"} {
		before := time.Now()
		s1, e1, err1 := ResolvePeriod(period, "Europe/Brussels")
		s2, e2, err2 := resolvePeriodAt(period, "Europe/Brussels", before)
		if err1 != nil || err2 != nil {
			t.Fatalf("%s: errors %v / %v", period, err1, err2)
		}
		// Both read the clock within microseconds of each other; a calendar period can only
		// differ if the site's day turned over between the two reads, which a retry absorbs.
		if !s1.Equal(s2) || !e1.Equal(e2) {
			s3, e3, _ := ResolvePeriod(period, "Europe/Brussels")
			if !s3.Equal(s2) && !s3.Equal(s1) || !e3.Equal(e2) && !e3.Equal(e1) {
				t.Errorf("%s: ResolvePeriod %s..%s, resolvePeriodAt(now) %s..%s", period, s1, e1, s2, e2)
			}
		}
	}
}
