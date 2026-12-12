package database_test

// ══════════════════════════════════════════════════════════════════════════════════════════
// PULSE-224 round 2 — INDEPENDENT re-verification, committed half (task Part B).
// ══════════════════════════════════════════════════════════════════════════════════════════
//
// Fills two gaps the round-1 independent suite (today_single_pass_pulse224_verification_test.go)
// and the D2/D3 review suite (today_single_pass_d2_d3_test.go) left open, now that D2 (a key
// tie-break on every ranked card) and D3 (an id tie-break on every visit-marking window) are both
// in BOTH paths (commit 22df3821):
//
//  1. The existing D2 tie-at-limit test (TestPulse224D2TieGroupAtLimitReturnsSameMembersBothPaths)
//     covers exactly one ranked card shape — a standard dimension (referrer). The task's own list
//     is six: dimension, pages, entry, exit, campaigns, goals. This file adds the five missing
//     ones. Each seeds a tie group strictly larger than the limit and asserts the single pass and
//     the per-card path keep the IDENTICAL member set — not merely the same row count — at the
//     cut, which is the exact failure mode a missing or inconsistent tie-break produces.
//  2. No seeded scenario anywhere in the suite varies MORE THAN ONE dimension inside the SAME
//     visit at once. Spec §3.3's own warning (the v7/v8 prototype bug: grouping a non-uniform
//     visit's slice rows by the dimension's RAW input instead of its mapped VALUE double-counts a
//     visit whenever two raw inputs map to one value) is exercised only by luck on any fixture
//     that happens not to contain such a visit — the production spec says outright "the fixture
//     has no such visit, so it did not show; the equivalence test must cover it." This file adds
//     exactly that visit: one session whose three pageviews vary country, city, browser, os and
//     device simultaneously, AND whose referrer varies between two different search engines that
//     map to the SAME channel value ("Organic Search") — the literal raw-differs/value-agrees
//     shape the warning describes, on the channel dimension specifically.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── tie-at-limit, the five remaining ranked card shapes ──────────────────────────────────────

// TestPulse224R2TieGroupAtLimitPages: four distinct paths, each visited by exactly one visitor
// with exactly one pageview — a full four-way tie on (pageviews, visitors), the page card's own
// ranking key (pages rank by views, not visitors — the one dimension exempt from the visitors-
// desc rule). limit=2 forces a real cut through the tie.
func TestPulse224R2TieGroupAtLimitPages(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	paths := []string{"/zzz", "/mmm", "/aaa", "/qqq"}
	for i, p := range paths {
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: fmt.Sprintf("tp-s%d", i), visitorID: fmt.Sprintf("tp-v%d", i),
			path: p, ts: at(time.Duration(i+1) * time.Hour), engagedDuration: rrF64(5),
		})
	}

	const limit = 2
	wantPerCard, err := c.GetTopPages(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetTopPages: %v", err)
	}
	if len(wantPerCard) != limit {
		t.Fatalf("fixture sanity: expected a real %d-row cut, got %d: %+v", limit, len(wantPerCard), wantPerCard)
	}

	dash := r2Build(t, c, siteID, today, end, limit)
	if len(dash.TopPages) != limit {
		t.Fatalf("single pass: expected %d rows, got %d: %+v", limit, len(dash.TopPages), dash.TopPages)
	}

	got, want := map[string]bool{}, map[string]bool{}
	for _, p := range dash.TopPages {
		got[p.Path] = true
	}
	for _, p := range wantPerCard {
		want[p.Path] = true
	}
	for p := range want {
		if !got[p] {
			t.Errorf("page tie at limit: per-card kept %q, single pass did not (per-card=%v single-pass=%v)", p, wantPerCard, dash.TopPages)
		}
	}
	for _, want := range []string{"/aaa", "/mmm"} { // D2's default-collation tie-break: alphabetically first two
		if !got[want] {
			t.Errorf("page tie at limit: expected alphabetically-first %q to survive, single pass returned %v", want, dash.TopPages)
		}
	}
}

