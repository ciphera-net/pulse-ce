package api

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── PULSE-260: the ClickHouse day-state read path's decision layer ──────────────────────────
//
// Design: an internal note §4.1 "Read path", §4.9
// Phase 3/4. Kept in its OWN file, the same discipline dashboard_engine_range.go documents for
// itself: this file owns WHICH requests reach chdash.GetDashboardDaystate and what happens with
// the answer (on vs shadow, the fallback chain, the per-site last-viewed record); chdash owns
// the mechanics (eligibility per day, the on-demand build, the card-group merge). stats.go's
// call site combines this file's gate with the existing raw-ClickHouse/Postgres fallback chain
// with a plain `if`/fallthrough, exactly as the gate-fixer file already does for the raw engine.

// DaystateEngineConfig is PULSE-260's own runtime config, installed once at boot
// (SetDaystateEngineConfig) — mirrors DashboardEngineConfig's install-once-behind-a-mutex
// pattern deliberately, so the two engines' kill switches read the same way in code as they do
// in the env var table.
type DaystateEngineConfig struct {
	// Mode is "off" (default), "shadow" or "on".
	Mode string
	// OpenDayMode is "off" (default) or "on" — passed straight through to
	// chdash.Client.GetDashboardDaystate; see config.Config.DaystateOpenDay's own doc comment.
	OpenDayMode string
	// Client is the pooled ClickHouse connection — the SAME *chdash.Client DashboardEngineConfig
	// may already be using for Today, reused rather than a second pool to one ClickHouse replica
	// (nil when Mode is "off" and CLICKHOUSE_ADDR was never set for EITHER engine).
	Client *chdash.Client
}

var (
	daystateEngineMu  sync.RWMutex
	daystateEngineCfg DaystateEngineConfig
)

// SetDaystateEngineConfig installs the runtime config. Called once at boot; a test that never
// calls it gets the zero value (Mode "", which daystateMode() below treats as "off" — never
// configured behaves exactly like today, the same guarantee DashboardEngineConfig's own zero
// value gives).
func SetDaystateEngineConfig(cfg DaystateEngineConfig) {
	daystateEngineMu.Lock()
	daystateEngineCfg = cfg
	daystateEngineMu.Unlock()
}

func daystateEngineConfig() DaystateEngineConfig {
	daystateEngineMu.RLock()
	defer daystateEngineMu.RUnlock()
	return daystateEngineCfg
}

func daystateMode(cfg DaystateEngineConfig) string {
	if cfg.Mode == "" {
		return "off"
	}
	return cfg.Mode
}

func daystateOpenDayMode(cfg DaystateEngineConfig) string {
	if cfg.OpenDayMode == "" {
		return "off"
	}
	return cfg.OpenDayMode
}

// daystateShapeEligible decides whether this request's SHAPE could ever be answered by the
// day-state read path, independent of whether the data itself turns out to be built and fresh
// (chdash.GetDashboardDaystate decides that). Multi-day ranges AND Yesterday (a one-day range
// that is NOT today) qualify; Today-as-a-single-day never does — that stays on
// TodaySinglePass/the raw ClickHouse engine, which this flag does not touch. No filters (§4.7,
// design ruling Q5, a later phase), no imported history in range (the ClickHouse side has no
// visibility into it at all, the same precondition chDashboardEligible already states for the
// raw engine).
func daystateShapeEligible(cfg DaystateEngineConfig, pf database.PageFilters, importSpanIsNil bool, interval string, startDate, endDate time.Time, loc *time.Location) bool {
	if daystateMode(cfg) == "off" {
		return false
	}
	if cfg.Client == nil {
		return false
	}
	// * PUL-16: in "on" mode an unreachable engine fails the build (buildDashboardOnce returns
	// * database.ErrClickHouseUnavailable) instead of making the request ineligible and silently
	// * served by Postgres. Shadow mode still skips its compare.
	if daystateMode(cfg) == "shadow" && !cfg.Client.Available() {
		return false
	}
	return daystateRangeShapeOK(pf, importSpanIsNil, interval, startDate, endDate, loc)
}

