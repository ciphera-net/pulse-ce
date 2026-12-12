package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

// The Bots widget's read (Cerberus v2 ask 15): what it tallies, how it buckets a range, and who it answers.

type rangeCounts struct {
	turned  map[string][]database.BotFilterTurnedAwayDay // by the range's start, YYYY-MM-DDTHH:MM in UTC
	earlier map[string]map[string]int64
	calls   []string
	hourly  []bool
}

func rangeKey(t time.Time) string { return t.UTC().Format("2006-01-02T15:04") }

func (f *rangeCounts) BotFilterTurnedAwayDays(_ context.Context, _, _ string, start, _ time.Time, hourly bool) ([]database.BotFilterTurnedAwayDay, error) {
	f.calls = append(f.calls, rangeKey(start))
	f.hourly = append(f.hourly, hourly)
	return f.turned[rangeKey(start)], nil
}

func (f *rangeCounts) BotFilterEarlierPageviewDays(_ context.Context, _, _ string, start, _ time.Time, _ bool) (map[string]int64, error) {
	return f.earlier[rangeKey(start)], nil
}

type rangeHolds struct {
	held        map[string][]database.BotFilterHeldBucket
	gotVerdicts []string
}

func (f *rangeHolds) BotFilterHeldDays(_ context.Context, _, _ string, verdicts []string, start, _ time.Time, _ bool) ([]database.BotFilterHeldBucket, error) {
	f.gotVerdicts = verdicts
	return f.held[rangeKey(start)], nil
}

func rangeSite(tz string) *database.Site {
	org := sumOrg
	return &database.Site{ID: sumSite, OrganizationID: &org, FilterBots: true, Timezone: tz}
}

// rangeRouter mounts the route for a member of orgID's team; public marks the request as the share surface's, with
// the site the gate admitted.
func rangeRouter(orgID string, public *database.Site, site *database.Site, counts BotFilterRangeCounts, holds BotFilterRangeHolds, flags features.Flags, now time.Time) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if public != nil {
		r.Use(func(c *gin.Context) {
			c.Set(publicSurfaceKey, true)
			c.Set(publicShareSiteKey, public)
			c.Next()
		})
	} else {
		r.Use(setOrg(orgID))
	}
	r.GET("/sites/:id/bot-filter/range", BotFilterRangeHandler(sumSites{site: site}, nil, counts, holds, flags, 90*24*time.Hour, func() time.Time { return now }))
	return r
}

func betaOn(orgs ...string) *featurestest.Fake {
	f := featurestest.New()
	f.SetFor(features.BotsWidget, orgs...)
	return f
}

func decodeRange(t *testing.T, body string) BotFilterRange {
	t.Helper()
	var out BotFilterRange
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	return out
}

func ruleOf(out BotFilterRange, rule string) BotFilterRangeTotals {
	for _, r := range out.Rules {
		if r.Rule == rule {
			return r.BotFilterRangeTotals
		}
	}
	return BotFilterRangeTotals{PageViews: -1}
}

