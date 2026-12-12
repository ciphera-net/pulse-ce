package api

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestSiteMomentsReaderReadsAsTheReportsConsumer: every read the best-day and milestone emails make is marked as the
// growth reports' consumer (since Postgres events was retired, an unmarked read is refused in production, and a fake
// store never routes, so only the mark can be checked here); the range read covers the days asked in the site's own
// timezone, once; a day's sources are that day's.
func TestSiteMomentsReaderReadsAsTheReportsConsumer(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	site := &database.Site{ID: "site-1", Domain: "example.com", Timezone: "Europe/Brussels", CreatedAt: time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)}
	f := newFakeReportStore(t, loc, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	f.referrers = []*database.TopReferrer{{Referrer: "Google", Visitors: 9}}
	s := newYearRecordingStore(f)
	r := SiteMomentsReader{Store: s}

	total, err := r.VisitorsBetween(context.Background(), site, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), day)
	if err != nil {
		t.Fatal(err)
	}
	if total != 17240 {
		t.Errorf("total %d, want the range read's visitors", total)
	}
	if got := s.ranges["stats"]; len(got) != 1 || !got[0][0].Equal(time.Date(2026, 8, 31, 22, 0, 0, 0, time.UTC)) ||
		!got[0][1].Equal(time.Date(2026, 11, 26, 22, 59, 59, 999999000, time.UTC)) {
		t.Errorf("one range read, 1 September 00:00 to 26 November's end in Brussels: %v", got)
	}
	srcs, err := r.DaySources(context.Background(), site, day)
	if err != nil || len(srcs) != 1 || srcs[0].Referrer != "Google" {
		t.Errorf("sources %+v %v", srcs, err)
	}
	if got := s.ranges["referrers"]; len(got) != 1 || !got[0][0].Equal(time.Date(2026, 11, 25, 23, 0, 0, 0, time.UTC)) {
		t.Errorf("the day's sources over the day alone: %v", got)
	}
	if _, _, err := r.DayVisitors(context.Background(), site, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), day); err != nil {
		t.Fatal(err)
	}
	if len(s.consumers["series"]) == 0 {
		t.Fatal("the day series was not read")
	}
	for read, marks := range s.consumers {
		for _, m := range marks {
			if m != CHReportsSurface {
				t.Errorf("%s ran under consumer %q, want the reports surface", read, m)
			}
		}
	}
}
