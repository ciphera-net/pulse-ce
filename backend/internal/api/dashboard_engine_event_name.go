package api

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── event_name on the ClickHouse dashboard build ───────────────────────────────────────────
//
// The per-card Postgres path reads TWO populations for one dashboard request
// (buildDashboardOnce, stats.go): every pageview card takes database.StripEventNameFilter(filters),
// because those readers hard-code event_name = 'pageview' and an event_name predicate would only
// empty them, while goals and campaigns take the FULL filter set, because they are the two cards
// that read custom events.
//
// The raw ClickHouse build has ONE row source. The filter's `where` is spliced into ch_src
// (buildCHSrcSQL) and every later stage reads from it, so with an event_name filter every pageview
// row was dropped before ch_marks and each pageview card came back empty while the Postgres path
// answered it (measured on the filtered long-range lane's fixture: 8 pageviews against 0 for
// event_name is signup). Goals and campaigns were already right, for the reason the per-card arms
// (chGoalsArm, chListArm) are: a pageview row passes an event_name predicate iff the predicate is
// true of 'pageview', uniformly across all pageview rows, which is exactly what the Postgres
// campaigns query does too.
//
// The fix keeps the SQL as it is and splits at the seam instead. An event_name request runs two
// shared builds: the STRIPPED set (a nil filter, i.e. the existing unfiltered build, when nothing
// is left) for every pageview card, and the FULL set for goals and campaigns. Each is the text and
// the shared-build key a per-card arm already runs and proves (the 54-case matrix for the stripped
// half, chGoalsArm and chListArm for the full one), so the setup-schema cache, chevents.Source and
// their equivalence suites see no new statement, and a dashboard load now shares builds with the
// card reads of the same page. Plan: an internal note
// section 10.

// chEventNameSplit returns the filter set the pageview cards read (event_name removed) and whether
// the request names event_name at all. split is false for a request with no event_name filter, and
// then pageview is an equal copy of filters.
func chEventNameSplit(filters []database.DimensionFilter) (pageview []database.DimensionFilter, split bool) {
	pageview = database.StripEventNameFilter(filters)
	return pageview, len(pageview) != len(filters)
}

// sharedBuildForFilters is sharedBuildOrDirect for a dashboard request. Without an event_name
// filter it is exactly sharedBuildOrDirect. With one it runs the two builds described above, one
// after the other: the shape is rare, and each build takes its own CLICKHOUSE_LIVE_CONCURRENCY
// slot (acquired inside sharedBuildOrDirect), so running them in parallel could starve a pod
// configured with two slots against its own request.
//
// filter and filters are the request's FULL compiled and parsed filter set, as for
// sharedBuildOrDirect; the stripped half is derived here.
//
// Both halves run under the caller's one context, so one DASHBOARD_CH_TIMEOUT (30 s in production)
// covers both builds and both live-slot waits; at ~0.5 s a build that is ample. Known limit (review,
// 19-10-2026): an event_name-ONLY request builds its pageview half as the raw UNFILTERED build over
// the range, because the dashboard route asks for raw builds. On a site large enough for the row
// guard to refuse an unfiltered raw range (the largest site once did at 7 days) that request errors
// where the card arms of the same key are served from per-day state. Routing that half through the
// day-state path needs the dashboard route's own shape rules (interval, live, Today alone), so it is
// a follow-up, not part of this fix: an internal note
func sharedBuildForFilters(ctx context.Context, cfg DashboardEngineConfig, cc *chdash.Client, siteID string, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration, filter *CompiledDashboardFilter, pf database.PageFilters, live bool, source sharedBuildSource) (*chdash.SharedBuild, error) {
	pv, split := chEventNameSplit(pf.Dimensions)
	if !split {
		return sharedBuildOrDirect(ctx, cfg, cc, siteID, in, snapshotAt, watermarkBudget, filter, pf, live, source)
	}
	// * chListFilterOrNil is nil for an empty set, so an event_name-only request takes the
	// * existing unfiltered build (GetDashboardCH, its own key, day_page_time on the day series).
	pvSB, err := sharedBuildOrDirect(ctx, cfg, cc, siteID, in, snapshotAt, watermarkBudget, chListFilterOrNil(database.PageFilters{Dimensions: pv}), database.PageFilters{Dimensions: pv}, live, source)
	if err != nil {
		return nil, err
	}
	evSB, err := sharedBuildOrDirect(ctx, cfg, cc, siteID, in, snapshotAt, watermarkBudget, filter, pf, live, source)
	if err != nil {
		return nil, err
	}
	return mergeEventNameBuilds(pvSB, evSB), nil
}

// mergeEventNameBuilds returns pv, the build over the stripped filters, with Campaigns and
// GoalCounts taken from ev, the build over the full set: the only two cards the Postgres path
// reads under the event_name predicate. Neither input is modified, and the result owns a copy of
// pv's Dash, because both are shared, read concurrently, by every caller holding them
// (chdash.SharedBuild.Dash).
//
// SnapshotAt is the older of the two: the merged build is only known complete through the earlier
// instant, and the dashboard's Redis compare-and-set must never be shown a fresher one than that
// (the PULSE-223 note on buildDashboardViaClickHouse). BuiltLimit is the smaller, so the response
// truncation never assumes rows a half does not hold. FromDaystate follows pv, the build every
// pageview card is read from: the full half carries a filter, and a filtered build never answers
// from per-day state. (The dashboard route asks for the raw build only, so today both are false.)
func mergeEventNameBuilds(pv, ev *chdash.SharedBuild) *chdash.SharedBuild {
	dash := *pv.Dash
	dash.Campaigns = ev.Dash.Campaigns
	dash.GoalCounts = ev.Dash.GoalCounts
	snap := pv.SnapshotAt
	if ev.SnapshotAt.Before(snap) {
		snap = ev.SnapshotAt
	}
	return &chdash.SharedBuild{Dash: &dash, SnapshotAt: snap, BuiltLimit: min(pv.BuiltLimit, ev.BuiltLimit), FromDaystate: pv.FromDaystate}
}
