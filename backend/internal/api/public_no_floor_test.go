package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
)

// * The share surface has no floor (D8, 21-10-2026: "all data needs to be accurate").
// *
// * Until then respondDashboard floored a public-scoped read: every breakdown row under five
// * visitors withheld (and reported as `suppression`), language groups stripped of their
// * members, a small day's per-session metrics nulled. Now every caller class gets the same
// * payload for the same cache key. Filters refused, the fixed windows and the public row
// * limit still apply to a public read; they are decided before the queries run, so they do
// * not show here.

// noFloorDashboard is a payload with a row of one visitor in EVERY list of DashboardResponse,
// which is every list the floor used to touch: the page, referrer, campaign, geography, device
// and channel breakdowns, a goal (one person, six events), a language group with its members
// and flag region, the timezones, and a one-visitor day with its per-session metrics.
// TestNoFloorFixtureCoversEveryList keeps it that way when a list is added to the response.
func noFloorDashboard() *DashboardResponse {
	f := func(v float64) *float64 { return &v }
	visits := 1
	region := "DE"
	return &DashboardResponse{
		Interval: "day",
		Stats:    &database.Stats{Pageviews: 100, Visitors: 20},
		DailyStats: []*database.DailyStat{
			{Date: time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC), Pageviews: 3, Visitors: 1, Visits: &visits,
				BounceRate: f(0), AvgDuration: f(41), AvgScrollDepth: f(80), AvgVisibleDuration: f(52)},
		},
		TopPages:     []*database.TopPage{{Path: "/kontakt", Pageviews: 3, Visitors: 1}},
		EntryPages:   []*database.TopPage{{Path: "/angebot", Pageviews: 2, Visitors: 1}},
		ExitPages:    []*database.TopPage{{Path: "/danke", Pageviews: 1, Visitors: 1}},
		TopReferrers: []*database.TopReferrer{{Referrer: "forum.example", Pageviews: 3, Visitors: 1}},
		Campaigns:    []*database.CampaignStat{{Source: "newsletter", Medium: "email", Campaign: "oct", Pageviews: 2, Visitors: 1}},
		Countries: []*database.CountryStat{
			{Country: "NL", Pageviews: 90, Visitors: 18},
			{Country: "DE", Pageviews: 3, Visitors: 1},
		},
		Cities:            []*database.CityStat{{City: "Ravensburg", Country: "DE", Pageviews: 3, Visitors: 1}},
		Regions:           []*database.RegionStat{{Region: "Baden-Württemberg", Country: "DE", Pageviews: 3, Visitors: 1}},
		Browsers:          []*database.BrowserStat{{Browser: "Firefox", Pageviews: 3, Visitors: 1}},
		OS:                []*database.OSStat{{OS: "Linux", Pageviews: 3, Visitors: 1}},
		Devices:           []*database.DeviceStat{{Device: "tablet", Pageviews: 3, Visitors: 1}},
		ScreenResolutions: []*database.ScreenResolutionStat{{ScreenResolution: "2560x1440", Pageviews: 3, Visitors: 1}},
		GoalCounts: []*database.GoalCountStat{
			{EventName: "signup", Count: 6, Visitors: 1, NativeCount: 6, NativeVisitors: 1, Instrument: database.InstrumentMeasured},
		},
		Channels:  []*database.ChannelStat{{Channel: "Referral", Pageviews: 3, Visitors: 1}},
		Languages: []*database.LanguageStat{{Language: "de-DE", Pageviews: 3, Visitors: 1}},
		LanguageGroups: []*database.LanguageGroupStat{
			{Language: "de", Pageviews: 3, Visitors: 1, Members: []string{"de-DE"}, LocaleCount: 1, FlagRegion: &region, FlagRegionVisitors: 1},
		},
		Timezones: []*database.TimezoneStat{{Timezone: "Europe/Berlin", Pageviews: 3, Visitors: 1}},
	}
}

// dashboardLists yields every slice field of DashboardResponse with its JSON key, read by
// reflection so that the walk follows a list added to the response with no key list to
// maintain (noFloorDashboard still needs its one-visitor row, which the test below demands).
func dashboardLists(d *DashboardResponse) map[string]reflect.Value {
	v := reflect.ValueOf(d).Elem()
	lists := map[string]reflect.Value{}
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
		if f.Type.Kind() != reflect.Slice {
			continue
		}
		key, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		lists[key] = v.Field(i)
	}
	return lists
}

