package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── PULSE-224: the Today single-pass build's Go-side plumbing ────────────────────────────────
//
// Spec: an internal note buildDashboard (stats.go)
// decides eligibility and mode; this file is the two things that decision calls into:
// fillFromTodayDashboard copies a successful build onto the response, and
// shadowCompareTodaySinglePass is shadow mode's off-response-path comparison.

// fillFromTodayDashboard copies every card GetTodayDashboard answered onto response, in place
// of the 20 individual field assignments the per-card goroutines make. RealtimeVisitors is NOT
// here — the caller fills it from its own concurrent GetRealtimeVisitorsCount call (spec §1.2).
func fillFromTodayDashboard(response *DashboardResponse, dash *database.TodayDashboard) {
	response.Stats = dash.Stats
	response.DailyStats = dash.DailyStats
	response.TopPages = dash.TopPages
	response.EntryPages = dash.EntryPages
	response.ExitPages = dash.ExitPages
	response.TopReferrers = dash.TopReferrers
	response.Channels = dash.Channels
	response.Languages = dash.Languages
	response.LanguageGroups = dash.LanguageGroups
	response.Timezones = dash.Timezones
	response.Countries = dash.Countries
	response.Cities = dash.Cities
	response.Regions = dash.Regions
	response.Browsers = dash.Browsers
	response.OS = dash.OS
	response.Devices = dash.Devices
	response.ScreenResolutions = dash.ScreenResolutions
	response.Campaigns = dash.Campaigns
	response.GoalCounts = dash.GoalCounts
	response.ScrollDepth = dash.ScrollDepth
}

// tspShadowTimeout bounds a shadow-mode comparison run — generous relative to
// TODAY_SINGLE_PASS_TIMEOUT because nothing on a request path is waiting for it, but still
// bounded so a stuck shadow run cannot accumulate forever on a busy pod.
const tspShadowTimeout = 30 * time.Second

// shadowCompareTodaySinglePass runs the single pass on a context independent of the request
// that triggered it (shadow mode never affects what that request receives) and compares it
// against the per-card response already served. It never panics the caller — it runs in its
// own goroutine, with its own recover, because a bug in a monitoring comparator must not be
// able to take down a request-serving goroutine it has no other connection to.
func shadowCompareTodaySinglePass(db *database.Client, in database.TodaySinglePassInput, want *DashboardResponse, siteID string) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("today single pass shadow comparison panicked", "siteID", siteID, "recover", r)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), tspShadowTimeout)
	defer cancel()

	dash, err := db.GetTodayDashboard(ctx, in)
	if err != nil {
		// * ineligible/timeout/error here is not itself a mismatch — it is simply not a sample
		// * this pass can compare. Nothing is logged: an ineligible shadow sample is exactly as
		// * uninteresting as an ineligible "on" build.
		return
	}
	got := &DashboardResponse{}
	fillFromTodayDashboard(got, dash)

	diffs := tspShadowDiffs(got, want)
	if len(diffs) == 0 {
		metrics.DashboardTodaySinglePassTotal.WithLabelValues("shadow_match").Inc()
		return
	}
	metrics.DashboardTodaySinglePassTotal.WithLabelValues("shadow_mismatch").Inc()
	// * Card and field names and counts only — a path, a referrer or a goal name is
	// * visitor-supplied, and this is a log line, not a place to carry it (the same rule the
	// * equivalence tests' own table in the spec documents: compare counts, never values, in
	// * anything that leaves the process).
	slog.Warn("today single pass shadow mismatch", "siteID", siteID, "diffs", diffs)
}

// tspShadowDiffs is a coarse, card-level comparison: row counts and a handful of aggregate
// fields per card. It is a MONITORING signal, not the correctness oracle — the oracle is the
// DB-backed equivalence test (today_single_pass_equivalence_test.go), which applies the spec's
// full §5.1 rule (ranked-key sequences, tie-group membership, float tolerance). This comparator
// deliberately tolerates exactly what that test documents as an accepted, named divergence
// (tie order on a ranked card, the sub-1e-9-relative float noise on the two duration averages)
// by comparing counts rather than positions, so it does not cry wolf on those on a live pod.
func tspShadowDiffs(got, want *DashboardResponse) []string {
	var diffs []string
	add := func(cond bool, label string) {
		if cond {
			diffs = append(diffs, label)
		}
	}
	if got.Stats != nil && want.Stats != nil {
		add(got.Stats.Pageviews != want.Stats.Pageviews, "headline.pageviews")
		add(got.Stats.Visitors != want.Stats.Visitors, "headline.visitors")
		add(got.Stats.Visits != want.Stats.Visits, "headline.visits")
	} else {
		add((got.Stats == nil) != (want.Stats == nil), "headline.presence")
	}
	add(len(got.DailyStats) != len(want.DailyStats), "series.count")
	add(len(got.TopPages) != len(want.TopPages), "page.count")
	add(len(got.EntryPages) != len(want.EntryPages), "entry.count")
	add(len(got.ExitPages) != len(want.ExitPages), "exit.count")
	add(len(got.TopReferrers) != len(want.TopReferrers), "referrer.count")
	add(len(got.Channels) != len(want.Channels), "channel.count")
	add(len(got.Languages) != len(want.Languages), "language.count")
	add(len(got.LanguageGroups) != len(want.LanguageGroups), "language_group.count")
	add(len(got.Timezones) != len(want.Timezones), "timezone.count")
	add(len(got.Countries) != len(want.Countries), "country.count")
	add(len(got.Cities) != len(want.Cities), "city.count")
	add(len(got.Regions) != len(want.Regions), "region.count")
	add(len(got.Browsers) != len(want.Browsers), "browser.count")
	add(len(got.OS) != len(want.OS), "os.count")
	add(len(got.Devices) != len(want.Devices), "device.count")
	add(len(got.ScreenResolutions) != len(want.ScreenResolutions), "screen_resolution.count")
	add(len(got.Campaigns) != len(want.Campaigns), "campaign.count")
	add(len(got.GoalCounts) != len(want.GoalCounts), "goal.count")
	if got.ScrollDepth != nil && want.ScrollDepth != nil {
		add(*got.ScrollDepth != *want.ScrollDepth, "scroll")
	} else {
		add((got.ScrollDepth == nil) != (want.ScrollDepth == nil), "scroll.presence")
	}
	return diffs
}