// daystateRangeShapeOK is daystateShapeEligible's pure half: the request SHAPE alone (no filters,
// no imported history, an hour/day interval — or the week/month a range past the day grain's cap
// resolves to, PUL-17 — a location, at least one day, and never Today alone), with no engine mode
// or client availability in it. Shared with the card readers' shared
// build (sharedBuildFromDaystate, PULSE-331) so a card and the dashboard route can never disagree
// about which ranges per-day state answers.
func daystateRangeShapeOK(pf database.PageFilters, importSpanIsNil bool, interval string, startDate, endDate time.Time, loc *time.Location) bool {
	return daystateRangeShape(pf, importSpanIsNil, interval, startDate, endDate, loc, false)
}

// daystateCardRangeShapeOK is the card readers' shape rule (narrowCardRead, sharedBuildFromDaystate):
// daystateRangeShapeOK, except that Today alone qualifies when DAYSTATE_OPEN_DAY is "on". The open
// day's state is then rebuilt continuously for viewed sites and read only while within
// chdash.DaystateOpenFreshnessBound (60 s; measured 37 s p50 / 44 s p95 on production 07-10-2026) —
// the same 60 s envelope the shared build's open-range TTL and the dashboard's own Redis cache
// already promise for the open day, so a card answers Today from state no staler than it would from
// either cache. A stale or missing open day is ErrDaystateIneligible and the card runs the raw
// build, as before. Measured before this: Today's /daily, /pages, /referrers, /countries and
// /browsers on the largest site took 2.3-3.0 s each on a cache miss — a raw multi-stage build per
// pod (ch_marks 1.4 s, ~480 MiB) — while yesterday's took 0.1-0.3 s from state.
// The dashboard route keeps daystateRangeShapeOK: its Today is warmed and served from Redis.
func daystateCardRangeShapeOK(pf database.PageFilters, interval string, startDate, endDate time.Time, loc *time.Location, openDayMode string) bool {
	return daystateRangeShape(pf, true, interval, startDate, endDate, loc, openDayMode == "on")
}

// daystateRangeShape is the shared body of the two shape rules; allowTodayAlone admits a range
// that is the open day by itself.
func daystateRangeShape(pf database.PageFilters, importSpanIsNil bool, interval string, startDate, endDate time.Time, loc *time.Location, allowTodayAlone bool) bool {
	if !pf.Empty() {
		return false
	}
	if !importSpanIsNil {
		return false
	}
	switch interval {
	case "hour", "day":
	case "week", "month":
		// PUL-17: "All time" on a site holding more than a year (GetDashboardHandler's
		// IntervalForSpan). Every card but the chart is the same at any interval, so per-day
		// state answers them as it does for a day-interval range, and the chart is the long-range
		// series the shared build merges beside them under one pin (chdash.Client.
		// GetSharedBuildDaystateResult). That build carries exactly the grain
		// database.LongRangeInterval names for the range, so any other pairing (unreachable from
		// a request: only IntervalForSpan picks week or month) is refused here rather than served
		// a build with no chart.
		if database.LongRangeInterval(startDate, endDate) != interval {
			return false
		}
	default:
		return false
	}
	if loc == nil {
		return false
	}
	if !daystateWholeDays(startDate, endDate, loc, time.Now()) {
		return false
	}
	days := chdash.DaystateDays(startDate, endDate, loc)
	if len(days) == 0 {
		return false
	}
	if len(days) == 1 && !allowTodayAlone {
		now := time.Now().In(loc)
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
		if days[0].Equal(today) {
			return false // Today alone: TodaySinglePass/raw-CH territory, not this flag's.
		}
	}
	return true
}