// Three days in Brussels: every reason in its row and its day, the previous filter's work as "earlier", a drop reason
// this binary does not know left out, the days zero-filled, and the totals of the three days before as previous.
func TestBotFilterRange_TalliesReasonsDaysAndThePeriodBefore(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Brussels")
	start := time.Date(2026, 11, 28, 0, 0, 0, 0, loc)
	prevStart := start.AddDate(0, 0, -3)
	nsl := botfilter.Rule("no_sign_of_life").VerdictID()
	counts := &rangeCounts{
		turned: map[string][]database.BotFilterTurnedAwayDay{
			rangeKey(start): {
				{Reason: "bot_known_bot", Bucket: "2026-11-28", PageViews: 100},
				{Reason: "bot_datacenter", Bucket: "2026-11-29", PageViews: 7},
				{Reason: "bot_a_rule_from_a_newer_deploy", Bucket: "2026-11-28", PageViews: 5},
			},
			rangeKey(prevStart): {{Reason: "bot_known_bot", Bucket: "2026-11-25", PageViews: 40}},
		},
		earlier: map[string]map[string]int64{rangeKey(start): {"2026-11-28": 3}},
	}
	holds := &rangeHolds{held: map[string][]database.BotFilterHeldBucket{
		rangeKey(start): {
			{Verdict: nsl, Bucket: "2026-11-29", Visits: 4, PageViews: 6},
			{Verdict: botfilter.ManualVerdictID(), Bucket: "2026-11-28", Visits: 1, PageViews: 2},
			{Verdict: "", Bucket: "2026-11-29", Visits: 2, PageViews: 3},
		},
		rangeKey(prevStart): {{Verdict: nsl, Bucket: "2026-11-26", Visits: 9, PageViews: 9}},
	}}
	r := rangeRouter(sumOrg, nil, rangeSite("Europe/Brussels"), counts, holds, betaOn(sumOrg), time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	code, body := sumGet(r, "/sites/"+sumSite+"/bot-filter/range?start_date=2026-11-28&end_date=2026-11-30")
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	out := decodeRange(t, body)
	if out.Start != "2026-11-28" || out.End != "2026-11-30" || out.Interval != "day" {
		t.Fatalf("range %s to %s by %s", out.Start, out.End, out.Interval)
	}
	if out.PageViews != 110 || out.Visits != 7 || out.VisitPageViews != 11 {
		t.Errorf("totals %+v, want 110 turned away (the unknown reason left out), 7 visits, 11 of their page views", out.BotFilterRangeTotals)
	}
	if got := ruleOf(out, "known_bot"); got.PageViews != 100 {
		t.Errorf("known_bot %+v", got)
	}
	if got := ruleOf(out, "no_sign_of_life"); got.Visits != 4 || got.VisitPageViews != 6 {
		t.Errorf("no_sign_of_life %+v", got)
	}
	if got := ruleOf(out, botFilterManual); got.Visits != 1 || got.VisitPageViews != 2 {
		t.Errorf("manual %+v", got)
	}
	if got := ruleOf(out, botFilterEarlier); got.PageViews != 3 || got.Visits != 2 || got.VisitPageViews != 3 {
		t.Errorf("earlier %+v", got)
	}
	if n := len(out.Rules); n != len(botfilter.Rules)+2 || out.Rules[n-2].Rule != botFilterManual || out.Rules[n-1].Rule != botFilterEarlier {
		t.Errorf("rows: every rule in the bot filter's order, then manual, then earlier; got %d", n)
	}
	wantDays := []BotFilterRangeBucket{
		{Date: "2026-11-28", BotFilterRangeTotals: BotFilterRangeTotals{PageViews: 103, Visits: 1, VisitPageViews: 2}},
		{Date: "2026-11-29", BotFilterRangeTotals: BotFilterRangeTotals{PageViews: 7, Visits: 6, VisitPageViews: 9}},
		{Date: "2026-11-30"},
	}
	if len(out.Days) != len(wantDays) {
		t.Fatalf("days %+v", out.Days)
	}
	for i, d := range wantDays {
		if out.Days[i] != d {
			t.Errorf("day %d: got %+v, want %+v", i, out.Days[i], d)
		}
	}
	if out.Previous == nil || out.Previous.PageViews != 40 || out.Previous.Visits != 9 {
		t.Errorf("previous %+v, want the three days before: 40 page views, 9 visits", out.Previous)
	}
	if out.TurnedAwaySince != nil {
		t.Errorf("turned_away_since %q on a range the counts fully cover", *out.TurnedAwaySince)
	}
	if len(holds.gotVerdicts) != len(botfilter.Rules)+1 {
		t.Errorf("verdicts asked %d, want every rule's and the manual holds'", len(holds.gotVerdicts))
	}
}

// One day is read and answered by the hour: 24 on an ordinary day, 23 on the day the clocks go forward.
func TestBotFilterRange_OneDayIsReadByTheHour(t *testing.T) {
	for _, tc := range []struct {
		date string
		want int
	}{{"2026-11-30", 24}, {"2026-03-29", 23}, {"2026-10-25", 24}} {
		counts := &rangeCounts{}
		r := rangeRouter(sumOrg, nil, rangeSite("Europe/Brussels"), counts, &rangeHolds{}, betaOn(sumOrg), time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
		code, body := sumGet(r, "/sites/"+sumSite+"/bot-filter/range?start_date="+tc.date+"&end_date="+tc.date)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", tc.date, code, body)
		}
		out := decodeRange(t, body)
		if out.Interval != "hour" || len(out.Days) != tc.want {
			t.Errorf("%s: interval %s, %d buckets; want hour, %d", tc.date, out.Interval, len(out.Days), tc.want)
		}
		if len(counts.hourly) == 0 || !counts.hourly[0] {
			t.Errorf("%s: the day was not read by the hour", tc.date)
		}
		if out.Days[0].Date != tc.date+"T00" {
			t.Errorf("%s: first bucket %q", tc.date, out.Days[0].Date)
		}
	}
}

// A rolling window steps back its own length for the period before; a range of days steps back whole days.
func TestBotFilterPreviousStart(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Brussels")
	day := time.Date(2026, 3, 30, 0, 0, 0, 0, loc)
	if got := botFilterPreviousStart(day, day.AddDate(0, 0, 7), loc); !got.Equal(day.AddDate(0, 0, -7)) {
		t.Errorf("7 days across the clock change: %v", got)
	}
	now := time.Date(2026, 12, 1, 15, 30, 0, 0, time.UTC)
	if got := botFilterPreviousStart(now.Add(-24*time.Hour), now, loc); !got.Equal(now.Add(-48 * time.Hour)) {
		t.Errorf("24h: %v", got)
	}
}

// The turned-away page views are kept 90 days: a range that starts before says from when they are counted.
func TestBotFilterRange_SaysFromWhenTurnedAwayPageViewsCount(t *testing.T) {
	r := rangeRouter(sumOrg, nil, rangeSite("UTC"), &rangeCounts{}, &rangeHolds{}, betaOn(sumOrg), time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	code, body := sumGet(r, "/sites/"+sumSite+"/bot-filter/range?start_date=2026-08-01&end_date=2026-11-30")
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	out := decodeRange(t, body)
	if out.TurnedAwaySince == nil || *out.TurnedAwaySince != "2026-09-03" {
		t.Errorf("turned_away_since %v, want 2026-09-03 (the first whole day 90 days keep)", out.TurnedAwaySince)
	}
}

// The range before is compared only when it is counted as this one is: from the first kept day (2026-09-03 here) on.
// A range whose period before starts earlier answers no previous and does not read it.
func TestBotFilterRange_ComparesOnlyWithAPeriodCountedTheSameWay(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		previous       bool
		turnedAway     bool
	}{
		{"the period before starts on the first kept day", "2026-10-17", "2026-11-29", true, false},
		{"the period before starts a day earlier", "2026-10-16", "2026-11-29", false, false},
		{"the range starts on the first kept day", "2026-09-03", "2026-11-30", false, false},
		{"the range starts before the kept days", "2026-08-01", "2026-11-30", false, true},
	} {
		counts := &rangeCounts{}
		r := rangeRouter(sumOrg, nil, rangeSite("UTC"), counts, &rangeHolds{}, betaOn(sumOrg), time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
		code, body := sumGet(r, "/sites/"+sumSite+"/bot-filter/range?start_date="+tc.from+"&end_date="+tc.to)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", tc.name, code, body)
		}
		out := decodeRange(t, body)
		if (out.Previous != nil) != tc.previous {
			t.Errorf("%s: previous %+v, want present %v", tc.name, out.Previous, tc.previous)
		}
		if reads := len(counts.calls); reads != map[bool]int{true: 2, false: 1}[tc.previous] {
			t.Errorf("%s: %d reads of the turned-away page views, want one for the range and one for a period before compared", tc.name, reads)
		}
		if (out.TurnedAwaySince != nil) != tc.turnedAway {
			t.Errorf("%s: turned_away_since %v, want present %v", tc.name, out.TurnedAwaySince, tc.turnedAway)
		}
	}
}

// Closed for the member's team, the route answers exactly as a path nothing is mounted on, before the site is read.
func TestBotFilterRange_AClosedBetaAnswersAsUnmounted(t *testing.T) {
	counts := &rangeCounts{}
	r := rangeRouter(sumOrg, nil, rangeSite("UTC"), counts, &rangeHolds{}, betaOn(sumOther), time.Now())
	code, body := sumGet(r, "/sites/"+sumSite+"/bot-filter/range?period=7d")
	if code != http.StatusNotFound || body != "404 page not found" || len(counts.calls) != 0 {
		t.Fatalf("closed beta: %d %q, %d reads", code, body, len(counts.calls))
	}
	r = rangeRouter(sumOrg, nil, rangeSite("UTC"), counts, &rangeHolds{}, betaOn(sumOrg), time.Now())
	if code, body := sumGet(r, "/sites/"+sumSite+"/bot-filter/range?period=7d"); code != http.StatusOK {
		t.Fatalf("open beta: %d %s", code, body)
	}
}

// On the share surface there is no person: the beta is the site's team's.
func TestBotFilterRange_AShareLinkFollowsTheSitesTeam(t *testing.T) {
	site := rangeSite("UTC")
	r := rangeRouter("", site, site, &rangeCounts{}, &rangeHolds{}, betaOn(sumOther), time.Now())
	if code, body := sumGet(r, "/sites/"+sumSite+"/bot-filter/range?period=7d"); code != http.StatusNotFound || body != "404 page not found" {
		t.Fatalf("share link of a team without the beta: %d %q", code, body)
	}
	r = rangeRouter("", site, site, &rangeCounts{}, &rangeHolds{}, betaOn(sumOrg), time.Now())
	if code, body := sumGet(r, "/sites/"+sumSite+"/bot-filter/range?period=7d"); code != http.StatusOK {
		t.Fatalf("share link of a team with the beta: %d %s", code, body)
	}
	// A share link is served fixed periods only, as every public-scoped read.
	if code, _ := sumGet(r, "/sites/"+sumSite+"/bot-filter/range?start_date=2026-11-01&end_date=2026-11-02"); code != http.StatusBadRequest {
		t.Fatalf("a share link asked for its own dates: %d, want 400", code)
	}
}

// A share link reads one day as one day, as every public-scoped read is day-granular (an hour holding one filtered
// visit would say when it came); the team's own read of the same period is by the hour.
func TestBotFilterRange_AShareLinkIsDayGranular(t *testing.T) {
	site := rangeSite("UTC")
	shared := &rangeCounts{}
	r := rangeRouter("", site, site, shared, &rangeHolds{}, betaOn(sumOrg), time.Now())
	code, body := sumGet(r, "/sites/"+sumSite+"/bot-filter/range?period=yesterday")
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	if out := decodeRange(t, body); out.Interval != "day" || len(out.Days) != 1 {
		t.Errorf("share link: interval %s, %d buckets; want one day", out.Interval, len(out.Days))
	}
	if len(shared.hourly) == 0 || shared.hourly[0] {
		t.Errorf("share link: the day was read by the hour (%v)", shared.hourly)
	}
	member := &rangeCounts{}
	r = rangeRouter(sumOrg, nil, site, member, &rangeHolds{}, betaOn(sumOrg), time.Now())
	code, body = sumGet(r, "/sites/"+sumSite+"/bot-filter/range?period=yesterday")
	if code != http.StatusOK {
		t.Fatalf("member: status %d: %s", code, body)
	}
	if out := decodeRange(t, body); out.Interval != "hour" || len(member.hourly) == 0 || !member.hourly[0] {
		t.Errorf("member: interval %s, read by the hour %v; want hours", out.Interval, member.hourly)
	}
}

// Without ClickHouse the filtered visits cannot be counted: 503, never a widget with them left out.
func TestBotFilterRange_WithoutClickHouseIs503(t *testing.T) {
	r := rangeRouter(sumOrg, nil, rangeSite("UTC"), &rangeCounts{}, nil, betaOn(sumOrg), time.Now())
	if code, _ := sumGet(r, "/sites/"+sumSite+"/bot-filter/range?period=7d"); code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", code)
	}
}

// The team's route is the team's only: a person from another team that has the beta does not read a public site
// through it (the is_public fall-through is the share surface's, never this route's).
func TestBotFilterRange_TheTeamsRouteIsTheTeamsOnly(t *testing.T) {
	site := rangeSite("UTC")
	site.IsPublic = true
	counts := &rangeCounts{}
	r := rangeRouter(sumOther, nil, site, counts, &rangeHolds{}, betaOn(sumOther), time.Now())
	if code, body := sumGet(r, "/sites/"+sumSite+"/bot-filter/range?period=7d"); code == http.StatusOK || len(counts.calls) != 0 {
		t.Fatalf("another team read a public site's counts through the team's route: %d %s", code, body)
	}
}