// TestPulse224R2TieGroupAtLimitEntryExit: four single-pageview visits at four distinct paths —
// each page is both the entry and the exit of its own one-page visit, so entry and exit tie
// identically on (visits=1, visitors=1) across all four. limit=2 cuts the tie on both cards at once.
func TestPulse224R2TieGroupAtLimitEntryExit(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	paths := []string{"/zzz", "/mmm", "/aaa", "/qqq"}
	for i, p := range paths {
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: fmt.Sprintf("te-s%d", i), visitorID: fmt.Sprintf("te-v%d", i),
			path: p, ts: at(time.Duration(i+1) * time.Hour), engagedDuration: rrF64(5),
		})
	}

	const limit = 2
	for _, card := range []struct {
		name      string
		perCard   func() ([]*database.TopPage, error)
		fromDash  func(*database.TodayDashboard) []*database.TopPage
		wantAlpha []string
	}{
		{"entry", func() ([]*database.TopPage, error) { return c.GetEntryPages(ctx, siteID, today, end, limit, nil) },
			func(d *database.TodayDashboard) []*database.TopPage { return d.EntryPages }, []string{"/aaa", "/mmm"}},
		{"exit", func() ([]*database.TopPage, error) { return c.GetExitPages(ctx, siteID, today, end, limit, nil) },
			func(d *database.TodayDashboard) []*database.TopPage { return d.ExitPages }, []string{"/aaa", "/mmm"}},
	} {
		t.Run(card.name, func(t *testing.T) {
			wantPerCard, err := card.perCard()
			if err != nil {
				t.Fatalf("%s per-card: %v", card.name, err)
			}
			if len(wantPerCard) != limit {
				t.Fatalf("fixture sanity: expected a real %d-row cut, got %d: %+v", limit, len(wantPerCard), wantPerCard)
			}
			dash := r2Build(t, c, siteID, today, end, limit)
			gotDash := card.fromDash(dash)
			if len(gotDash) != limit {
				t.Fatalf("single pass %s: expected %d rows, got %d: %+v", card.name, limit, len(gotDash), gotDash)
			}
			got, want := map[string]bool{}, map[string]bool{}
			for _, p := range gotDash {
				got[p.Path] = true
			}
			for _, p := range wantPerCard {
				want[p.Path] = true
			}
			for p := range want {
				if !got[p] {
					t.Errorf("%s tie at limit: per-card kept %q, single pass did not (per-card=%v single-pass=%v)", card.name, p, wantPerCard, gotDash)
				}
			}
			for _, w := range card.wantAlpha {
				if !got[w] {
					t.Errorf("%s tie at limit: expected alphabetically-first %q to survive, single pass returned %v", card.name, w, gotDash)
				}
			}
		})
	}
}

// TestPulse224R2TieGroupAtLimitCampaigns: four distinct utm_source values, each on one
// pageview from one visitor — a four-way tie on (visitors DESC), campaigns' own ranking key.
func TestPulse224R2TieGroupAtLimitCampaigns(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	sources := []string{"zzz-src", "mmm-src", "aaa-src", "qqq-src"}
	for i, s := range sources {
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: fmt.Sprintf("tc-s%d", i), visitorID: fmt.Sprintf("tc-v%d", i),
			path: "/p", utmSource: s, utmMedium: "cpc", ts: at(time.Duration(i+1) * time.Hour), engagedDuration: rrF64(5),
		})
	}

	const limit = 2
	wantPerCard, err := c.GetCampaigns(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetCampaigns: %v", err)
	}
	if len(wantPerCard) != limit {
		t.Fatalf("fixture sanity: expected a real %d-row cut, got %d: %+v", limit, len(wantPerCard), wantPerCard)
	}

	dash := r2Build(t, c, siteID, today, end, limit)
	if len(dash.Campaigns) != limit {
		t.Fatalf("single pass: expected %d rows, got %d: %+v", limit, len(dash.Campaigns), dash.Campaigns)
	}

	got, want := map[string]bool{}, map[string]bool{}
	for _, cc := range dash.Campaigns {
		got[cc.Source] = true
	}
	for _, cc := range wantPerCard {
		want[cc.Source] = true
	}
	for s := range want {
		if !got[s] {
			t.Errorf("campaign tie at limit: per-card kept source %q, single pass did not (per-card=%v single-pass=%v)", s, wantPerCard, dash.Campaigns)
		}
	}
	for _, w := range []string{"aaa-src", "mmm-src"} { // D2 tie-break is the row's own key columns, source first
		if !got[w] {
			t.Errorf("campaign tie at limit: expected alphabetically-first source %q to survive, single pass returned %v", w, dash.Campaigns)
		}
	}
}