// daystateWholeDays reports whether [start, end] is made of WHOLE site-local days, the only shape
// per-day state can answer (PULSE-339): start on a site-local midnight, and end on a site-local day
// boundary (the last instant of a day, as end_date and the day presets give it, or a midnight), or
// inside today or later (a range open "until now", whose last day is the open day so far). A rolling
// window starts mid-day and is refused: the live ?minutes= view, "1h" and "24h". Per-day state would
// answer it with every whole day it touches — measured 06-10-2026, the largest site's 5-minute live
// list cards were answered with two whole days, between its local midnight and UTC midnight, for
// every poll, and "24h" is the up-to-48h overstatement D3 removed (18-08-2026) coming back.
func daystateWholeDays(start, end time.Time, loc *time.Location, now time.Time) bool {
	midnight := func(t time.Time) time.Time {
		l := t.In(loc)
		return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
	}
	if !start.Equal(midnight(start)) {
		return false
	}
	if end.Equal(midnight(end)) {
		return true
	}
	if lastInstant := end.Add(time.Microsecond); lastInstant.Equal(midnight(lastInstant)) {
		return true
	}
	return !end.Before(midnight(now))
}

// dashboardDaystateSharesBuild reports whether the dashboard route's day-state branch may join the
// card readers' shared build (PULSE-338) rather than running its own merge
// (buildDashboardViaDaystate), as far as the engine goes: a shared-build store and the ClickHouse
// engine on and reachable for this site. The range half is dashboardDaystateShareRangeOK.
func dashboardDaystateSharesBuild(cfg DashboardEngineConfig, siteID string) bool {
	if cfg.SharedBuilds == nil || cfg.Mode != "clickhouse" || !sharedBuildDaystateAvailable(cfg.Client) {
		return false
	}
	return siteEngineEligible(cfg, siteID)
}

// dashboardDaystateShareRangeOK is the range half of the dashboard route's join (PULSE-338): over
// DASHBOARD_CH_MAX_RANGE the shared flight is per-day state or nothing (errSharedBuildOverRange,
// PULSE-346), so any such range may join; inside the cap the flight runs the raw build when state
// cannot answer, and that raw result fills every card, so the range must pass the gate the list,
// series and goals arms apply before THEY reach the build: chDashboardRangeEligible (the range cap;
// its former RawOnly half went with the dashboard rollups).
func dashboardDaystateShareRangeOK(ctx context.Context, db *database.Client, siteID string, start, end time.Time) bool {
	if !chStatsRangeEligible(start, end) {
		return true
	}
	return chDashboardRangeEligible(start, end)
}

// errSharedBuildOverRange is a shared build's answer for a range over DASHBOARD_CH_MAX_RANGE that
// per-day state could not serve (PULSE-346): the raw multi-stage build is never run over that cap
// (its cost grows with every row in range, chDashboardRangeEligible's own doc comment), so the
// card read falls back to Postgres through its router, counted under the class
// "daystate_ineligible" (database.chreadErrorClass matches this text).
var errSharedBuildOverRange = errors.New("daystate: per-day state cannot answer a range over DASHBOARD_CH_MAX_RANGE")

// chOverRangeDaystateEligible admits a card read whose range is over DASHBOARD_CH_MAX_RANGE when
// per-day state may answer it (PULSE-346): DASHBOARD_CH_DAYSTATE "on", the client reachable, and
// the day-state shape (unfiltered, whole site-local days, never Today alone —
// daystateRangeShapeOK). Before this, every such read ran on Postgres untagged, with no fallback
// counted (measured 07-10-2026: 62 of 8,620 dated requests in 24 h, one 365-day dashboard 6.9 s).
// The read then goes through the shared build, which serves it from per-day state or fails with
// errSharedBuildOverRange — never the raw build. A range inside the cap returns false here: the
// caller's ordinary range gate decides it. Import spans are the caller's own earlier check, and a
// nil loc (a caller without the site) admits nothing.
func chOverRangeDaystateEligible(start, end time.Time, pf database.PageFilters, loc *time.Location) bool {
	if loc == nil || chStatsRangeEligible(start, end) {
		return false
	}
	dsCfg := daystateEngineConfig()
	if daystateMode(dsCfg) != "on" || !sharedBuildDaystateAvailable(dsCfg.Client) {
		return false
	}
	return daystateRangeShapeOK(pf, true, "day", start, end, loc)
}

// daystateOutcomeReason classifies a GetDashboardDaystate error for pulse_daystate_read_total —
// deliberately a smaller vocabulary than chFallbackReason's own ClickHouse-exception zoo (this
// function has no chdash.ClassifyError dependency of its own): ErrDaystateIneligible is the one
// case this path distinguishes by name (either more than one day needed an on-demand build, or
// the one that did exceeded the row budget — chdash's own doc comment on GetDashboardDaystate);
// everything else is "fallback_error".
func daystateOutcomeReason(err error) string {
	if errors.Is(err, chdash.ErrDaystateIneligible) {
		return "fallback_ineligible"
	}
	return "fallback_error"
}

