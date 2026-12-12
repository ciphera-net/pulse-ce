//go:build !community

package api

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestSiteTrafficReadsTheLastThirtyWholeDays: the window is the site's last 30 whole days in its own timezone (the day
// before now's back, so today's partial day is never in it), pageviews come from the range's stats and custom events
// are what Pulse measured of every goals-card row, summed.
func TestSiteTrafficReadsTheLastThirtyWholeDays(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	site := &database.Site{ID: "site-1", Domain: "example.com", Timezone: "Europe/Brussels"}
	// 7 November 00:30 in Brussels is still 6 November 23:30 UTC: the site's today is the 7th.
	now := time.Date(2026, 11, 6, 23, 30, 0, 0, time.UTC)
	f := newFakeReportStore(t, loc, time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC))
	wantStart := time.Date(2026, 10, 8, 0, 0, 0, 0, loc)
	// The 6th's last instant in Brussels (CET since 25 October, so 22:59:59.999999 UTC): 8 October to 6 November is
	// 30 days, and the 7th, the site's today, is not read.
	wantEnd := time.Date(2026, 11, 7, 0, 0, 0, 0, loc).Add(-time.Microsecond)
	f.curStart = wantStart
	f.goalsCur = []*database.GoalCountStat{
		{EventName: "download", Count: 900, NativeCount: 900},
		{EventName: "signup", Count: 486, NativeCount: 86}, // 400 of them imported
		{EventName: "newsletter", Count: 20},               // imported only
	}

	got, err := siteTraffic(context.Background(), f, site, 30, now)
	if err != nil {
		t.Fatal(err)
	}
	if f.calls["stats"] != 1 || f.calls["goals"] != 1 {
		t.Fatalf("calls %v: one stats read and one goals read, both starting at Brussels' 8 October 00:00", f.calls)
	}
	for _, read := range []string{"stats", "goals"} {
		if end := f.curEnds[read]; !end.Equal(wantEnd) {
			t.Errorf("the %s read ends at %v, want %v (the last whole day before the site's today)", read, end.UTC(), wantEnd.UTC())
		}
	}
	if got.Pageviews != 41860 || got.CustomEvents != 900+86 {
		t.Errorf("traffic %+v, want 41860 pageviews and 986 custom events (what Pulse measured of every name)", got)
	}
	if _, err := siteTraffic(context.Background(), f, site, 0, now); err == nil {
		t.Error("a window of 0 days was read")
	}
	f.goalsCur, f.cur = nil, nil
	if got, err := siteTraffic(context.Background(), f, site, 30, now); err != nil || got.Pageviews != 0 || got.CustomEvents != 0 {
		t.Errorf("nothing measured: %+v %v, want zeros", got, err)
	}
}