// TestPulse224R2TieGroupAtLimitGoals: four distinct event names, each firing once in one
// session — a four-way tie on (count DESC), goals' own ranking key. Goals' hand-rolled query has
// always ended its ORDER BY on event_name (default collation), so this is expected to pass even
// pre-D2 — it is pinned here because the task names goals explicitly among the six card types a
// tie-at-limit must be proven on, not because production measured a defect here.
func TestPulse224R2TieGroupAtLimitGoals(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	events := []string{"zzz_event", "mmm_event", "aaa_event", "qqq_event"}
	for i, e := range events {
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: fmt.Sprintf("tg-s%d", i), visitorID: fmt.Sprintf("tg-v%d", i),
			eventName: e, ts: at(time.Duration(i+1) * time.Hour),
		})
	}

	const limit = 2
	wantPerCard, err := c.GetGoalCounts(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetGoalCounts: %v", err)
	}
	if len(wantPerCard) != limit {
		t.Fatalf("fixture sanity: expected a real %d-row cut, got %d: %+v", limit, len(wantPerCard), wantPerCard)
	}

	dash := r2BuildWithGoalsLimit(t, c, siteID, today, end, 10, limit)
	if len(dash.GoalCounts) != limit {
		t.Fatalf("single pass: expected %d rows, got %d: %+v", limit, len(dash.GoalCounts), dash.GoalCounts)
	}

	got, want := map[string]bool{}, map[string]bool{}
	for _, g := range dash.GoalCounts {
		got[g.EventName] = true
	}
	for _, g := range wantPerCard {
		want[g.EventName] = true
	}
	for e := range want {
		if !got[e] {
			t.Errorf("goal tie at limit: per-card kept %q, single pass did not (per-card=%v single-pass=%v)", e, wantPerCard, dash.GoalCounts)
		}
	}
	for _, w := range []string{"aaa_event", "mmm_event"} { // event_name ascending, default collation
		if !got[w] {
			t.Errorf("goal tie at limit: expected alphabetically-first %q to survive, single pass returned %v", w, dash.GoalCounts)
		}
	}
}

// TestPulse224R2D2TieGroupMembershipAtScale is TestPulse224D2TieGroupAtLimitReturnsSameMembersBothPaths
// with a WIDER tie group (12 members, not 4). Measured while building this round's mutation check:
// PostgreSQL's small-array sort fallback (insertion sort below its quicksort threshold) is STABLE,
// so a tied ORDER BY with only 3-6 members can accidentally come out in the same (alphabetical, by
// GROUP BY pre-sort) order on both paths even with NO explicit tie-break at all — the 4-member
// existing test does not actually exercise the D2 regression it is named for; this one does. (The
// existing 4-member test stays: its own value, the exact alphabetical-pick assertion, is still real
// and still worth pinning — this is additive, not a replacement.)
func TestPulse224R2D2TieGroupMembershipAtScale(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	referrers := []string{"mango", "fig", "zebra", "apple", "kiwi", "date", "walnut", "banana", "lime", "cherry", "grape", "yam"}
	for i, ref := range referrers {
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: fmt.Sprintf("d2w-s%d", i), visitorID: fmt.Sprintf("d2w-v%d", i),
			path: "/p", referrer: ref, ts: at(time.Duration(i+1) * time.Hour), engagedDuration: rrF64(5),
		})
	}

	const limit = 3
	wantPerCard, err := c.GetTopReferrers(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetTopReferrers: %v", err)
	}
	if len(wantPerCard) != limit {
		t.Fatalf("fixture sanity: expected a real %d-row cut, got %d: %+v", limit, len(wantPerCard), wantPerCard)
	}

	dash := r2Build(t, c, siteID, today, end, limit)
	if len(dash.TopReferrers) != limit {
		t.Fatalf("single pass: expected %d rows, got %d: %+v", limit, len(dash.TopReferrers), dash.TopReferrers)
	}

	got, want := map[string]bool{}, map[string]bool{}
	for _, r := range dash.TopReferrers {
		got[r.Referrer] = true
	}
	for _, r := range wantPerCard {
		want[r.Referrer] = true
	}
	for r := range want {
		if !got[r] {
			t.Errorf("D2 at scale: per-card kept %q, single pass did not (per-card=%v single-pass=%v)", r, wantPerCard, dash.TopReferrers)
		}
	}
	for _, w := range []string{"apple", "banana", "cherry"} { // default-collation alphabetical first 3 of the 12-way tie
		if !got[w] {
			t.Errorf("D2 at scale: expected alphabetically-first %q to survive a limit=%d cut, single pass returned %v", w, limit, dash.TopReferrers)
		}
	}
}