// buildDashboardViaDaystate runs the day-state engine for an eligible build and assembles a
// *DashboardResponse exactly like buildDashboardViaClickHouse's own raw-engine branch does: the
// realtime count and goal display names run concurrently, through the SAME per-site/global
// semaphores runQuery uses, because they are still Postgres queries regardless of which engine
// answers everything else.
//
// 🔴 The day-state read itself is gated by the SAME pod-wide acquireDashboardCHLiveSlot
// (CLICKHOUSE_LIVE_CONCURRENCY) the raw ClickHouse engine's own single-pass query takes
// (dashboard_engine.go) — never siteSem/globalSem, which stay reserved for the realtime
// goroutine's Postgres queries above, same split buildDashboardViaClickHouse already makes.
// Review finding: cc.GetDashboardDaystate fans out to daystateMergeConcurrency (4) concurrent
// card-group queries internally, and nothing outside chdash bounded how many requests could each
// be doing that at once — unlike the raw engine, which has carried this exact gate since the
// PULSE-236 gate fixer specifically because concurrent ClickHouse load from this pod is what
// pushed the server to its memory cap once already (clickhouse.yaml's own incident note). Sharing
// ONE semaphore across both engines bounds their COMBINED concurrent heavy-query load against the
// same cluster, rather than letting each engine's own budget add on top of the other's. A gate
// timeout or busy signal is treated exactly like any other daystate error by the caller
// (stats.go): fall through to the raw engine (which then takes its turn on the same gate) and
// finally to Postgres.
func buildDashboardViaDaystate(ctx context.Context, cc *chdash.Client, db *database.Client, dashboardCache *cache.DashboardCache, siteID string, in database.TodaySinglePassInput, openDayMode string, siteSem, globalSem chan struct{}, base *DashboardResponse) (*DashboardResponse, *chdash.DaystateResult, error) {
	var realtimeCount int
	var realtimeErr error
	var goalNames map[string]string
	var goalNamesErr error
	var rtWg sync.WaitGroup
	rtWg.Add(1)
	go func() {
		defer rtWg.Done()
		release, err := acquireDashboardQuerySlots(ctx, siteSem, globalSem)
		if err != nil {
			realtimeErr = err
			return
		}
		defer release()
		realtimeCount, realtimeErr = realtimeVisitorsCount(ctx, db, siteID)
		if realtimeErr == nil {
			goalNames, goalNamesErr = db.GetGoalDisplayNames(ctx, siteID)
		}
	}()

	var result *chdash.DaystateResult
	var dsErr error
	releaseGate, gateErr := acquireDashboardCHLiveSlot(ctx)
	if gateErr != nil {
		dsErr = gateErr
	} else {
		result, dsErr = cc.GetDashboardDaystate(ctx, in, openDayMode)
		releaseGate()
	}
	rtWg.Wait()

	if realtimeErr != nil {
		return nil, nil, realtimeErr
	}
	if goalNamesErr != nil {
		return nil, nil, goalNamesErr
	}
	if dsErr != nil {
		return nil, nil, dsErr
	}

	response := assembleDaystateDashboardResponse(base, result.Dash, realtimeCount, goalNames)
	dashboardCache.SetRealtimeVisitors(ctx, siteID, realtimeCount)
	return response, result, nil
}

// assembleDaystateDashboardResponse composes a day-state build into the dashboard response. It is
// deliberately NOT assembleCHDashboardResponse: that function (the raw engine's, PULSE-282 F4)
// reads the series through chdash.SharedBuild.SeriesForInterval, i.e. TodayDashboard's
// SeriesHour/SeriesDay, which the day-state merge does not populate (it fills DailyStats for the
// request's own interval), and it truncates every card to the caller's limit, which the day-state
// merge already builds at. Routing a day-state result through it would serve an empty series.
func assembleDaystateDashboardResponse(base *DashboardResponse, dash *database.TodayDashboard, realtimeCount int, goalNames map[string]string) *DashboardResponse {
	fillFromTodayDashboard(base, dash)
	base.GoalCounts = chListTruncate(withGoalDisplayNames(dash.GoalCounts, goalNames), dashboardGoalRows)
	base.RealtimeVisitors = realtimeCount
	return base
}

