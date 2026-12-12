package database_test

import (
	"context"
	"testing"
	"time"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-236 — ClickHouse dashboard engine equivalence tests.
// ══════════════════════════════════════════════════════════════════════════
//
// Same oracle as the PULSE-224 Today single-pass suite (today_single_pass_equivalence_test.go):
// seed a fixture with rrSeedEvent, build the dashboard through the engine under test, and compare
// every card against the REAL per-card Client methods via p224vCompareEverything — the ground
// truth is always the per-card path, never the (shelved) Postgres single pass. Requires
// TEST_DATABASE_URL (the Postgres fixture) AND TEST_CLICKHOUSE_ADDR (this stream's own
// ClickHouse); either unset skips.

func TestCHDashboardHeadlineSeriesScrollEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ch-s1", visitorID: "ch-v1", path: "/a", browser: "Chrome", country: "BE",
		ts: rrTodayTS(3 * time.Hour), engagedDuration: rrF64(12), scrollDepth: rrF64(40)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ch-s1", visitorID: "ch-v1", path: "/b", browser: "Chrome", country: "BE",
		ts: rrTodayTS(3*time.Hour - 90*time.Second), engagedDuration: rrF64(30), scrollDepth: rrF64(80)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ch-s1", visitorID: "ch-v1", eventName: "signup", path: "/b",
		ts: rrTodayTS(3*time.Hour - 80*time.Second)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ch-s2", visitorID: "ch-v2", path: "/c", browser: "Firefox", country: "FR",
		ts: rrTodayTS(1 * time.Hour), engagedDuration: rrF64(5)})

	ch := chRawConn(t)
	n := chLoadSiteFixture(t, c, ch, siteID)
	t.Logf("loaded %d events into ClickHouse", n)

	dash := chBuild(t, cc, siteID, "hour", 10, false)
	today := rrDayStart(0)
	p224vCompareEverything(t, ctx, c, siteID, today, rrLiveEnd(today), rrTZ, "hour", 10, 250, 100, false, dash)
}

func TestCHDashboardDaySeriesEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ch-d1", visitorID: "ch-dv1", path: "/x",
		ts: rrTodayTS(2 * time.Hour), engagedDuration: rrF64(20)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ch-d2", visitorID: "ch-dv2", path: "/y",
		ts: rrTodayTS(5 * time.Hour), engagedDuration: rrF64(8)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	dash := chBuild(t, cc, siteID, "day", 10, false)
	today := rrDayStart(0)
	p224vCompareEverything(t, ctx, c, siteID, today, rrLiveEnd(today), rrTZ, "day", 10, 250, 100, false, dash)
}

func TestCHDashboardStandardDimensionsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	seeds := []rrEvent{
		{sessionID: "ch-dim-1", visitorID: "ch-dim-v1", path: "/p1", referrer: "https://google.com/search", country: "BE", city: "Brussels", region: "Brussels",
			browser: "Chrome", os: "macOS", deviceType: "desktop", screen: "1920x1080", language: "en-US", timezone: "Europe/Brussels",
			ts: rrTodayTS(4 * time.Hour), engagedDuration: rrF64(15)},
		{sessionID: "ch-dim-1", visitorID: "ch-dim-v1", path: "/p2", referrer: "https://google.com/search", country: "BE", city: "Brussels", region: "Brussels",
			browser: "Chrome", os: "macOS", deviceType: "desktop", screen: "1920x1080", language: "en-US", timezone: "Europe/Brussels",
			ts: rrTodayTS(4*time.Hour - 60*time.Second), engagedDuration: rrF64(22)},
		{sessionID: "ch-dim-2", visitorID: "ch-dim-v2", path: "/p1", referrer: "https://bing.com/search", country: "FR", city: "Paris", region: "Ile-de-France",
			browser: "Firefox", os: "Linux", deviceType: "mobile", screen: "390x844", language: "fr-FR", timezone: "Europe/Paris",
			ts: rrTodayTS(2 * time.Hour), engagedDuration: rrF64(9)},
		// a visit that CHANGES dimensions mid-visit (non-uniform path: country flips), exercising
		// the nu/nu_slice branch, not just the uniform v_slice shortcut.
		{sessionID: "ch-dim-3", visitorID: "ch-dim-v3", path: "/p1", referrer: "direct", country: "DE", city: "Berlin", region: "Berlin",
			browser: "Safari", os: "iOS", deviceType: "mobile", screen: "375x667", language: "de-DE", timezone: "Europe/Berlin",
			ts: rrTodayTS(6 * time.Hour), engagedDuration: rrF64(7)},
		{sessionID: "ch-dim-3", visitorID: "ch-dim-v3", path: "/p2", referrer: "direct", country: "NL", city: "Amsterdam", region: "North Holland",
			browser: "Safari", os: "iOS", deviceType: "mobile", screen: "375x667", language: "de-DE", timezone: "Europe/Berlin",
			ts: rrTodayTS(6*time.Hour - 120*time.Second), engagedDuration: rrF64(11)},
	}
	for _, e := range seeds {
		rrSeedEvent(t, c, siteID, e)
	}

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	dash := chBuild(t, cc, siteID, "hour", 10, false)
	today := rrDayStart(0)
	p224vCompareEverything(t, ctx, c, siteID, today, rrLiveEnd(today), rrTZ, "hour", 10, 250, 100, false, dash)
}

