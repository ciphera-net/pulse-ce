package database_test

import (
	"context"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// The dashboard's ClickHouse build under event conditions (design: an internal note
// 15-11-2026-event-and-outbound-link-filter-design.md, sections 2.3, 6.2 and 10), through the production
// client (chdash.Client.GetDashboardCHFiltered) on rows only ClickHouse holds.
//
// The rules pinned are the ones that cannot pass by accident: "is" and "is not" split every number of the
// unfiltered build exactly (a visitor-day is wholly on one side), entry and exit pages are those visitors'
// true first and last pages, a visitor with the event and no pageview is on the Events list and not in the
// headline, an opened event's values add up to its count under the condition, and a dimension filter beside a
// condition goes through the entry/exit stage (ch_eq_visits) with the composed qualification. The oracle is
// the fixture table below, written down in Go.
// ══════════════════════════════════════════════════════════════════════════════════════════════

type ecDashRow struct {
	session, event, path, country, props string
	at                                   time.Time
}

func ecDashInsert(t *testing.T, siteID string, rows []ecDashRow) {
	t.Helper()
	ch := chRawConn(t)
	ctx := context.Background()
	for _, r := range rows {
		var props any
		if r.props != "" {
			props = r.props
		}
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events
			(id, site_id, session_id, visitor_id, event_name, path, country, device_type, browser, os, timestamp, created_at, excluded, properties, _version, _deleted)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			uuid.New().String(), siteID, r.session, r.session, r.event, r.path, r.country, "desktop", "Firefox", "Linux",
			r.at, r.at, false, props, uint64(1), uint8(0)); err != nil {
			t.Fatalf("insert %+v: %v", r, err)
		}
	}
	if err := precut.StampAhead(ctx, ch, 0); err != nil {
		t.Fatalf("watermark: %v", err)
	}
}

func ecDashBuild(t *testing.T, siteID string, start, end time.Time, dims []database.DimensionFilter, events []database.EventCondition) *database.TodayDashboard {
	t.Helper()
	cc := chClient(t)
	where, args, scope, err := chfilter.Compile(dims, "UTC")
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: start, EndDate: end, Timezone: "UTC", Loc: time.UTC,
		SeriesEnd: end, Interval: "hour", Limit: 50, CountryLimit: 250, GoalsLimit: 100,
		Events: events,
	}
	dash, err := cc.GetDashboardCHFiltered(context.Background(), in, time.Now(), time.Second, where, args, scope)
	if err != nil {
		t.Fatalf("GetDashboardCHFiltered (dims %v, events %+v): %v", dims, events, err)
	}
	return dash
}

func ecPages(rows []*database.TopPage) map[string][2]int {
	out := map[string][2]int{}
	for _, r := range rows {
		out[r.Path] = [2]int{r.Pageviews, r.Visitors}
	}
	return out
}

func ecGoals(rows []*database.GoalCountStat) map[string][2]int {
	out := map[string][2]int{}
	for _, r := range rows {
		out[r.EventName] = [2]int{r.Count, r.Visitors}
	}
	return out
}

// ecSplit asserts that, key by key, the unfiltered map is the sum of the two halves.
func ecSplit(t *testing.T, card string, all, a, b map[string][2]int) {
	t.Helper()
	keys := map[string]bool{}
	for _, m := range []map[string][2]int{all, a, b} {
		for k := range m {
			keys[k] = true
		}
	}
	for k := range keys {
		want, got := all[k], [2]int{a[k][0] + b[k][0], a[k][1] + b[k][1]}
		if want != got {
			t.Errorf("%s %q: unfiltered %v, is + is not = %v (%v + %v)", card, k, want, got, a[k], b[k])
		}
	}
}