// daystateShadowTimeout bounds a shadow-mode day-state comparison run — generous relative to
// DashboardCHTimeout because nothing on a request path is waiting for it, the same
// chShadowTimeout rationale.
const daystateShadowTimeout = 30 * time.Second

// daystateShadowSem bounds how many shadow-mode day-state comparisons run AT ONCE, pod-wide —
// its own small, fixed budget, the same chDashboardShadowSem shape: shadow runs are monitoring,
// never on a request path, and must never compete with real user work or with the raw engine's
// own shadow comparisons for anything, including each other piling up.
var daystateShadowSem = make(chan struct{}, 2)

// shadowCompareDaystate runs the day-state engine on a context independent of the request that
// triggered it and compares it against the response ALREADY SERVED (by whatever engine actually
// answered this request — Postgres, TodaySinglePass or the raw ClickHouse engine; day-state
// shadow mode never changes what the caller is comparing against, only adds a second opinion).
// Reuses tspShadowDiffs (dashboard_today_single_pass.go): the comparison shape is identical
// regardless of which engine is being checked.
func shadowCompareDaystate(cc *chdash.Client, siteID string, in database.TodaySinglePassInput, openDayMode string, want *DashboardResponse, servedSnapshotAt time.Time) {
	select {
	case daystateShadowSem <- struct{}{}:
	default:
		metrics.DaystateCompareTotal.WithLabelValues("skipped_busy").Inc()
		return
	}
	defer func() { <-daystateShadowSem }()

	defer func() {
		if r := recover(); r != nil {
			slog.Error("day-state shadow comparison panicked", "siteID", siteID, "recover", r)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), daystateShadowTimeout)
	defer cancel()

	result, err := cc.GetDashboardDaystate(ctx, in, openDayMode)
	if err != nil {
		if errors.Is(err, chdash.ErrDaystateIneligible) {
			metrics.DaystateCompareTotal.WithLabelValues("skipped_ineligible").Inc()
			return
		}
		metrics.DaystateCompareTotal.WithLabelValues("ch_error").Inc()
		slog.Warn("day-state shadow comparison failed", "siteID", siteID, "error", err)
		return
	}

	got := &DashboardResponse{}
	fillFromTodayDashboard(got, result.Dash)

	diffs := tspShadowDiffs(got, want)
	if len(diffs) == 0 {
		metrics.DaystateCompareTotal.WithLabelValues("equal").Inc()
		return
	}
	// A diff is not automatically a mismatch. The two answers are built at different instants: the
	// served one at servedSnapshotAt, the day-state one through result.SnapshotAt (the watermark, or
	// an older open/closed day's own build commit time — up to DaystateOpenFreshnessBound behind on
	// the open day). classifyShadowSkew measures the rows that landed after the EARLIER of the two
	// and calls the diff ingest_skew only when every diff's magnitude fits inside that count; a
	// closed range (end before that instant) stays strict.
	verdict, lateRows := classifyShadowSkew(ctx, cc, siteID, in, daystateShadowSkewSince(result.SnapshotAt, servedSnapshotAt), diffs, got, want)
	metrics.DaystateCompareTotal.WithLabelValues(verdict).Inc()
	if verdict == "ingest_skew" {
		slog.Info("day-state shadow difference explained by late rows", "siteID", siteID, "firstDiff", diffs[0],
			"diffCount", len(diffs), "lateRows", lateRows, "snapshotAt", result.SnapshotAt, "servedSnapshotAt", servedSnapshotAt)
		return
	}
	// First differing field name only, plus the total count — a path/referrer/goal name is
	// visitor-supplied and this is a log line, never a place to carry one (tspShadowDiffs' own
	// doc comment, reused verbatim).
	slog.Warn("day-state shadow mismatch", "siteID", siteID, "firstDiff", diffs[0], "diffCount", len(diffs),
		"lateRows", lateRows, "snapshotAt", result.SnapshotAt, "servedSnapshotAt", servedSnapshotAt,
		"builtOnDemand", result.BuiltOnDemand)
}