func TestCHDashboardPagesEntryExitCampaignsGoalsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	seeds := []rrEvent{
		{sessionID: "ch-p-1", visitorID: "ch-p-v1", path: "/landing", utmSource: "newsletter", utmMedium: "email", utmCampaign: "launch",
			ts: rrTodayTS(5 * time.Hour), engagedDuration: rrF64(30)},
		{sessionID: "ch-p-1", visitorID: "ch-p-v1", path: "/pricing",
			ts: rrTodayTS(5*time.Hour - 45*time.Second), engagedDuration: rrF64(40)},
		{sessionID: "ch-p-1", visitorID: "ch-p-v1", eventName: "signup", path: "/pricing",
			ts: rrTodayTS(5*time.Hour - 20*time.Second)},
		{sessionID: "ch-p-2", visitorID: "ch-p-v2", path: "/landing",
			ts: rrTodayTS(3 * time.Hour), engagedDuration: rrF64(5)},
	}
	for _, e := range seeds {
		rrSeedEvent(t, c, siteID, e)
	}

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	dash := chBuild(t, cc, siteID, "hour", 10, false)
	today := rrDayStart(0)
	p224vCompareEverything(t, ctx, c, siteID, today, rrLiveEnd(today), rrTZ, "hour", 10, 250, 100, false, dash)
}

// TestCHDashboardCampaignsPageviewlessUTMEquivalence ports PULSE-224's own regression fixture
// (TestPulse224IndependentCampaignsIncludingPageviewlessUTM, today_single_pass_pulse224_
// verification_test.go, scenario 5) to the ClickHouse engine: a UTM-tagged session whose ONLY
// qualifying event is a custom event, never a pageview. c_out (today_single_pass_ch_sql.go)
// builds that session's vid via a LEFT ASOF JOIN that finds no enclosing visit (there is none —
// the session never had a pageview), so its later `LEFT JOIN ch_visits v ON v.vid = sl.vid`
// finds no match either. The final statement carries no `SETTINGS join_use_nulls = 1` (see
// buildTodaySinglePassCHFinalQuery's own doc comment on why), so an unmatched `v.event_count`
// reads ClickHouse's type-default 0, never NULL — a literal `1 AS visits` in c_out's cc
// subquery counted that no-match row as a real visit regardless, turning the campaign row's
// correctly-unmeasured (nil) bounce rate into a confident, wrong 0%.
//
// p224vCompareEverything's generic oracle comparison already catches this on its own
// (p224vExactFloats/p224vFloatsClose both fail on "nil vs 0.0"), so no bespoke float assertion
// is needed beyond the belt-and-suspenders direct check its Postgres twin also runs: the
// generic comparator would still pass if BOTH sides simply dropped the pageview-less row, which
// would hide a real bug just as easily.
func TestCHDashboardCampaignsPageviewlessUTMEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ch-cpv-1", visitorID: "ch-cpv-v1", path: "/landing",
		utmSource: "newsletter", utmMedium: "email", utmCampaign: "oct-launch",
		ts: rrTodayTS(3 * time.Hour), engagedDuration: rrF64(22)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ch-cpv-1", visitorID: "ch-cpv-v1", eventName: "signup",
		utmSource: "newsletter", utmMedium: "email", utmCampaign: "oct-launch",
		ts: rrTodayTS(3*time.Hour - 3*time.Second)})
	// The pageview-less UTM session: a custom event only, no pageview anywhere in its session —
	// the exact shape c_out's LEFT ASOF JOIN cannot attach to any visit.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ch-cpv-2", visitorID: "ch-cpv-v2", eventName: "click",
		utmSource: "ads", utmMedium: "cpc", ts: rrTodayTS(1 * time.Hour)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	dash := chBuild(t, cc, siteID, "hour", 10, false)
	today := rrDayStart(0)
	p224vCompareEverything(t, ctx, c, siteID, today, rrLiveEnd(today), rrTZ, "hour", 10, 250, 100, false, dash)

	found := false
	for _, camp := range dash.Campaigns {
		if camp.Source == "ads" && camp.Medium == "cpc" {
			found = true
			if camp.Visitors != 1 || camp.Pageviews != 1 {
				t.Errorf("pageview-less utm campaign row: got visitors=%d pageviews=%d, want 1/1 (one qualifying utm event)", camp.Visitors, camp.Pageviews)
			}
			if camp.BounceRate != nil || camp.AvgDuration != nil {
				t.Errorf("pageview-less utm campaign row must carry unmeasured (nil) rates, got bounce=%v avg=%v", camp.BounceRate, camp.AvgDuration)
			}
		}
	}
	if !found {
		t.Error("the pageview-less utm campaign row (source=ads, medium=cpc) is missing from the ClickHouse engine's result entirely")
	}
}

func TestCHDashboardHideUnknownLocationsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ch-hu-1", visitorID: "ch-hu-v1", path: "/a", country: "BE",
		ts: rrTodayTS(2 * time.Hour), engagedDuration: rrF64(5)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ch-hu-2", visitorID: "ch-hu-v2", path: "/b", country: "",
		ts: rrTodayTS(1 * time.Hour), engagedDuration: rrF64(5)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	for _, hide := range []bool{false, true} {
		dash := chBuild(t, cc, siteID, "hour", 10, hide)
		today := rrDayStart(0)
		p224vCompareEverything(t, ctx, c, siteID, today, rrLiveEnd(today), rrTZ, "hour", 10, 250, 100, hide, dash)
	}
}

func TestCHDashboardEmptySiteEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	dash := chBuild(t, cc, siteID, "hour", 10, false)
	today := rrDayStart(0)
	p224vCompareEverything(t, ctx, c, siteID, today, rrLiveEnd(today), rrTZ, "hour", 10, 250, 100, false, dash)
}
