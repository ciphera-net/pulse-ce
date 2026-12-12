package database_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The Visitors page in beta (PUL-85, 20-11-2026): the scoped list (the dashboard's filter, the quick tabs, the sort by
// the site's own events), each row's day for the marks, the strip and a visit's campaign, on ClickHouse as the
// restricted pulse_dashboard user. The oracle is the roster's own reads: every scoped row's figures equal the
// per-day-state roster's row for the same visitor, and the strip's equal the sums of the roster's rows and of the
// visits list's durations. One identity is one session-day, as in production since 27-10-2026 (visitor_id is NULL on
// every row), so nothing depends on two days sharing a month.
//
// The fixture, over two closed days (state) and today (raw):
//
//	s1 today  BE desktop  4 pageviews in 2 visits, signup (named), add_to_cart, outbound_link; the first pageview tagged
//	s2 d1     NL mobile   2 pageviews, add_to_cart
//	s3 d2     BE desktop  1 pageview, purchase (named)
//	s4 today  DE desktop  1 pageview, pulse_click, 404
func TestVisitorScopedReadsOnClickHouse(t *testing.T) {
	chAddr(t)
	c, siteID := rrSetup(t)
	ctx := context.Background()
	d2, d1, today := rrDayStart(2), rrDayStart(1), rrDayStart(0)
	base := rrTodayTS(5 * time.Hour)
	off := func(m int) time.Time { return base.Add(time.Duration(m) * time.Minute) }
	s1, s2, s3, s4 := hexKey("s1"), hexKey("s2"), hexKey("s3"), hexKey("s4")
	ev := func(e rrEvent) { rrSeedEvent(t, c, siteID, e) }

	ev(rrEvent{sessionID: s1, path: "/", country: "BE", deviceType: "desktop", utmSource: "newsletter", utmCampaign: "autumn", ts: off(0), engagedDuration: rrF64(30)})
	ev(rrEvent{sessionID: s1, eventName: "signup", path: "/", country: "BE", ts: off(1)})
	ev(rrEvent{sessionID: s1, path: "/pricing", country: "BE", ts: off(2), engagedDuration: rrF64(20)})
	ev(rrEvent{sessionID: s1, eventName: "add_to_cart", path: "/pricing", country: "BE", ts: off(3)})
	ev(rrEvent{sessionID: s1, eventName: "outbound_link", path: "/pricing", country: "BE", ts: off(4)})
	ev(rrEvent{sessionID: s1, path: "/blog", country: "BE", ts: off(45)})
	ev(rrEvent{sessionID: s1, path: "/blog/x", country: "BE", ts: off(46), engagedDuration: rrF64(12)})
	ev(rrEvent{sessionID: s2, path: "/", country: "NL", deviceType: "mobile", ts: d1.Add(9 * time.Hour), engagedDuration: rrF64(10)})
	ev(rrEvent{sessionID: s2, eventName: "add_to_cart", path: "/", country: "NL", deviceType: "mobile", ts: d1.Add(9*time.Hour + time.Minute)})
	ev(rrEvent{sessionID: s2, path: "/shop", country: "NL", deviceType: "mobile", ts: d1.Add(9*time.Hour + 2*time.Minute)})
	ev(rrEvent{sessionID: s3, path: "/", country: "BE", ts: d2.Add(10 * time.Hour)})
	ev(rrEvent{sessionID: s3, eventName: "purchase", path: "/", country: "BE", ts: d2.Add(10*time.Hour + time.Minute)})
	ev(rrEvent{sessionID: s4, path: "/", country: "DE", ts: off(60)})
	ev(rrEvent{sessionID: s4, eventName: "pulse_click", path: "/", country: "DE", ts: off(61)})
	ev(rrEvent{sessionID: s4, eventName: "404", path: "/", country: "DE", ts: off(62)})
	vsLoadAndBuild(t, c, siteID, rrTZ, rrLoc, []time.Time{d2, d1})
	for _, g := range [][2]string{{"Signups", "signup"}, {"Purchases", "purchase"}} {
		if _, err := c.CreateGoal(ctx, siteID, g[0], g[1]); err != nil {
			t.Fatalf("name %s: %v", g[1], err)
		}
	}
	named, err := c.NamedEventNames(ctx, siteID)
	if err != nil || len(named) != 2 || named[0] != "purchase" || named[1] != "signup" {
		t.Fatalf("NamedEventNames = %v (%v), want [purchase signup]", named, err)
	}

	cc := vsStateClient(t)
	database.SetVisitorScopedArms(cc.VisitorScopedArms(30*time.Second, 2*time.Second, 10_000_000))
	t.Cleanup(func() { database.SetVisitorScopedArms(nil) })
	tagged := analytics.WithSurface(ctx, database.CHVisitorsSurface)
	start, end := d2, rrLiveEnd(today)
	list := func(p database.VisitorListParams) ([]database.VisitorListRow, int) {
		t.Helper()
		p.SiteID, p.Timezone, p.Start, p.End, p.Page, p.PageSize = siteID, rrTZ, start, end, 1, 50
		if p.Sort == "" {
			p.Sort = "last_seen"
		}
		rows, total, err := c.ListVisitors(tagged, p)
		if err != nil {
			t.Fatalf("ListVisitors(%+v): %v", p, err)
		}
		return rows, total
	}
	keysOf := func(rows []database.VisitorListRow) map[string]bool {
		out := map[string]bool{}
		for _, r := range rows {
			out[r.VisitorKey] = true
		}
		return out
	}

	// The oracle: the per-day-state roster, unscoped.
	roster, total := list(database.VisitorListParams{})
	if total != 4 || len(roster) != 4 {
		t.Fatalf("roster: %d rows of %d, want 4", len(roster), total)
	}
	byKey := map[string]database.VisitorListRow{}
	for _, r := range roster {
		byKey[r.VisitorKey] = r
	}
	if r := byKey[s1]; r.Pageviews != 4 || r.Visits != 2 || r.Events != 3 {
		t.Fatalf("roster s1 = %+v, want 4 pageviews, 2 visits, 3 events", r)
	}

	// The sort by own events reads every visitor through the scoped statement: the same figures as the roster, its own
	// events beside them, and the order own events desc, then key.
	own, total := list(database.VisitorListParams{Sort: "own_events", Order: "desc"})
	wantOrder := []string{s1, s2, s3, s4}
	wantOwn := map[string]int{s1: 2, s2: 1, s3: 1, s4: 0}
	if total != 4 || len(own) != 4 {
		t.Fatalf("own events: %d rows of %d, want 4", len(own), total)
	}
	for i, r := range own {
		ro := byKey[r.VisitorKey]
		if r.VisitorKey != wantOrder[i] || r.OwnEvents == nil || *r.OwnEvents != wantOwn[r.VisitorKey] {
			t.Errorf("own events row %d = %s with %v own events, want %s with %d", i, r.VisitorKey, r.OwnEvents, wantOrder[i], wantOwn[wantOrder[i]])
		}
		if r.Visits != ro.Visits || r.Pageviews != ro.Pageviews || r.Events != ro.Events || r.Month != ro.Month ||
			!r.FirstSeen.Equal(ro.FirstSeen) || !r.LastSeen.Equal(ro.LastSeen) {
			t.Errorf("%s: scoped %+v, roster %+v: the figures differ", r.VisitorKey, r, ro)
		}
	}

	// The quick tabs: Converted counts the NAMED events only (s2's add_to_cart is not one).
	for _, tc := range []struct {
		only database.VisitorOnly
		want []string
	}{
		{database.VisitorOnlyConverted, []string{s1, s3}},
		{database.VisitorOnlyWentOn, []string{s1, s2}},
		{database.VisitorOnlyOnePage, []string{s3, s4}},
	} {
		rows, total := list(database.VisitorListParams{Only: tc.only, Named: named})
		got := keysOf(rows)
		if total != len(tc.want) || len(got) != len(tc.want) || !got[tc.want[0]] || !got[tc.want[1]] {
			t.Errorf("only=%s: %v (total %d), want %v", tc.only, got, total, tc.want)
		}
	}
	if rows, total := list(database.VisitorListParams{Only: database.VisitorOnlyConverted}); total != 0 || len(rows) != 0 {
		t.Errorf("only=converted with no named events: %d rows (total %d), want none", len(rows), total)
	}

	// The dashboard's filter: a dimension, Match any, an event condition and its negation.
	be := database.DimensionFilter{Dimension: "country", Operator: "is", Values: []string{"BE"}}
	mobile := database.DimensionFilter{Dimension: "device", Operator: "is", Values: []string{"mobile"}}
	for _, tc := range []struct {
		label string
		pf    database.PageFilters
		want  map[string]bool
	}{
		{"country is BE", database.PageFilters{Dimensions: []database.DimensionFilter{be}}, map[string]bool{s1: true, s3: true}},
		{"BE or mobile", database.PageFilters{Dimensions: []database.DimensionFilter{be, mobile}, Any: true}, map[string]bool{s1: true, s2: true, s3: true}},
		{"BE and mobile", database.PageFilters{Dimensions: []database.DimensionFilter{be, mobile}}, map[string]bool{}},
		{"did signup", database.PageFilters{Events: []database.EventCondition{{Events: []string{"signup"}, Match: database.EventMatchIs}}}, map[string]bool{s1: true}},
		{"did not signup", database.PageFilters{Events: []database.EventCondition{{Events: []string{"signup"}, Match: database.EventMatchIs, Negate: true}}}, map[string]bool{s2: true, s3: true, s4: true}},
	} {
		rows, total := list(database.VisitorListParams{Filters: tc.pf})
		got := keysOf(rows)
		ok := total == len(tc.want) && len(got) == len(tc.want)
		for k := range tc.want {
			ok = ok && got[k]
		}
		if !ok {
			t.Errorf("%s: %v (total %d), want %v", tc.label, got, total, tc.want)
		}
		for _, r := range rows {
			if ro := byKey[r.VisitorKey]; r.Pageviews != ro.Pageviews || r.Visits != ro.Visits {
				t.Errorf("%s: %s scoped %d pageviews / %d visits, roster %d / %d", tc.label, r.VisitorKey, r.Pageviews, r.Visits, ro.Pageviews, ro.Visits)
			}
		}
	}

	// Each row's day: its visits in order, each its steps in the trail's order, and its own events.
	from, to, _ := database.VisitorDaySpan(roster)
	keys := []string{s1, s2, s3, s4}
	days, err := c.VisitorDays(tagged, siteID, keys, from, to)
	if err != nil {
		t.Fatalf("VisitorDays: %v", err)
	}
	d := days[s1]
	if d.OwnEvents != 2 || len(d.Visits) != 2 || len(d.Visits[0].Steps) != 5 || len(d.Visits[1].Steps) != 2 {
		t.Fatalf("s1's day = %+v, want 2 own events, a visit of 5 steps then one of 2", d)
	}
	wantNames := []string{"pageview", "signup", "pageview", "add_to_cart", "outbound_link"}
	for i, s := range d.Visits[0].Steps {
		if s.EventName != wantNames[i] {
			t.Errorf("s1's first visit, step %d = %s, want %s", i, s.EventName, wantNames[i])
		}
	}
	if s := d.Visits[0].Steps[0]; s.Path == nil || *s.Path != "/" || s.Type != "pageview" {
		t.Errorf("s1's first step = %+v, want the pageview of /", s)
	}
	if d4 := days[s4]; d4.OwnEvents != 0 || len(d4.Visits) != 1 || len(d4.Visits[0].Steps) != 3 {
		t.Errorf("s4's day = %+v, want no own events and one visit of 3 steps", d4)
	}
	if len(days) != 4 {
		t.Errorf("days for %d keys, want 4", len(days))
	}

	// The strip, against the roster's rows and the visits list's durations.
	seconds := func(ks ...string) float64 {
		var sum float64
		for _, k := range ks {
			visits, _, err := c.ListVisitorVisits(tagged, siteID, rrTZ, k, start, end, 1, 100)
			if err != nil {
				t.Fatalf("ListVisitorVisits(%s): %v", k, err)
			}
			for _, v := range visits {
				if v.DurationSeconds != nil {
					sum += *v.DurationSeconds
				}
			}
		}
		return sum
	}
	summary := func(pf database.PageFilters, named []string) database.VisitorSummary {
		t.Helper()
		s, err := c.VisitorSummary(tagged, database.VisitorScopedQuery{SiteID: siteID, Timezone: rrTZ, Start: start, End: end, Filters: pf, Named: named})
		if err != nil {
			t.Fatalf("VisitorSummary(%+v): %v", pf, err)
		}
		return s
	}
	near := func(a *float64, b float64) bool { return a != nil && *a-b < 1e-6 && b-*a < 1e-6 }
	all := summary(database.PageFilters{}, named)
	if all.Visitors != 4 || all.Pageviews != 8 || all.Visits != 5 || all.Converted == nil || *all.Converted != 2 || !near(all.Seconds, seconds(s1, s2, s3, s4)) {
		t.Errorf("summary = %+v (seconds %v), want 4 visitors, 8 pageviews, 5 visits, 2 converted, %v seconds", all, all.Seconds, seconds(s1, s2, s3, s4))
	}
	beOnly := summary(database.PageFilters{Dimensions: []database.DimensionFilter{be}}, named)
	if beOnly.Visitors != 2 || beOnly.Pageviews != 5 || beOnly.Visits != 3 || beOnly.Converted == nil || *beOnly.Converted != 2 || !near(beOnly.Seconds, seconds(s1, s3)) {
		t.Errorf("summary, country is BE = %+v, want 2 visitors, 5 pageviews, 3 visits, 2 converted, %v seconds", beOnly, seconds(s1, s3))
	}
	if s := summary(database.PageFilters{}, nil); s.Converted != nil || s.Visitors != 4 {
		t.Errorf("summary with no named events = %+v, want Converted nil", s)
	}
	if s := summary(database.PageFilters{Dimensions: []database.DimensionFilter{be}}, nil); s.Converted != nil {
		t.Errorf("filtered summary with no named events = %+v, want Converted nil", s)
	}

	// A visit's campaign: the first pageview's tags, keyed as the visits list keys the visit.
	campaigns, err := c.VisitCampaigns(tagged, siteID, s1, start, end)
	if err != nil {
		t.Fatalf("VisitCampaigns: %v", err)
	}
	visits, _, err := c.ListVisitorVisits(tagged, siteID, rrTZ, s1, start, end, 1, 100)
	if err != nil || len(visits) != 2 {
		t.Fatalf("ListVisitorVisits(s1) = %d visits (%v), want 2", len(visits), err)
	}
	first := visits[0].VisitKey
	if visits[1].StartedAt.Before(visits[0].StartedAt) {
		first = visits[1].VisitKey
	}
	got, ok := campaigns[first]
	if !ok || len(campaigns) != 1 || got.Source == nil || *got.Source != "newsletter" || got.Campaign == nil || *got.Campaign != "autumn" || got.Medium != nil {
		t.Errorf("campaigns = %+v, want only %s with newsletter / autumn and no medium", campaigns, first)
	}

	// The guard: over the scan budget a scoped read is refused with the dashboard's ErrTooManyRows (a 422); the
	// unscoped strip, which reads per-day state and the open day only, is not guarded.
	database.SetVisitorScopedArms(cc.VisitorScopedArms(30*time.Second, 2*time.Second, 1))
	if _, _, err := c.ListVisitors(tagged, database.VisitorListParams{SiteID: siteID, Timezone: rrTZ, Start: start, End: end,
		Sort: "own_events", Order: "desc", Page: 1, PageSize: 50}); !errors.Is(err, chdash.ErrTooManyRows) {
		t.Errorf("scoped list over the budget: %v, want ErrTooManyRows", err)
	}
	if _, err := c.VisitorSummary(tagged, database.VisitorScopedQuery{SiteID: siteID, Timezone: rrTZ, Start: start, End: end,
		Filters: database.PageFilters{Dimensions: []database.DimensionFilter{be}}}); !errors.Is(err, chdash.ErrTooManyRows) {
		t.Errorf("scoped summary over the budget: %v, want ErrTooManyRows", err)
	}
	if s, err := c.VisitorSummary(tagged, database.VisitorScopedQuery{SiteID: siteID, Timezone: rrTZ, Start: start, End: end}); err != nil || s.Visitors != 4 {
		t.Errorf("unscoped summary with a tiny budget = %+v, %v; want it answered", s, err)
	}
}