// daystateShadowSkewSince is the instant classifyShadowSkew measures late rows from: the EARLIER
// of the day-state answer's own snapshot and the served answer's. Rows created between the two
// are in one answer and not the other, whichever was built first. A zero served snapshot (no
// instant recorded) falls back to the day-state snapshot alone.
func daystateShadowSkewSince(daystateSnapshotAt, servedSnapshotAt time.Time) time.Time {
	if !servedSnapshotAt.IsZero() && servedSnapshotAt.Before(daystateSnapshotAt) {
		return servedSnapshotAt
	}
	return daystateSnapshotAt
}

// recordDaystateViewed marks siteID as viewed now — the contract with the eventual
// builder/scheduler (not part of this change): "priority: the open day of recently viewed
// sites" (design §4.1 "Scheduling"). Called by DaystateViewMiddleware after every successful
// dashboard read of the site (PULSE-350) — any range, Today alone, live, cards, share links.
// It used to be called only for daystate-SHAPE-eligible dashboard requests, which let a site
// viewed only on Today and live drop out of the builder's window mid-session.
//
// The builder is a separate process (cmd/pulse-daystate) and reads views from Postgres
// (daystate_site_views via daystatebuilder.RecentlyViewedSiteIDs), never from this process's
// memory, so the view is also persisted there — at most once per site per
// daystateViewPersistInterval per pod, off the request path. Without it the builder never sees a
// view, never keeps a viewed site's open day warm, and every DAYSTATE_OPEN_DAY=on read of a range
// that includes today finds that day stale.
func recordDaystateViewed(db *database.Client, siteID string) {
	now := time.Now()
	daystate.RecordViewed(siteID, now)
	if db == nil || !claimDaystateViewPersist(siteID, now) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), daystateViewPersistTimeout)
		defer cancel()
		if err := persistDaystateSiteView(ctx, db, siteID, now); err != nil {
			// Give the claim back so the next request retries instead of waiting out the interval.
			releaseDaystateViewPersist(siteID, now)
			slog.Warn("day-state: failed to record the site view for the builder", "siteID", siteID, "error", err)
		}
	}()
}

// daystateViewPersistInterval bounds how often one pod writes a site's view. The builder's
// "recently viewed" window is DAYSTATE_OPEN_DAY_WINDOW (30 min), so a minute's granularity loses
// nothing and keeps the write rate at most one row per site per minute per pod.
const daystateViewPersistInterval = time.Minute

// daystateViewPersistTimeout bounds one view write; it runs detached from the request.
const daystateViewPersistTimeout = 2 * time.Second

var (
	daystateViewPersistMu   sync.Mutex
	daystateViewPersistedAt = map[string]time.Time{}

	// persistDaystateSiteView is the Postgres write, a variable so tests can observe calls.
	persistDaystateSiteView = func(ctx context.Context, db *database.Client, siteID string, at time.Time) error {
		return daystatebuilder.RecordSiteView(ctx, db.DB(), siteID, at)
	}
)

// claimDaystateViewPersist reports whether this call should write siteID's view, recording the
// claim so concurrent requests inside the interval do not also write.
func claimDaystateViewPersist(siteID string, now time.Time) bool {
	daystateViewPersistMu.Lock()
	defer daystateViewPersistMu.Unlock()
	if last, ok := daystateViewPersistedAt[siteID]; ok && now.Sub(last) < daystateViewPersistInterval {
		return false
	}
	daystateViewPersistedAt[siteID] = now
	return true
}

// releaseDaystateViewPersist drops a claim taken at `at`, unless a newer claim replaced it.
func releaseDaystateViewPersist(siteID string, at time.Time) {
	daystateViewPersistMu.Lock()
	defer daystateViewPersistMu.Unlock()
	if last, ok := daystateViewPersistedAt[siteID]; ok && last.Equal(at) {
		delete(daystateViewPersistedAt, siteID)
	}
}