// TestNoFloorFixtureCoversEveryList pins the fixture to the response type: every list in
// DashboardResponse must carry a row the floor would have withheld (under five visitors), so a
// floor put back on ANY list, including one added after this test, fails the test below. A new
// list field fails here until the fixture gets a one-visitor row for it.
func TestNoFloorFixtureCoversEveryList(t *testing.T) {
	lists := dashboardLists(noFloorDashboard())
	if len(lists) < 18 {
		t.Fatalf("found %d list fields in DashboardResponse, want at least 18: the reflection walk is broken", len(lists))
	}
	for key, list := range lists {
		if list.Len() == 0 {
			t.Errorf("%s: the fixture has no row; add one with one visitor to noFloorDashboard", key)
			continue
		}
		small := false
		for j := 0; j < list.Len(); j++ {
			row := reflect.Indirect(list.Index(j))
			if row.Kind() != reflect.Struct {
				small = true // not a row of people (no Visitors to floor on): presence is enough
				break
			}
			if v := row.FieldByName("Visitors"); v.IsValid() && v.Kind() == reflect.Int && v.Int() < 5 {
				small = true
				break
			}
		}
		if !small {
			t.Errorf("%s: no row under five visitors, so a floor on this list would pass unnoticed", key)
		}
	}
}

// TestRespondDashboardServesEveryCallerTheSameBody is the whole of the share surface's D8: the
// anonymous share group, a signed-in non-member on a public site (the is_public fall-through,
// which the floor also covered) and a member all receive byte-identical bodies, and those bodies
// carry every one-visitor row and no `suppression` block.
//
// MUTATION CHECK: put any floor back on public-scoped reads in respondDashboard (drop rows under
// five, or strip language-group members, when isPublicScopedRead) and the anonymous and non-member
// bodies differ from the member's.
func TestRespondDashboardServesEveryCallerTheSameBody(t *testing.T) {
	serve := func(r *gin.Engine, path string) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, w.Code)
		}
		return w.Body.Bytes()
	}

	anon := gin.New()
	newTestShareGroup(anon).GET("/d", func(c *gin.Context) { respondDashboard(c, noFloorDashboard()) })
	nonMember := gin.New()
	nm := nonMember.Group("/api/v1")
	nm.Use(setMember(false)) // access granted by is_public, not membership
	nm.GET("/d", func(c *gin.Context) { respondDashboard(c, noFloorDashboard()) })
	member := gin.New()
	m := member.Group("/api/v1")
	m.Use(setMember(true))
	m.GET("/d", func(c *gin.Context) { respondDashboard(c, noFloorDashboard()) })

	memberBody := serve(member, "/api/v1/d")
	if got := serve(anon, "/api/v1/public/d"); !bytes.Equal(got, memberBody) {
		t.Errorf("the anonymous share body differs from the member's:\n share  %s\n member %s", got, memberBody)
	}
	if got := serve(nonMember, "/api/v1/d"); !bytes.Equal(got, memberBody) {
		t.Errorf("the non-member body differs from the member's:\n non-member %s\n member     %s", got, memberBody)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(memberBody, &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := raw["suppression"]; ok {
		t.Error("the body carries a suppression block; nothing is withheld any more")
	}
	// Every list arrives whole: as many rows in the body as in the payload, so no one-visitor
	// row was dropped from any of them.
	for key, list := range dashboardLists(noFloorDashboard()) {
		var rows []json.RawMessage
		if err := json.Unmarshal(raw[key], &rows); err != nil {
			t.Errorf("%s: not an array in the body: %v", key, err)
			continue
		}
		if len(rows) != list.Len() {
			t.Errorf("%s: %d rows in the body, %d in the payload", key, len(rows), list.Len())
		}
	}
	for _, want := range []string{`"country":"DE"`, `"city":"Ravensburg"`, `"browser":"Firefox"`, `"campaign":"oct"`,
		`"event_name":"signup"`, `"language":"de-DE"`, `"members":["de-DE"]`, `"flag_region":"DE"`, `"avg_duration":41`} {
		if !strings.Contains(string(memberBody), want) {
			t.Errorf("the body lost %s", want)
		}
	}
}
