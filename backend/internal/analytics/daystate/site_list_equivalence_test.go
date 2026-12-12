package daystate_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
)

// PULSE-236 B5 (plan §9.2): every day the site list shows must equal the dashboard's own
// single-day visitor count for that site-local day — from per-day state where the day is built,
// counted raw where it is not. Two sites in different timezones, three days each: days 1-2 built
// (served from ds_total), day 3 left unbuilt (counted raw). The oracle per day is the raw
// ClickHouse dashboard build over that one day (dsRawDashboard), itself proven equal to Postgres.
func TestSiteListVisitorsEqualsTheDashboardPerDay(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)
	cc := dsChClient(t, addr)

	brussels := mustLoc(t, "Europe/Brussels")
	newYork := mustLoc(t, "America/New_York")
	siteA, siteB := uuid.New().String(), uuid.New().String()
	a1 := time.Date(2026, 3, 11, 0, 0, 0, 0, brussels)
	b1 := time.Date(2026, 3, 11, 0, 0, 0, 0, newYork)

	dayEvents := func(d time.Time, tag string) []rawEvent {
		return []rawEvent{
			// One visitor in two sessions (counts once), one of them with two visits.
			{sessionID: tag + "-s1", visitorID: tag + "-v1", path: "/", ts: d.Add(9 * time.Hour)},
			{sessionID: tag + "-s1", visitorID: tag + "-v1", path: "/a", ts: d.Add(10 * time.Hour)},
			{sessionID: tag + "-s2", visitorID: tag + "-v1", path: "/b", ts: d.Add(12 * time.Hour)},
			// A legacy session with no visitor_id: its session id is the visitor.
			{sessionID: tag + "-s3", path: "/", ts: d.Add(13 * time.Hour)},
			// A session with a custom event only: never a visitor.
			{sessionID: tag + "-s4", visitorID: tag + "-v4", eventName: "signup", path: "/", ts: d.Add(14 * time.Hour)},
			// Excluded and convicted pageviews: never visitors.
			{sessionID: tag + "-s5", visitorID: tag + "-v5", path: "/", ts: d.Add(15 * time.Hour), excluded: true},
			{sessionID: tag + "-s6", visitorID: tag + "-v6", path: "/", ts: d.Add(16 * time.Hour), cerberusConvicted: true},
			// Just before and just after the site-local midnight: one in this day, one in the next.
			{sessionID: tag + "-s7", visitorID: tag + "-v7", path: "/", ts: d.Add(23*time.Hour + 59*time.Minute)},
		}
	}
	var evA, evB []rawEvent
	for i := 0; i < 3; i++ {
		evA = append(evA, dayEvents(a1.AddDate(0, 0, i), "a"+string(rune('0'+i)))...)
		evB = append(evB, dayEvents(b1.AddDate(0, 0, i), "b"+string(rune('0'+i)))...)
	}
	// Day 2 gains a returning visitor from day 1 in each site (per-day sets, not a running total).
	evA = append(evA, rawEvent{sessionID: "a1-ret", visitorID: "a0-v1", path: "/", ts: a1.AddDate(0, 0, 1).Add(8 * time.Hour)})
	evB = append(evB, rawEvent{sessionID: "b1-ret", visitorID: "b0-v1", path: "/", ts: b1.AddDate(0, 0, 1).Add(8 * time.Hour)})
	dsSeed(t, db, siteA, evA)
	dsSeed(t, db, siteB, evB)
	dsSetWatermark(t, db, 4000)

	// Days 1-2 built (state); day 3 deliberately not (raw).
	for i := 0; i < 2; i++ {
		buildDay(t, db, siteA, a1.AddDate(0, 0, i), brussels)
		buildDay(t, db, siteB, b1.AddDate(0, 0, i), newYork)
	}

	got, err := cc.SiteListVisitors(context.Background(), []chdash.SiteListSite{
		{SiteID: siteA, Timezone: "Europe/Brussels", Loc: brussels, Start: a1, End: a1.AddDate(0, 0, 3).Add(-time.Microsecond)},
		{SiteID: siteB, Timezone: "America/New_York", Loc: newYork, Start: b1, End: b1.AddDate(0, 0, 3).Add(-time.Microsecond)},
	}, true, "off", 2*time.Second)
	if err != nil {
		t.Fatalf("SiteListVisitors: %v", err)
	}

	for _, s := range []struct {
		id    string
		first time.Time
		loc   *time.Location
	}{{siteA, a1, brussels}, {siteB, b1, newYork}} {
		for i := 0; i < 3; i++ {
			d := s.first.AddDate(0, 0, i)
			want := dsRawDashboard(t, cc, s.id, d, d.AddDate(0, 0, 1), s.loc).Stats.Visitors
			gotN := got[s.id][d.Format("2006-01-02")]
			source := "state"
			if i == 2 {
				source = "raw"
			}
			if gotN != want {
				t.Errorf("site %s day %s (%s): site list %d, dashboard %d", s.loc, d.Format("2006-01-02"), source, gotN, want)
			}
			if want < 3 {
				t.Errorf("fixture: site %s day %s has %d visitors on the dashboard — the edges are not exercised", s.loc, d.Format("2006-01-02"), want)
			}
		}
	}
}