// ─── a visit non-uniform on SEVERAL dimensions at once (spec §3.3's own named gap) ────────────

// TestPulse224R2VisitNonUniformOnSeveralDimensionsAtOnce seeds one three-pageview visit that
// varies country, city, browser, os and device_type simultaneously, AND varies referrer between
// two different search engines ("google.com", "bing.com") that both map to the SAME channel
// value ("Organic Search") — channel is uniform BY VALUE while its raw input (referrer) is not,
// the exact shape spec §3.3's warning describes ("grouping by raw... counts such a visit twice").
// A single pass that (incorrectly) grouped nu_slice by raw referrer instead of mapped channel
// value would emit TWO channel="Organic Search" rows for this one visit (double-counting its
// pageviews/visitor), rather than the one correct uniform-by-value row.
func TestPulse224R2VisitNonUniformOnSeveralDimensionsAtOnce(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	const sess, visitor = "mu-s1", "mu-v1"
	rrSeedEvent(t, c, siteID, rrEvent{
		sessionID: sess, visitorID: visitor, path: "/a", referrer: "google.com",
		country: "BE", city: "Ghent", browser: "Chrome", os: "Windows", deviceType: "desktop",
		ts: at(1 * time.Hour), engagedDuration: rrF64(5),
	})
	rrSeedEvent(t, c, siteID, rrEvent{
		sessionID: sess, visitorID: visitor, path: "/b", referrer: "bing.com",
		country: "FR", city: "Paris", browser: "Firefox", os: "macOS", deviceType: "desktop",
		ts: at(1*time.Hour + 10*time.Second), engagedDuration: rrF64(7),
	})
	rrSeedEvent(t, c, siteID, rrEvent{
		sessionID: sess, visitorID: visitor, path: "/c", referrer: "google.com",
		country: "DE", city: "Berlin", browser: "Safari", os: "macOS", deviceType: "mobile",
		ts: at(1*time.Hour + 20*time.Second), engagedDuration: rrF64(9),
	})
	// A second, wholly uniform visit, so every dimension card has more than one row and the
	// non-uniform visit's slice rows are not the WHOLE card (a bug that double-counts only that
	// visit should not be masked by there being nothing else to compare against).
	rrSeedEvent(t, c, siteID, rrEvent{
		sessionID: "mu-s2", visitorID: "mu-v2", path: "/solo", referrer: "google.com",
		country: "BE", city: "Ghent", browser: "Chrome", os: "Windows", deviceType: "desktop",
		ts: at(3 * time.Hour), engagedDuration: rrF64(4),
	})

	// Fixture sanity: confirm the shape this test claims before asserting anything about it.
	wantChannels, err := c.GetChannelStats(ctx, siteID, today, end, nil)
	if err != nil {
		t.Fatalf("GetChannelStats: %v", err)
	}
	var organicSearch *database.ChannelStat
	for _, ch := range wantChannels {
		if ch.Channel == "Organic Search" {
			organicSearch = ch
		}
	}
	if organicSearch == nil {
		t.Fatalf("fixture sanity: expected an \"Organic Search\" channel row from the oracle, got %+v", wantChannels)
	}
	// Both visits are organic search (google.com/bing.com, and the second visit's own google.com):
	// 4 pageviews total (3 from the multi-dim visit + 1 from the solo visit), 2 visitors.
	if organicSearch.Pageviews != 4 || organicSearch.Visitors != 2 {
		t.Fatalf("fixture sanity: expected Organic Search pv=4 v=2 (one row, not split by raw referrer), oracle gave pv=%d v=%d",
			organicSearch.Pageviews, organicSearch.Visitors)
	}
	var organicCount int
	for _, ch := range wantChannels {
		if ch.Channel == "Organic Search" {
			organicCount++
		}
	}
	if organicCount != 1 {
		t.Fatalf("fixture sanity: the oracle itself returned %d \"Organic Search\" rows, want exactly 1 — the fixture doesn't test what this comment claims", organicCount)
	}

	dash := r2Build(t, c, siteID, today, end, 10)
	p224vCompareEverything(t, ctx, c, siteID, today, end, rrTZ, "hour", 10, 250, 100, false, dash)

	// Directly re-assert the no-double-count property against the single pass's own output,
	// independent of the generic comparator (which would also pass if BOTH sides double-counted
	// identically — a correlated bug the comparator alone cannot see).
	var spOrganic, spOrganicCount int
	for _, ch := range dash.Channels {
		if ch.Channel == "Organic Search" {
			spOrganic = ch.Pageviews
			spOrganicCount++
		}
	}
	if spOrganicCount != 1 {
		t.Errorf("single pass emitted %d \"Organic Search\" rows for a channel that is uniform BY VALUE across a visit with two different raw referrers — want exactly 1 (spec §3.3's warning: grouping by raw value, not mapped value, counts such a visit twice)", spOrganicCount)
	}
	if spOrganic != 4 {
		t.Errorf("single pass \"Organic Search\" pageviews = %d, want 4 (a double-count from grouping by raw referrer would read 5: the multi-dim visit's pageviews counted in two rows)", spOrganic)
	}

	// The dimensions that genuinely vary within the multi-dim visit (country, city, browser, os,
	// device) must each report BE's contribution correctly merged with the solo visit's — a
	// cross-check that the multi-dim visit's OTHER varying dimensions aren't themselves silently
	// dropping or duplicating pageviews while channel happens to come out right.
	wantCountries, err := c.GetCountryStats(ctx, siteID, today, end, 250, nil, false)
	if err != nil {
		t.Fatalf("GetCountryStats: %v", err)
	}
	var be *database.CountryStat
	for _, cs := range wantCountries {
		if cs.Country == "BE" {
			be = cs
		}
	}
	if be == nil || be.Pageviews != 2 || be.Visitors != 2 {
		t.Fatalf("fixture sanity: expected BE pv=2 v=2 (one page from the multi-dim visit + the whole solo visit), oracle gave %+v", be)
	}
}

// ─── shared helpers ────────────────────────────────────────────────────────────────────────────

func r2Build(t *testing.T, c *database.Client, siteID string, today, end time.Time, limit int) *database.TodayDashboard {
	return r2BuildWithGoalsLimit(t, c, siteID, today, end, limit, 100)
}

func r2BuildWithGoalsLimit(t *testing.T, c *database.Client, siteID string, today, end time.Time, limit, goalsLimit int) *database.TodayDashboard {
	t.Helper()
	now := time.Now()
	seriesEnd := end
	if now.Before(seriesEnd) {
		seriesEnd = now
	}
	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: today, EndDate: end, Timezone: rrTZ, Loc: rrLoc,
		SeriesEnd: seriesEnd, Interval: "hour", Limit: limit,
		CountryLimit: 250, GoalsLimit: goalsLimit,
	}
	dash, err := c.GetTodayDashboard(context.Background(), in)
	if err != nil {
		t.Fatalf("GetTodayDashboard: %v", err)
	}
	return dash
}
