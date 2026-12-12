package api

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
)

// TestWeeklySiteNumbersReadsBothWeeksInTheSitesTimezone: the week is Monday 00:00 to Sunday's last microsecond in the
// SITE's timezone, the week before likewise, and the lists are the week's own.
func TestWeeklySiteNumbersReadsBothWeeksInTheSitesTimezone(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	week := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	site := &database.Site{ID: "site-1", Domain: "example.com", Timezone: "Europe/Brussels"}
	f := newFakeReportStore(t, loc, week)
	f.referrers = []*database.TopReferrer{{Referrer: "Google", Visitors: 9}, {Referrer: "Direct", Visitors: 4}, {Referrer: "a.example", Visitors: 2}, {Referrer: "b.example", Visitors: 1}}
	f.pages = []*database.TopPage{{Path: "/"}, {Path: "/a"}, {Path: "/b"}, {Path: "/c"}}

	got, err := weeklySiteNumbers(context.Background(), f, site, week)
	if err != nil {
		t.Fatal(err)
	}
	if start, _ := reportInstants(week, week, loc); !start.Equal(time.Date(2026, 11, 1, 23, 0, 0, 0, time.UTC)) || !f.curStart.Equal(start) {
		t.Fatalf("the week starts at Brussels' Monday 00:00 (23:00 UTC on Sunday): %s", start)
	}
	if got.Visitors != 17240 || got.Pageviews != 41860 || got.VisitorsPrevious != 12493 || got.PageviewsPrevious != 29688 {
		t.Errorf("both weeks' totals: %+v", got)
	}
	if f.calls["stats"] != 1 || f.calls["prev stats"] != 1 {
		t.Errorf("one range read per week: %v", f.calls)
	}
	if !reflect.DeepEqual(got.TopPages, []string{"/", "/a", "/b"}) {
		t.Errorf("pages: %v", got.TopPages)
	}
	// Sources come back as stored, every row read (the job merges them by name before taking three).
	want := []jobs.WeeklySource{{Referrer: "Google", Visitors: 9}, {Referrer: "Direct", Visitors: 4}, {Referrer: "a.example", Visitors: 2}, {Referrer: "b.example", Visitors: 1}}
	if !reflect.DeepEqual(got.TopSources, want) {
		t.Errorf("sources: %+v", got.TopSources)
	}
	f.referrers = nil
	for i := 0; i < weeklySummarySourceRows+2; i++ {
		f.referrers = append(f.referrers, &database.TopReferrer{Referrer: fmt.Sprintf("s%d.example", i), Visitors: 20 - i})
	}
	if got, err = weeklySiteNumbers(context.Background(), f, site, week); err != nil || len(got.TopSources) != weeklySummarySourceRows {
		t.Errorf("at most the dashboard's ten rows: %d %v", len(got.TopSources), err)
	}

	// A week with nothing measured still answers non-nil lists.
	f.pages, f.referrers = nil, nil
	got, err = weeklySiteNumbers(context.Background(), f, site, week)
	if err != nil || got.TopPages == nil || got.TopSources == nil {
		t.Errorf("empty lists, never nil: %+v %v", got, err)
	}
}