func TestEventConditionsSplitTheDashboardBuildOnClickHouse(t *testing.T) {
	siteID := uuid.New().String()
	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	start, end := day, day.Add(24*time.Hour-time.Microsecond)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }

	// The visitor-days:
	//   A (NO)  /home, /pricing, then signup plan=pro
	//   B (BE)  /blog, /home, then an outbound link to github
	//   C (NO)  /home alone (a bounce)
	//   D (BE)  /pricing, signup plan=team, then /home 40 minutes later (a second visit)
	//   E (NO)  /blog, signup plan=pro
	//   I (NO)  a signup plan=pro and no pageview
	ecDashInsert(t, siteID, []ecDashRow{
		{"A", "pageview", "/home", "NO", "", at(10, 0)}, {"A", "pageview", "/pricing", "NO", "", at(10, 5)},
		{"A", "signup", "/pricing", "NO", `{"plan":"pro"}`, at(10, 6)},
		{"B", "pageview", "/blog", "BE", "", at(11, 0)}, {"B", "pageview", "/home", "BE", "", at(11, 2)},
		{"B", "outbound_link", "/home", "BE", `{"url":"https://github.com/ciphera"}`, at(11, 3)},
		{"C", "pageview", "/home", "NO", "", at(12, 0)},
		{"D", "pageview", "/pricing", "BE", "", at(13, 0)}, {"D", "signup", "/pricing", "BE", `{"plan":"team"}`, at(13, 1)},
		{"D", "pageview", "/home", "BE", "", at(13, 40)},
		{"E", "pageview", "/blog", "NO", "", at(14, 0)}, {"E", "signup", "/blog", "NO", `{"plan":"pro"}`, at(14, 1)},
		{"I", "signup", "/", "NO", `{"plan":"pro"}`, at(15, 0)},
	})

	signup := database.EventCondition{Match: database.EventMatchIs, Events: []string{"signup"}}
	notSignup := signup
	notSignup.Negate = true

	all := ecDashBuild(t, siteID, start, end, nil, nil)
	is := ecDashBuild(t, siteID, start, end, nil, []database.EventCondition{signup})
	not := ecDashBuild(t, siteID, start, end, nil, []database.EventCondition{notSignup})

	if all.Stats.Visitors != 5 || all.Stats.Pageviews != 8 {
		t.Fatalf("the unfiltered build = %d visitors, %d pageviews, want 5 and 8 (the fixture did not load as written)", all.Stats.Visitors, all.Stats.Pageviews)
	}

	// The headline: A, D and E signed up (I has no pageview); B and C did not.
	if is.Stats.Visitors != 3 || is.Stats.Pageviews != 5 || is.Stats.Visits != 4 {
		t.Errorf("Event is signup: %d visitors, %d pageviews, %d visits, want 3, 5, 4", is.Stats.Visitors, is.Stats.Pageviews, is.Stats.Visits)
	}
	if not.Stats.Visitors != 2 || not.Stats.Pageviews != 3 || not.Stats.Visits != 2 {
		t.Errorf("Event is not signup: %d visitors, %d pageviews, %d visits, want 2, 3, 2", not.Stats.Visitors, not.Stats.Pageviews, not.Stats.Visits)
	}
	for _, f := range []struct {
		name    string
		u, a, b int
	}{
		{"visitors", all.Stats.Visitors, is.Stats.Visitors, not.Stats.Visitors},
		{"pageviews", all.Stats.Pageviews, is.Stats.Pageviews, not.Stats.Pageviews},
		{"visits", all.Stats.Visits, is.Stats.Visits, not.Stats.Visits},
		{"bounce visits", all.Stats.BounceVisits, is.Stats.BounceVisits, not.Stats.BounceVisits},
	} {
		if f.u != f.a+f.b {
			t.Errorf("headline %s: unfiltered %d, is + is not = %d + %d", f.name, f.u, f.a, f.b)
		}
	}

	// Every card splits exactly: a visitor-day is wholly on one side.
	ecSplit(t, "pages", ecPages(all.TopPages), ecPages(is.TopPages), ecPages(not.TopPages))
	ecSplit(t, "entry pages", ecPages(all.EntryPages), ecPages(is.EntryPages), ecPages(not.EntryPages))
	ecSplit(t, "exit pages", ecPages(all.ExitPages), ecPages(is.ExitPages), ecPages(not.ExitPages))
	ecSplit(t, "events", ecGoals(all.GoalCounts), ecGoals(is.GoalCounts), ecGoals(not.GoalCounts))
	countries := func(rows []*database.CountryStat) map[string][2]int {
		out := map[string][2]int{}
		for _, r := range rows {
			out[r.Country] = [2]int{r.Pageviews, r.Visitors}
		}
		return out
	}
	ecSplit(t, "countries", countries(all.Countries), countries(is.Countries), countries(not.Countries))

	// Entry and exit pages are the visitors' true first and last pages: D's second visit starts on /home.
	entries := map[string]int{}
	for _, r := range is.EntryPages {
		entries[r.Path] = r.Visitors
	}
	exits := map[string]int{}
	for _, r := range is.ExitPages {
		exits[r.Path] = r.Visitors
	}
	if want := map[string]int{"/home": 2, "/pricing": 1, "/blog": 1}; !reflect.DeepEqual(entries, want) {
		t.Errorf("Event is signup, entry pages (visitors) = %v, want %v", entries, want)
	}
	if want := map[string]int{"/pricing": 2, "/home": 1, "/blog": 1}; !reflect.DeepEqual(exits, want) {
		t.Errorf("Event is signup, exit pages (visitors) = %v, want %v", exits, want)
	}

	// The Events list: I, who signed up and viewed nothing, counts there and not in the headline.
	if got := ecGoals(is.GoalCounts); got["signup"] != [2]int{4, 4} || got["outbound_link"] != [2]int{} {
		t.Errorf("Event is signup, events = %v, want signup 4 times by 4 visitors and no outbound link", got)
	}

	// An opened event's values add up to its count under the condition.
	cc := chClient(t)
	values, err := cc.GetEventPropertyValuesCH(context.Background(), siteID, "signup", "plan", start, end, "", nil,
		[]database.EventCondition{signup}, time.Now(), time.Second, 50)
	if err != nil {
		t.Fatalf("property values: %v", err)
	}
	gotValues := map[string]int{}
	sum := 0
	for _, v := range values {
		gotValues[v.Value] = v.Count
		sum += v.Count
	}
	if want := map[string]int{"pro": 3, "team": 1}; !reflect.DeepEqual(gotValues, want) || sum != ecGoals(is.GoalCounts)["signup"][0] {
		t.Errorf("signup's plan values under Event is signup = %v (sum %d), want %v adding up to the list's count", gotValues, sum, want)
	}
	noValues, err := cc.GetEventPropertyValuesCH(context.Background(), siteID, "signup", "plan", start, end, "", nil,
		[]database.EventCondition{notSignup}, time.Now(), time.Second, 50)
	if err != nil || len(noValues) != 0 {
		t.Errorf("signup's plan values under Event is not signup = %v (%v), want none", noValues, err)
	}
	keys, err := cc.GetEventPropertyKeysCH(context.Background(), siteID, "outbound_link", start, end, "", nil,
		[]database.EventCondition{signup}, time.Now(), time.Second)
	if err != nil || len(keys) != 0 {
		t.Errorf("outbound_link's keys among the visitors who signed up = %v (%v), want none (B did not sign up)", keys, err)
	}

	// The property form: the visitors who pressed a github link.
	gh := ecDashBuild(t, siteID, start, end, nil, []database.EventCondition{{
		Match: database.EventMatchContains, Event: "outbound_link", Key: "url", Values: []string{"GITHUB.COM"}}})
	if gh.Stats.Visitors != 1 || gh.Stats.Pageviews != 2 {
		t.Errorf("Outbound link contains github.com: %d visitors, %d pageviews, want B's 1 and 2", gh.Stats.Visitors, gh.Stats.Pageviews)
	}

	// A dimension filter beside a condition: of the visitors who signed up, the rows from Belgium. Only D
	// qualifies, and D's entry and exit pages come from the qualifying-session stage (ch_eq_visits), whose
	// qualification is "has a Belgian row AND signed up".
	be := []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}
	beSignup := ecDashBuild(t, siteID, start, end, be, []database.EventCondition{signup})
	if beSignup.Stats.Visitors != 1 || beSignup.Stats.Pageviews != 2 {
		t.Errorf("Country is BE and Event is signup: %d visitors, %d pageviews, want D's 1 and 2", beSignup.Stats.Visitors, beSignup.Stats.Pageviews)
	}
	paths := func(rows []*database.TopPage) []string {
		var out []string
		for _, r := range rows {
			out = append(out, r.Path)
		}
		sort.Strings(out)
		return out
	}
	if got := paths(beSignup.EntryPages); !reflect.DeepEqual(got, []string{"/home", "/pricing"}) {
		t.Errorf("Country is BE and Event is signup, entry pages = %v, want D's /home and /pricing", got)
	}
	beOnly := ecDashBuild(t, siteID, start, end, be, nil)
	if got := paths(beOnly.EntryPages); !reflect.DeepEqual(got, []string{"/blog", "/home", "/pricing"}) {
		t.Errorf("Country is BE alone, entry pages = %v, want B's and D's /blog, /home, /pricing", got)
	}
}

