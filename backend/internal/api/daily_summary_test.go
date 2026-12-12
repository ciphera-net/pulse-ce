package api

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
)

// TestDailySiteNumbersReadsTheDayAndTheSameWeekdayBefore: the day is midnight to its last microsecond in the SITE's
// timezone, compared with the same weekday a week before (never the day before), each one range read; the lists are
// the day's own.
func TestDailySiteNumbersReadsTheDayAndTheSameWeekdayBefore(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC) // a Wednesday
	site := &database.Site{ID: "site-1", Domain: "example.com", Timezone: "Europe/Brussels"}
	f := newFakeReportStore(t, loc, day)
	f.pages = []*database.TopPage{{Path: "/"}, {Path: "/a"}, {Path: "/b"}, {Path: "/c"}}
	f.referrers = []*database.TopReferrer{{Referrer: "Google", Visitors: 9}, {Referrer: "Direct", Visitors: 4}}
	s := newYearRecordingStore(f)

	got, err := dailySiteNumbers(context.Background(), s, site, day)
	if err != nil {
		t.Fatal(err)
	}
	cur := [2]time.Time{time.Date(2026, 11, 24, 23, 0, 0, 0, time.UTC), time.Date(2026, 11, 25, 22, 59, 59, 999999000, time.UTC)}
	prev := [2]time.Time{time.Date(2026, 11, 17, 23, 0, 0, 0, time.UTC), time.Date(2026, 11, 18, 22, 59, 59, 999999000, time.UTC)}
	utc := func(r [2]time.Time) [2]time.Time { return [2]time.Time{r[0].UTC(), r[1].UTC()} }
	ranges := s.ranges["stats"]
	if len(ranges) != 2 {
		t.Fatalf("stats read %d times, want the day and the same weekday a week before: %v", len(ranges), ranges)
	}
	seen := map[[2]time.Time]bool{utc(ranges[0]): true, utc(ranges[1]): true}
	if !seen[cur] || !seen[prev] {
		t.Errorf("ranges %v, want Wednesday 25 in Brussels (%v) and Wednesday 18 (%v)", ranges, cur, prev)
	}
	if got.Visitors != 17240 || got.Pageviews != 41860 || got.VisitorsPrevious != 12493 || got.PageviewsPrevious != 29688 {
		t.Errorf("both days' totals: %+v", got)
	}
	for _, read := range []string{"pages", "referrers"} {
		if r := s.ranges[read]; len(r) != 1 || utc(r[0]) != cur {
			t.Errorf("%s read over %v, want the day alone", read, r)
		}
	}
	if !reflect.DeepEqual(got.TopPages, []string{"/", "/a", "/b"}) {
		t.Errorf("pages: %v", got.TopPages)
	}
	if want := []jobs.WeeklySource{{Referrer: "Google", Visitors: 9}, {Referrer: "Direct", Visitors: 4}}; !reflect.DeepEqual(got.TopSources, want) {
		t.Errorf("sources: %+v", got.TopSources)
	}
	for read, marks := range s.consumers {
		for _, m := range marks {
			if m != CHReportsSurface {
				t.Errorf("%s ran under consumer %q, want the reports surface", read, m)
			}
		}
	}
}