// A funnel under conditions (design §7: "wherever we have the filter"): entered and completed under "is" plus
// "is not" equal the unfiltered funnel's, through the production arm (chdash.Client.FunnelCHArms) on the raw day
// scan every filtered funnel read takes.
func TestEventConditionsSplitAFunnelOnClickHouse(t *testing.T) {
	siteID := uuid.New().String()
	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	ecDashInsert(t, siteID, []ecDashRow{
		{"A", "pageview", "/home", "NO", "", at(10, 0)}, {"A", "pageview", "/pricing", "NO", "", at(10, 5)},
		{"A", "signup", "/pricing", "NO", `{"plan":"pro"}`, at(10, 6)},
		{"B", "pageview", "/blog", "BE", "", at(11, 0)}, {"B", "pageview", "/home", "BE", "", at(11, 2)},
		{"B", "pageview", "/docs", "BE", "", at(11, 10)},
		{"C", "pageview", "/home", "NO", "", at(12, 0)}, {"C", "pageview", "/docs", "NO", "", at(12, 5)},
		{"D", "pageview", "/pricing", "BE", "", at(13, 0)}, {"D", "signup", "/pricing", "BE", `{"plan":"team"}`, at(13, 1)},
		{"D", "pageview", "/home", "BE", "", at(13, 40)}, {"D", "pageview", "/docs", "BE", "", at(13, 45)},
		{"E", "pageview", "/blog", "NO", "", at(14, 0)}, {"E", "signup", "/blog", "NO", `{"plan":"pro"}`, at(14, 1)},
	})
	steps := []database.FunnelStep{{Name: "Home", Value: "/home", Type: "exact"}, {Name: "Pricing", Value: "/pricing", Type: "exact"}}
	arms := chClient(t).FunnelCHArms(5*time.Second, time.Second)
	signup := database.EventCondition{Match: database.EventMatchIs, Events: []string{"signup"}}
	notSignup := signup
	notSignup.Negate = true
	reached := func(pf database.PageFilters) []int {
		t.Helper()
		r, err := arms.DayStats(context.Background(), siteID, steps, day, day.Add(24*time.Hour), pf)
		if err != nil {
			t.Fatalf("funnel day stats %+v: %v", pf, err)
		}
		return r.Reached
	}
	all, is, not := reached(database.PageFilters{}), reached(database.PageFilters{Events: []database.EventCondition{signup}}),
		reached(database.PageFilters{Events: []database.EventCondition{notSignup}})
	if !reflect.DeepEqual(all, []int{4, 1}) {
		t.Fatalf("the unfiltered funnel = %v, want 4 entered and 1 completed (the fixture did not load as written)", all)
	}
	if !reflect.DeepEqual(is, []int{2, 1}) || !reflect.DeepEqual(not, []int{2, 0}) {
		t.Errorf("Event is signup %v, is not %v; want [2 1] and [2 0]", is, not)
	}
	for i := range all {
		if all[i] != is[i]+not[i] {
			t.Errorf("step %d: unfiltered %d, is + is not = %d + %d", i+1, all[i], is[i], not[i])
		}
	}
	// A dimension filter beside a condition: the Belgian rows of the visitors who signed up (D enters on /home).
	be := database.PageFilters{
		Dimensions: []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}},
		Events:     []database.EventCondition{signup},
	}
	if got := reached(be); !reflect.DeepEqual(got, []int{1, 0}) {
		t.Errorf("Country is BE and Event is signup = %v, want D's [1 0]", got)
	}

	// The funnel page's other three reads take the same conditions.
	ctx := context.Background()
	dayEnd := day.Add(24*time.Hour - time.Microsecond)
	isPF, notPF := database.PageFilters{Events: []database.EventCondition{signup}}, database.PageFilters{Events: []database.EventCondition{notSignup}}
	// Where they went after Home without reaching Pricing: /docs for D (signed up), B and C (did not).
	exits := func(pf database.PageFilters) map[string]int {
		t.Helper()
		pages, err := arms.ExitPages(ctx, siteID, steps, day, dayEnd, pf, 0)
		if err != nil {
			t.Fatalf("exit pages %+v: %v", pf, err)
		}
		got := map[string]int{}
		for _, p := range pages {
			got[p.Path] = p.Visitors
		}
		return got
	}
	if all, is, not := exits(database.PageFilters{}), exits(isPF), exits(notPF); all["/docs"] != 3 || is["/docs"] != 1 || not["/docs"] != 2 {
		t.Errorf("exit pages after Home: unfiltered %v, is signup %v, is not %v; want /docs 3, 1 and 2", all, is, not)
	}
	// Entrants by country: A (NO) and D (BE) signed up; B (BE) and C (NO) did not. Only A completes.
	breakdown := func(pf database.PageFilters) map[string][2]int {
		t.Helper()
		rows, err := arms.Breakdown(ctx, siteID, steps, 2, "country", day, dayEnd, pf)
		if err != nil {
			t.Fatalf("breakdown %+v: %v", pf, err)
		}
		got := map[string][2]int{}
		for _, r := range rows {
			v := 0
			if r.Visitors != nil {
				v = *r.Visitors
			}
			got[r.Value] = [2]int{r.Entrants, v}
		}
		return got
	}
	if is, not := breakdown(isPF), breakdown(notPF); !reflect.DeepEqual(is, map[string][2]int{"NO": {1, 1}, "BE": {1, 0}}) ||
		!reflect.DeepEqual(not, map[string][2]int{"NO": {1, 0}, "BE": {1, 0}}) {
		t.Errorf("breakdown by country (entrants, completed): is signup %v, is not %v; want NO {1 1} BE {1 0}, and NO {1 0} BE {1 0}", is, not)
	}
	trends := func(pf database.PageFilters) [2]int {
		t.Helper()
		rows, err := arms.Trends(ctx, siteID, steps, day, dayEnd, "UTC", pf)
		if err != nil {
			t.Fatalf("trends %+v: %v", pf, err)
		}
		var sum [2]int
		for _, r := range rows {
			sum[0] += r.Entered
			sum[1] += r.Completed
		}
		return sum
	}
	if is, not := trends(isPF), trends(notPF); is != [2]int{2, 1} || not != [2]int{2, 0} {
		t.Errorf("trends (entered, completed): is signup %v, is not %v; want {2 1} and {2 0}", is, not)
	}
}
