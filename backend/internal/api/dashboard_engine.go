package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── PULSE-236: the ClickHouse dashboard engine ──────────────────────────────────────────────
//
// Plan: an internal note "Dashboard engine". This file
// is the wiring buildDashboardOnce (stats.go) calls into; the engine itself (the statement, the
// client, the row mapping) lives in internal/database/today_single_pass_ch_sql.go and
// internal/analytics/chdash — this file owns only the DECISION (which engine, which sites,
// shadow vs live) and the Postgres-side glue (realtime, response assembly, the fallback).
//
// FILTER SEAM, wired (PULSE-236 integration): compileDashboardFilter calls
// internal/analytics/chfilter.Compile — the same compiler the filters stream built and proved
// against a live Postgres+ClickHouse comparison matrix (210 row/session-level cases). A filtered
// request's row-level population (headline, series, every standard dimension, pages, campaigns,
// goals, scroll) shares ch_marks/ch_visits/ch_nu with the filter's `where` spliced into their one
// shared row source (ch_src, today_single_pass_ch_sql.go's buildCHSrcSQL). That one population is
// right for every filter except event_name, which the Postgres path applies to goals and campaigns
// only (pageview cards read the set with event_name stripped), so a request naming event_name runs
// two builds and merges them (dashboard_engine_event_name.go); entry/exit (PULSE-229's
// documented exception — a filter decides which SESSIONS qualify, never which row is the entry/
// exit page) read a separate qualifying-session population built from `sessionScope`
// (buildTodaySinglePassCHFinalQuery's eq_base/eq_marks/eq_visits). chEligible below no longer
// special-cases "no filters yet": compileDashboardFilter is never nil once this package is
// imported, so a filtered request is eligible exactly like an unfiltered one.

// CompiledDashboardFilter is chfilter.Compile's three outputs, carried as a concrete struct
// (not the earlier placeholder `any`) now that the filter compiler exists and this package knows
// exactly what shape to bind: Where (the row-level WHERE fragment), SessionScope (the bare
// boolean PULSE-229 qualifying-session expression) and Args (the bound values both fragments
// consume, in the identical left-to-right order — chfilter.Compile's own doc comment). Every
// field uses chfilter's "?" positional convention; internal/analytics/chdash rewrites both
// fragments onto this statement's own named parameters before binding (its own doc comment on
// why: mixing Named and positional args in one ClickHouse query is refused outright).
type CompiledDashboardFilter struct {
	Where        string
	SessionScope string
	Args         []any
	// Events are the request's event conditions (database.PageFilters.Events), carried with the
	// compiled dimension filter so that wherever a filtered build goes, its conditions go too:
	// sharedBuildOrDirect copies them onto the build's input (TodaySinglePassInput.Events), and
	// chdash.Client.GetDashboardCHFiltered renders them. A request with conditions and no dimension
	// filter compiles to Where "" with Events set: still a filtered build, never the unfiltered one.
	Events []database.EventCondition
	// Any is the page's "Match any" (database.PageFilters.Any): Where and SessionScope are its OR form
	// (chfilter.CompileMatch). It is carried so that a build can refuse a page with Any that arrives without it,
	// as sharedBuildOrDirect refuses event conditions arriving without their compiled filter.
	Any bool
}

// compilePageFilter compiles a request's page filters for the ClickHouse builds: nil for a page with
// no filter at all (the unfiltered build), otherwise the compiled dimension filter carrying the event
// conditions. ok is false only when the dimension filter does not compile (compileDashboardFilter's own
// unreachable-from-a-request case), which every gate treats as ineligible.
func compilePageFilter(pf database.PageFilters) (*CompiledDashboardFilter, bool) {
	if pf.Empty() {
		return nil, true
	}
	compiled, ok := compileDashboardFilter(pf.Dimensions, pf.Any)
	if !ok {
		return nil, false
	}
	compiled.Events = pf.Events
	return &compiled, true
}

// compileDashboardFilter compiles a request's parsed filters into ClickHouse SQL via
// chfilter.Compile. The ONLY way it returns (_, false) is a compile error — chfilter.Compile's
// own doc comment on rowClauses explains why that should be unreachable from a real request
// (api.ParseFilters already rejects any dimension/operator chfilter does not recognise before a
// filter ever reaches here); chEligible treats a compile failure as "not eligible" rather than
// risking an engine built from a filter it could not fully render, same as any other engine
// precondition it checks.
//
// matchAny is the page's "Match any" (database.PageFilters.Any): the same clauses joined with OR
// (chfilter.CompileMatch). A caller holding only a flat list from ParseFilters passes false: that parser refuses Any.
var compileDashboardFilter = func(filters []database.DimensionFilter, matchAny bool) (CompiledDashboardFilter, bool) {
	where, args, sessionScope, err := chfilter.CompileMatch(filters, "", matchAny)
	if err != nil {
		slog.Error("chfilter compile failed; dashboard engine treats the request as ineligible", "error", err)
		return CompiledDashboardFilter{}, false
	}
	return CompiledDashboardFilter{Where: where, SessionScope: sessionScope, Args: args, Any: matchAny && where != ""}, true
}

// DashboardEngineConfig is PULSE-236's own runtime config, installed once at boot
// (SetDashboardEngineConfig, called from cmd/server/main.go with config.Load's DASHBOARD_ENGINE*
// fields) — mirrors database.SetTodaySinglePassConfig's own pattern deliberately, so the two
// engines' kill switches read the same way in the code, not just in the env var table.
type DashboardEngineConfig struct {
	// Mode is "postgres" (default), "shadow" or "clickhouse".
	Mode string
	// Sites restricts "shadow"/"clickhouse" to this set of site UUIDs. Empty/nil means every
	// site is eligible.
	Sites map[string]bool
	// ShadowSample is the fraction of eligible builds that, in shadow mode, additionally run the
	// ClickHouse engine for comparison (config.DashboardShadowSample, default 1.0).
	ShadowSample float64
	// CHTimeout bounds one ClickHouse attempt (config.DashboardCHTimeout, default 5s).
	CHTimeout time.Duration
	// WatermarkBudget bounds chdash.Client.WaitForWatermark (config.DashboardCHWatermarkBudget,
	// default 1s) — taken OUT of CHTimeout, never counted against it.
	WatermarkBudget time.Duration
	// Client is the pooled ClickHouse connection (nil when Mode is "postgres" and
	// CLICKHOUSE_ADDR was never set — config.Load refuses any OTHER combination).
	Client *chdash.Client
	// SharedBuilds (PULSE-282 Track A F4) is the pod-local cache every real ClickHouse dashboard
	// build (buildDashboardViaClickHouse below) reads/writes through, and the surface Track A6's
	// full-list arm (chread_lists.go) also reads — see chdash.SharedBuildStore's own doc comment.
	// nil (every test that never calls SetDashboardEngineConfig with one) makes
	// buildDashboardViaClickHouse build directly, with no caching at all — the same
	// "unconfigured behaves like before this existed" guarantee every other optional field here
	// already gives; see sharedBuildOrDirect's own doc comment.
	SharedBuilds *chdash.SharedBuildStore
}

var (
	dashboardEngineMu  sync.RWMutex
	dashboardEngineCfg DashboardEngineConfig
)

// SetDashboardEngineConfig installs the runtime config. Called once at boot; a test that never
// calls it gets the zero value (Mode "", which engineMode() below treats as "postgres" — the
// same "never configured behaves exactly like today" guarantee TodaySinglePassConfig's own zero
// value gives for Mode "off" being a safer default than crashing).
func SetDashboardEngineConfig(cfg DashboardEngineConfig) {
	dashboardEngineMu.Lock()
	dashboardEngineCfg = cfg
	dashboardEngineMu.Unlock()
}

func dashboardEngineConfig() DashboardEngineConfig {
	dashboardEngineMu.RLock()
	defer dashboardEngineMu.RUnlock()
	return dashboardEngineCfg
}

func engineMode() string {
	m := dashboardEngineConfig().Mode
	if m == "" {
		return "postgres"
	}
	return m
}

// ParseDashboardEngineSites turns config.DashboardEngineSites' comma-separated text into the set
// DashboardEngineConfig.Sites expects — exported so cmd/server/main.go does not need to know the
// separator convention, only the config string.
func ParseDashboardEngineSites(raw string) map[string]bool {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	set := make(map[string]bool)
	for _, s := range strings.Split(raw, ",") {
		s = strings.TrimSpace(s)
		if s != "" {
			set[s] = true
		}
	}
	return set
}

func siteEngineEligible(cfg DashboardEngineConfig, siteID string) bool {
	if cfg.Sites == nil {
		return true // empty allowlist = every site
	}
	return cfg.Sites[siteID]
}

// chDashboardShadowSem bounds how many shadow-mode ClickHouse comparisons run AT ONCE, pod-wide
// — "its own small concurrency limit so it never queues user work" (PULSE-236 step 4). Sized
// small and fixed, not tied to any Postgres semaphore: shadow runs are monitoring, never on a
// request path, and must never compete with a real user's build for anything, including each
// other piling up.
var chDashboardShadowSem = make(chan struct{}, 2)

// chDashboardEligible is the ClickHouse engine's OWN eligibility gate — broader than the
// Postgres single pass's (today_single_pass.go's GetTodayDashboard): ANY range and ANY interval
// the per-card build itself supports (hour or day — the two this statement's series arms cover),
// not only period=today, AND any filter set (compileDashboardFilter is wired — see its own doc
// comment). What it still shares with the Postgres gate: no imported history in range — the
// ClickHouse side has no visibility into imported-history tables at all, so a range that per-card
// would MERGE native and imported numbers is simply not something this engine can answer, ever,
// not just "not yet". A filter that fails to compile (compileDashboardFilter's own doc comment:
// should be unreachable from a real request) makes this request ineligible rather than erroring —
// the caller falls back to the per-card Postgres path, same as any other engine precondition miss.
func chDashboardEligible(cfg DashboardEngineConfig, siteID string, interval string, pf database.PageFilters, importSpanIsNil bool) bool {
	if cfg.Mode == "" || cfg.Mode == "postgres" {
		return false
	}
	if cfg.Client == nil {
		return false
	}
	// * PUL-16: an unreachable engine does NOT make a "clickhouse"-mode request ineligible (that
	// * silently served the Postgres per-card path). buildDashboardOnce checks availability where
	// * the build starts and returns database.ErrClickHouseUnavailable at once — still never
	// * dialling a server already known down (PULSE-236 task 4's reason for this check). Shadow
	// * mode, which serves Postgres by configuration and only compares, still skips the compare.
	if cfg.Mode == "shadow" && !cfg.Client.Available() {
		metrics.DashboardEngineCompareTotal.WithLabelValues("skipped_unavailable").Inc()
		return false
	}
	if !siteEngineEligible(cfg, siteID) {
		return false
	}
	// * "minute" (PUL-16 Phase 2): the live ?minutes=N view and the first three hours of a
	// * site-local Today ask for minute buckets; the statement's minute arm answers them
	// * (TodaySinglePassInput.WantsMinuteSeries). Before it, both ran the Postgres per-card path.
	if interval != "hour" && interval != "day" && interval != "minute" {
		return false
	}
	if _, ok := compilePageFilter(pf); !ok {
		return false
	}
	return importSpanIsNil
}

// countryLimitFor is the CountryLimit a build at this request's own limit should carry.
// `country` is the ONE todaySinglePassDims entry bound by its own statement parameter
// (chLimitParam's own doc comment: "$7"/country_limit, every other dimension shares "$6"/limit_n)
// rather than the request's plain `limit` — PULSE-282 Track A F4 makes it track limit_n's own
// escalation floor (chdash.SharedBuildListLimit) exactly, via this identical formula, so that for
// ANY one build CountryLimit and the escalated Limit (limit_n) are ALWAYS numerically equal.
// That equality is what lets chdash.SharedBuildStore's own BuiltLimit (tracked against limit_n
// alone, GetOrBuild's own doc comment) also be a valid, sufficient proxy for "is the Countries
// card itself big enough" on a cache-hit check — without it, a build triggered by a non-country
// reader at a small `limit` could leave Countries smaller than a LATER /countries request (which
// shares limit_n's own escalation) actually needs, even though the cache reports a hit. For
// limit <= chdash.SharedBuildListLimit (every real caller today: the dashboard's own default 10,
// every A6 full-list route's 100 or 250) this returns exactly 250 — BYTE-FOR-BYTE the fixed value
// this function returned before F4, so the dashboard's own unaffected common path sees zero
// change; only a request asking for more than 250 (ParseLimit allows up to LimitMaxPages/1000, a
// ceiling no real caller uses today) now scales CountryLimit up to match, rather than silently
// capping Countries below what every other card in the same response carries.
func countryLimitFor(limit int) int {
	if limit < chdash.SharedBuildListLimit {
		return chdash.SharedBuildListLimit
	}
	return limit
}

// buildTodaySinglePassInputForCH assembles the ClickHouse engine's own input — same shape as the
// Postgres single pass's TodaySinglePassInput (today_single_pass.go), reused as-is rather than a
// parallel struct, because the statement, the Go-side row mapping AND this input type are all
// meant to be engine-agnostic (today_single_pass_ch_sql.go's own doc comment).
func buildTodaySinglePassInputForCH(site *database.Site, siteID string, startDate, endDate time.Time, interval string, limit int, hideUnknown bool) database.TodaySinglePassInput {
	tz := "UTC"
	if database.SafeTimezoneLiteral(site.Timezone) {
		tz = site.Timezone
	}
	loc, locErr := time.LoadLocation(tz)
	if locErr != nil {
		loc, tz = time.UTC, "UTC"
	}
	seriesEnd := endDate
	if now := time.Now(); now.Before(seriesEnd) {
		seriesEnd = now
	}
	return database.TodaySinglePassInput{
		SiteID: siteID, StartDate: startDate, EndDate: endDate, Timezone: tz, Loc: loc,
		DataFloor:    siteDataFloor(site, loc, time.Now()),
		SiteTimezone: site.Timezone, RetentionMonths: site.DataRetentionMonths,
		SeriesEnd: seriesEnd, Interval: interval, Limit: limit,
		CountryLimit: countryLimitFor(limit), GoalsLimit: chGoalsBuiltLimit, HideUnknownLocations: hideUnknown,
	}
}

// siteDataFloor is the site-local midnight of the first day the site's retention keeps (the day its
// database.EventsRetentionCutoff falls in, the purge's own boundary). Every day before it is purged, events and
// day-state alike, so the day-state read may answer it as empty (chdash beforeDataFloor) rather than refuse a range
// that reaches it. Days before the site's first event are the reader's own check. Zero when the site keeps everything.
func siteDataFloor(site *database.Site, loc *time.Location, now time.Time) time.Time {
	if site == nil || loc == nil {
		return time.Time{}
	}
	cut := database.EventsRetentionCutoff(site.DataRetentionMonths, now)
	if cut.IsZero() {
		return time.Time{}
	}
	l := cut.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
}

// chFallbackReason classifies a GetDashboardCH/GetDashboardCHFiltered error for
// pulse_dashboard_engine_fallback_total — delegates entirely to chdash.ClassifyError (see its own
// doc comment for the full reason set and the measured ClickHouse exception codes behind it:
// too_many_rows | memory_limit | timeout | busy | config | unavailable | stale_watermark |
// ch_error). too_many_rows (PULSE-254) is chdash's OWN pre-flight refusal — a range the
// row-count guard measured as too large before any setup stage ran — never a ClickHouse
// exception code. Kept as a named function, rather than calling chdash.ClassifyError directly at
// both call sites, so
// stats.go's own doc comments and the ERROR-vs-WARN log-level decision next to each call site
// have one name to refer to.
// respondDashboardBuildError writes the dashboard route's failure: respondAnalyticsReadError
// with the route's own generic message.
func respondDashboardBuildError(c *gin.Context, err error) {
	respondAnalyticsReadError(c, err, "Failed to get dashboard data")
}

// respondAnalyticsReadError writes an analytics read's failure (PUL-16: with no Postgres fallback,
// a ClickHouse failure reaches the caller and must say what it is). ClickHouse down, saturated,
// behind on CDC or too slow is TEMPORARY: 503 with Retry-After. A request over the row guard is
// too large to answer: 422, asking for a shorter range. Anything else keeps the route's own
// generic 500. The body never carries the underlying error text.
//
// After the ingest cut a read whose only implementation is Postgres `events` is refused
// (database.ErrPostgresEventsRetired, cut gate 8): the shape has no ClickHouse answer, so a retry
// cannot help, and it is 422 like the row guard. In practice the shape is a long or filtered range.
//
// An import whose ClickHouse copy is not ready yet (database.ErrImportedHistoryNotReady) is the
// opposite: nothing is wrong with the request, the copy is being made, so it is 503 with the
// retry hint the reconciler's pass explains (importedHistoryRetryAfter) and a message that says what
// is being waited for, not the generic one.
//
// A refusal whose only cause is per-day state the day-state builder has still to build
// (database.ErrRangePreparing: a new site, days not built yet; daystate_preparing.go) is that same
// case for a long range: 503 with Retry-After, code range_preparing, which the dashboard waits on.
// It is checked before the refusal's 422, which every other refusal keeps.
//
// Every 503 here asks for a retry, so it is never stored: the stats routes' CacheControlMiddleware
// has already set a max-age for the success it expected, and a browser that kept the 503 under it
// would answer the retry itself.
func respondAnalyticsReadError(c *gin.Context, err error, genericMsg string) {
	switch {
	case errors.Is(err, chdash.ErrTooManyRows):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "This range is too large to break down. Choose a shorter range."})
	case errors.Is(err, database.ErrRangePreparing):
		respondRetryLater(c, rangePreparingRetryAfter, gin.H{"error": "This range is still being prepared. Try again in a moment.", "code": rangePreparingCode})
	case errors.Is(err, database.ErrPostgresEventsRetired):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "This view can't be built for this range and these filters. Choose a shorter range or remove a filter."})
	case errors.Is(err, database.ErrImportedHistoryNotReady):
		respondRetryLater(c, importedHistoryRetryAfter, gin.H{"error": "Imported history is still being prepared. Try again in a moment."})
	case analyticsReadErrorIsTemporary(err):
		respondRetryLater(c, "5", gin.H{"error": "Analytics are temporarily unavailable. Try again in a moment."})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": genericMsg})
	}
}

// respondRetryLater writes a 503 that asks the client to come back after retryAfter seconds, with
// Cache-Control: no-store so that no cache answers the retry with this same 503.
func respondRetryLater(c *gin.Context, retryAfter string, body gin.H) {
	c.Header("Retry-After", retryAfter)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusServiceUnavailable, body)
}

// rangePreparingRetryAfter and rangePreparingCode are the range-preparing answer's contract with the
// dashboard (respondAnalyticsReadError): come back in 15 seconds, and the machine-readable code it
// branches on. The builder rebuilds a viewed site's open day every ~30 s (daystatebuilder
// OpenDayDebounce) and drains a backlog without pausing, so a sooner retry mostly meets the same answer.
const (
	rangePreparingRetryAfter = "15"
	rangePreparingCode       = "range_preparing"
)

// importedHistoryRetryAfter is the Retry-After of a request waiting for its import's ClickHouse copy,
// in seconds: the mirror's reconciler passes every 30 s (chimport.DefaultInterval) and a small copy
// takes seconds, so a retry sooner than this mostly meets the same answer.
const importedHistoryRetryAfter = "15"

// analyticsReadErrorIsTemporary reports whether an analytics read failed because ClickHouse is
// unavailable, busy, behind or slow, or because an import's copy is still being made — the classes a
// retry can fix.
func analyticsReadErrorIsTemporary(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, database.ErrClickHouseUnavailable) || errors.Is(err, errDashboardCHBusy) ||
		errors.Is(err, analytics.ErrShadowLiveBusy) || errors.Is(err, errBackgroundYielded) ||
		errors.Is(err, database.ErrImportedHistoryNotReady) {
		return true
	}
	switch chdash.ClassifyError(err) {
	case chdash.ErrorClassUnavailable, chdash.ErrorClassBusy, chdash.ErrorClassStaleWatermark, chdash.ErrorClassTimeout:
		return true
	}
	return false
}

// dashboardCHAvailable returns database.ErrClickHouseUnavailable, counted, when the engine is
// known unreachable, so a build fails at once instead of dialling a server a probe or a recent
// query already proved down (PUL-16; the reason PULSE-236 task 4 checked availability at all).
func dashboardCHAvailable(c *chdash.Client) error {
	if c != nil && c.Available() {
		return nil
	}
	metrics.DashboardEngineErrorTotal.WithLabelValues(string(chdash.ErrorClassUnavailable)).Inc()
	return database.ErrClickHouseUnavailable
}

// dashboardCHFailed counts and logs a failed ClickHouse dashboard build and returns the error the
// request fails with (PUL-16: there is no Postgres fallback). daystateOutcome, when not empty, is
// also recorded on DaystateReadTotal. A misconfiguration (a constraint, a grant, a credential) is
// logged at ERROR so it pages; an operational failure (busy, timeout, unavailable, a stale
// watermark) at WARN.
func dashboardCHFailed(siteID, stage string, err error, daystateOutcome string) error {
	reason := "busy"
	if !errors.Is(err, errDashboardCHBusy) && !errors.Is(err, analytics.ErrShadowLiveBusy) {
		reason = chFallbackReason(err)
	}
	metrics.DashboardEngineErrorTotal.WithLabelValues(reason).Inc()
	if daystateOutcome != "" {
		metrics.DaystateReadTotal.WithLabelValues(daystateOutcome).Inc()
	}
	if chFallbackIsMisconfiguration(reason) {
		slog.Error(stage+" misconfigured; request failed", "siteID", siteID, "reason", reason, "error", err)
	} else {
		slog.Warn(stage+" failed; request failed (no postgres fallback)", "siteID", siteID, "reason", reason, "error", err)
	}
	return fmt.Errorf("%s: %w", stage, err)
}

// refusePerCardAfterCut is the dashboard's per-card Postgres path after the ingest cut (cut gate 8):
// the request is refused, never answered from Postgres `events`, which receives nothing after the
// cut. Counted on pulse_dashboard_engine_fallback_total{reason="refused_<reason>"}, the metric that
// counted the same request served by Postgres before the cut (the warmer's builds included, which
// that metric never counted before), logged at WARN, and returned as database.ErrPostgresEventsRetired
// (respondAnalyticsReadError: 422). cause is what sent the build here, nil for a shape no engine
// takes: one carrying database.ErrRangePreparing (per-day state the builder has still to build,
// daystateUnservedError) makes the refusal Preparing, which is answered 503 "try again in a moment".
func refusePerCardAfterCut(siteID, reason string, background bool, cause error) error {
	preparing := errors.Is(cause, database.ErrRangePreparing)
	metrics.DashboardEngineFallbackTotal.WithLabelValues(database.RefusedReason(reason)).Inc()
	slog.Warn("dashboard per-card path refused: it reads postgres events, retired at the ingest cut",
		"siteID", siteID, "reason", reason, "background", background, "preparing", preparing)
	surface := dashboardPerCardRead
	if background {
		surface = dashboardWarmerPerCardRead
	}
	return &database.PostgresReadRefusedError{Surface: surface, Reason: reason, Preparing: preparing}
}

func chFallbackReason(err error) string {
	// * An import whose copy is not ready is not a ClickHouse failure (chdash.ClassifyError would
	// * call it ch_error): it has a reason of its own, so a query over the counter can tell a copy
	// * being made from a ClickHouse failure (a sum over every reason still counts both).
	if errors.Is(err, database.ErrImportedHistoryNotReady) {
		return database.ImportedNotReadyClass
	}
	return string(chdash.ClassifyError(err))
}

// chFallbackIsMisconfiguration reports whether a fallback reason is a MISCONFIGURATION — a
// setting past the server's own constraint, a missing grant, a bad credential, `readonly` itself
// — rather than an ordinary operational failure (busy, timeout, unavailable, a stale watermark).
// stats.go's own fallback log line uses this to log at ERROR instead of WARN: "SETTING_CONSTRAINT_
// VIOLATION, READONLY, ACCESS_DENIED, UNKNOWN_USER/AUTHENTICATION_FAILED -> config (logged at
// ERROR, a misconfiguration, never WARN)" (task instruction) — none of those codes should ever
// fire in a correctly configured production deployment, so one doing so is an incident, not
// routine fallback traffic.
func chFallbackIsMisconfiguration(reason string) bool {
	return reason == string(chdash.ErrorClassConfig)
}

// chShadowCompareResult maps a chFallbackReason value onto shadow mode's own `result` label for
// pulse_dashboard_engine_compare_total, replacing the old blanket "ch_error" bucket with the same
// classification the fallback metric now uses (task instruction: "Shadow-mode compare_total must
// use the same classification for its ch_error bucket"). stale_watermark keeps its existing,
// already-asserted "skipped_watermark" spelling for backward compatibility with that label's
// established meaning; every other reason is prefixed "ch_" to keep it visually grouped with
// "ch_error" in a dashboard/alert query, EXCEPT the catch-all "ch_error" reason itself, which
// would otherwise double up to "ch_ch_error" — kept label cardinality small and documented here,
// per the task's own instruction, rather than introducing a parallel unprefixed set. too_many_rows
// (PULSE-254) takes the default branch like every other new reason, landing as "ch_too_many_rows".
func chShadowCompareResult(reason string) string {
	switch reason {
	case string(chdash.ErrorClassStaleWatermark):
		return "skipped_watermark"
	case string(chdash.ErrorClassOther):
		return string(chdash.ErrorClassOther) // "ch_error" — already carries the "ch_" shape
	default:
		return "ch_" + reason
	}
}

// buildDashboardViaClickHouse runs the ClickHouse engine for an eligible build and assembles a
// *DashboardResponse exactly like the Postgres single pass's "on" branch does (buildDashboardOnce):
// the realtime count runs concurrently, through the SAME per-site/global semaphores runQuery
// uses, because it is still a Postgres query regardless of which engine answers everything else.
//
// filter is nil for an unfiltered build (GetDashboardCH, the cached unfiltered statement) and
// the request's CompiledDashboardFilter otherwise (GetDashboardCHFiltered) — the one branch in
// this function, so the fallback/response-assembly logic below never needs to know which. filters
// is the ORIGINAL, uncompiled filter list (cache.FilterHash's own input — chfilter.Compile/filter
// carries no hash of its own) and live is the request's own dashboardBuildInput.live — both exist
// ONLY to build this build's SharedBuildKey (PULSE-282 Track A F4); nothing else here reads them.
//
// 🔑 F4: the statement itself always runs at in.Limit — this function no longer calls
// GetDashboardCH/GetDashboardCHFiltered directly. sharedBuildOrDirect (below) runs it at
// max(in.Limit, chdash.SharedBuildListLimit) through cfg.SharedBuilds instead, so the SAME build
// this request triggers can also answer a Track A6 full-list request for the identical
// (site, range, filters, live) a moment later — and reads one back if such a request got there
// FIRST. assembleCHDashboardResponse then truncates every limit_n-bound card down to in.Limit —
// the ORIGINAL request's own smaller size — so the *DashboardResponse this function returns is
// byte-for-byte what it always was: a caller cannot tell from the response alone whether the
// underlying build ran at 10 rows or 250.
//
// 🔴 PULSE-223 CAS correctness (F4 review blocker): the returned time.Time is the build actually
// SERVED's own chdash.SharedBuild.SnapshotAt — the instant that build's data was read from
// ClickHouse — NEVER this function's own snapshotAt parameter. When sharedBuildOrDirect hands back
// a cache hit or a singleflight-joined entry, that data can be up to sharedBuildClosedTTL (5 min)
// older than snapshotAt (which is only this REQUEST's own arrival time, captured by the caller
// before any build decision). dashboard_cache.go's compare-and-set keys off exactly this value to
// refuse an older build overwriting a newer cached one; returning the request's own clock instead
// of the served build's own would let a 5-minute-stale, shared-and-relabelled build masquerade as
// fresher than it is and win that compare-and-set over a genuinely newer entry.
//
// source is the shared build's own (sharedBuildSource): sharedBuildRawOnly for the raw engine's
// branch, sharedBuildDaystateFirst for the day-state branch (PULSE-338), which joins the SAME
// per-pod build the card readers of that range share instead of running a second merge of its
// own. The returned bool is the served build's SharedBuild.FromDaystate.
func buildDashboardViaClickHouse(ctx context.Context, cfg DashboardEngineConfig, db *database.Client, dashboardCache *cache.DashboardCache, siteID string, in database.TodaySinglePassInput, snapshotAt time.Time, chTimeout, watermarkBudget time.Duration, siteSem, globalSem chan struct{}, filter *CompiledDashboardFilter, pf database.PageFilters, live bool, base *DashboardResponse, source sharedBuildSource) (*DashboardResponse, time.Time, bool, error) {
	cc := cfg.Client
	var realtimeCount int
	var realtimeErr error
	// * goalNames: the goal card's display names. ClickHouse holds no goals table, so its goal
	// * rows always arrive with DisplayName nil; the Postgres goal card fills it from `goals`
	// * (LEFT JOIN on site_id + event_name). Read here, in the realtime goroutine and under its
	// * slots, concurrently with the ClickHouse query, so it adds no latency to the build.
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

	chCtx, cancel := context.WithTimeout(ctx, chTimeout)
	defer cancel()

	// * PULSE-236 gate fixer, step 2 (PULSE-282 Track A: moved inside sharedBuildOrDirect itself —
	// * see that function's own doc comment for why). The pod-wide CLICKHOUSE_LIVE_CONCURRENCY
	// * gate wraps ONLY the goroutine that actually runs a ClickHouse query, never this call site
	// * as a whole and never the realtime goroutine above, which takes its own, unrelated
	// * siteSem/globalSem slots and must never wait on this gate either way.
	sb, chErr := sharedBuildForFilters(chCtx, cfg, cc, siteID, in, snapshotAt, watermarkBudget, filter, pf, live, source)
	rtWg.Wait()

	response, snap, err := chAssembleBuildResult(base, sb, in.Interval, in.Limit, realtimeCount, goalNames, realtimeErr, goalNamesErr, chErr)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	dashboardCache.SetRealtimeVisitors(ctx, siteID, realtimeCount)
	return response, snap, sb.FromDaystate, nil
}

// chAssembleBuildResult composes buildDashboardViaClickHouse's own three-way join (the ClickHouse
// build, the realtime visitor count and the goal display names) into its function's final return
// value. Pulled out as its own pure function — no goroutines, no I/O — specifically so the
// PULSE-223 compare-and-set correctness contract (this function's doc comment above) can be
// unit-tested without a live ClickHouse/Postgres connection: the returned time.Time is ALWAYS
// sb.SnapshotAt — the build actually SERVED's own snapshot instant — never a request's own clock,
// regardless of which of realtimeErr/goalNamesErr/chErr (if any) is set.
func chAssembleBuildResult(base *DashboardResponse, sb *chdash.SharedBuild, interval string, limit int, realtimeCount int, goalNames map[string]string, realtimeErr, goalNamesErr, chErr error) (*DashboardResponse, time.Time, error) {
	if realtimeErr != nil {
		return nil, time.Time{}, realtimeErr
	}
	if goalNamesErr != nil {
		return nil, time.Time{}, goalNamesErr
	}
	if chErr != nil {
		return nil, time.Time{}, chErr
	}
	// * PUL-17: a week/month chart exists only on a per-day-state build of a range past the day
	// * grain's cap (chdash.SharedBuild.SeriesForInterval). A build without it — the raw build,
	// * which has no week or month card, answering a shared flight because DASHBOARD_CH_MAX_RANGE
	// * was set past a year — has no answer for this request's chart: it is per-day state that
	// * could not answer (errSharedBuildOverRange, the counted per-card path), never a dashboard
	// * served with an empty chart, which would read as "no traffic".
	if (interval == "week" || interval == "month") && sb.SeriesForInterval(interval) == nil {
		return nil, time.Time{}, fmt.Errorf("%w (the served build carries no %s series)", errSharedBuildOverRange, interval)
	}
	response := assembleCHDashboardResponse(base, sb, interval, limit, realtimeCount, goalNames)
	return response, sb.SnapshotAt, nil
}

// dashboardCHPreWait is the watermark wait sharedBuildOrDirect's build pays before it takes a
// live-concurrency slot: chdash.Client.WaitForWatermark, swappable only by a test in this package
// so the gate ordering can be proven without a live ClickHouse.
var dashboardCHPreWait = func(ctx context.Context, cc *chdash.Client, snapshotAt time.Time, budget time.Duration) error {
	return cc.WaitForWatermark(ctx, snapshotAt, budget)
}

// sharedBuildSource says whether sharedBuildOrDirect's build may answer from per-day state
// before running the raw build. A named type rather than a second bool next to `live`, so a call
// site cannot swap the two silently.
type sharedBuildSource int

const (
	// sharedBuildRawOnly: the dashboard route's own raw path (buildDashboardViaClickHouse). That
	// route already tried per-day state itself (dashboard_engine_daystate.go) before reaching
	// here, so trying again would only repeat the same pin and count a second outcome.
	sharedBuildRawOnly sharedBuildSource = iota
	// sharedBuildDaystateFirst: the card readers (stats, series, list and goals arms, PULSE-331,
	// pulse-backend#1056). Before this, a multi-day card read always ran the raw multi-stage
	// build over the whole range: on the largest site the row guard refused a 7-day range and
	// the card fell back to Postgres and timed out (500 after ~20 s); on a small site it cost
	// ~0.85 s of ClickHouse for one headline, once per replica per range.
	sharedBuildDaystateFirst
)

// sharedBuildDaystate is the per-day-state attempt sharedBuildFromDaystate makes,
// chdash.Client.GetSharedBuildDaystateResult, swappable only by a test in this package so the routing
// can be proven without a live ClickHouse.
var sharedBuildDaystate = func(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, openDayMode string) (*chdash.DaystateResult, error) {
	return cc.GetSharedBuildDaystateResult(ctx, in, openDayMode)
}

// sharedBuildDaystateAvailable reports whether the day-state engine's client is believed
// reachable (chdash.Client.Available), swappable only by a test in this package.
var sharedBuildDaystateAvailable = func(c *chdash.Client) bool {
	return c != nil && c.Available()
}

// sharedBuildFromDaystate answers a card readers' shared build from per-day state when the
// range qualifies under the dashboard's own rule (daystateShapeEligible: DASHBOARD_CH_DAYSTATE
// "on", unfiltered, and never Today alone, which stays on the raw build), the same rule the
// Pages table applies (chPagesTableArm), so a card and the dashboard read one source for one
// range. It reports false, and the caller runs the raw build, when the range does not qualify,
// when a requested day is not servable from state (ErrDaystateIneligible), or on any other
// day-state error: a card never fails because state could not answer it.
//
// Only "on" serves: "shadow" is the dashboard route's comparison mode and changes nothing a
// reader is given. Imported history in range is no longer a reason to refuse (PUL-17): every arm
// that reaches here passed decideImportedRead (chread_imported.go), and in.Imported carries the
// merge, which GetSharedBuildDaystateResult applies. It applies the shape rule through
// daystateRangeShapeOK, not daystateShapeEligible, so this path never adds to
// pulse_daystate_read_total's fallback_unavailable (that one counts the dashboard route).
//
// A served result carries the merge's pinned snapshot (chdash.DaystateResult.SnapshotAt) and
// FromDaystate, so the shared build records when its data is known complete and which source
// answered it (PULSE-338).
//
// When state was asked and could not answer, the third result is the day-state read's error (nil
// when state was never asked): over DASHBOARD_CH_MAX_RANGE it is what tells a range the builder has
// still to build from one it never will (daystateUnservedError).
func sharedBuildFromDaystate(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, pf database.PageFilters) (chdash.BuildResult, bool, error) {
	dsCfg := daystateEngineConfig()
	if daystateMode(dsCfg) != "on" || !sharedBuildDaystateAvailable(dsCfg.Client) {
		return chdash.BuildResult{}, false, nil
	}
	if !daystateCardRangeShapeOK(pf, "day", in.StartDate, in.EndDate, in.Loc, daystateOpenDayMode(dsCfg)) {
		return chdash.BuildResult{}, false, nil
	}
	// 🔴 The day-state dimension merge reads a limit of 0 as "merge every value"
	// (chdash.daystateDimLimit), the opposite of the raw build, and the series arm asks with 0.
	// GetOrBuild floors every build at chdash.SharedBuildListLimit; without a store configured the
	// closure receives the caller's own limit, so the floor is applied here too: an unbounded
	// merge of every value on the largest site must never be reachable from a card read.
	if in.Limit < chdash.SharedBuildListLimit {
		in.Limit = chdash.SharedBuildListLimit
	}
	if in.CountryLimit < chdash.SharedBuildListLimit {
		in.CountryLimit = chdash.SharedBuildListLimit
	}
	res, err := sharedBuildDaystate(ctx, cc, in, daystateOpenDayMode(dsCfg))
	if err == nil {
		metrics.DaystateSharedBuildTotal.WithLabelValues("served_state").Inc()
		return chdash.BuildResult{Dash: res.Dash, SnapshotAt: res.SnapshotAt, FromDaystate: true}, true, nil
	}
	if errors.Is(err, chdash.ErrDaystateIneligible) {
		metrics.DaystateSharedBuildTotal.WithLabelValues("fallback_ineligible").Inc()
		return chdash.BuildResult{}, false, err
	}
	metrics.DaystateSharedBuildTotal.WithLabelValues("fallback_error").Inc()
	slog.Warn("shared build: day-state read failed; running the raw build", "siteID", in.SiteID, "error", err)
	return chdash.BuildResult{}, false, err
}

// sharedBuildOrDirect is F4's own seam: with a SharedBuildStore configured, every ClickHouse
// dashboard build goes through it (at max(in.Limit, chdash.SharedBuildListLimit), never in.Limit
// alone — chdash.SharedBuildStore.GetOrBuild's own doc comment); with none configured (cfg.
// SharedBuilds nil — every test that builds a DashboardEngineConfig without one, and any
// deployment that has not rolled the config yet), it calls GetDashboardCH/CHFiltered directly at
// in.Limit, UNCACHED, byte-for-byte this function's pre-F4 behaviour. Either path returns a
// *chdash.SharedBuild — in the uncached case, one built fresh with BuiltLimit == in.Limit, so
// assembleCHDashboardResponse's own truncate-to-in.Limit call downstream is a no-op slice copy,
// never a short result.
//
// 🔑 PULSE-282 Track A gate fixer: acquireDashboardCHLiveSlot is applied HERE, around the build
// closure actually passed to chdash.SharedBuildStore.GetOrBuild — not around this whole function
// — because every one of this package's five Track A call sites (chListArm, chStatsArm,
// chSeriesArm, chGoalsArm, buildDashboardViaClickHouse) used to acquire it around the ENTIRE call
// into sharedBuildOrDirect, including GetOrBuild's own cache lookup and singleflight join. A
// singleflight FOLLOWER does zero ClickHouse work — chdash.SharedBuildStore.GetOrBuild's sf.Do
// runs the closure exactly once per key, and every other caller only blocks on sf.Do's own
// internal channel waiting for that one result — but under the old placement a follower still
// held its own gate slot for the leader's entire build duration, so a single page view's own
// internal fan-out (the plan's "four to eight" requests, or the worst case of 13 routes arriving
// together) could by itself exhaust a 2-slot gate against its own sibling requests, forcing most
// of them to the Postgres fallback this whole initiative exists to avoid — even though the one
// real ClickHouse build they were all waiting on would have served every one of them for free.
// Gating the closure instead means only the goroutine that actually calls GetDashboardCH/
// CHFiltered (the singleflight winner, or the sole caller on the uncached path) ever touches the
// semaphore; a cache hit (lookup() succeeds, GetOrBuild never calls the closure at all) and a
// singleflight follower (sf.Do hands it the winner's result without invoking the closure a second
// time) both bypass the gate entirely, exactly as they should.
func sharedBuildOrDirect(ctx context.Context, cfg DashboardEngineConfig, cc *chdash.Client, siteID string, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration, filter *CompiledDashboardFilter, pf database.PageFilters, live bool, source sharedBuildSource) (*chdash.SharedBuild, error) {
	// * PUL-16 Phase 2: every live build carries the minute series, whichever reader leads it —
	// * the live view's dashboard reads it, its cards share the same build (SharedBuildKey.Live),
	// * and a card leading the flight must not leave the dashboard a build without its chart.
	if live {
		in.MinuteSeries = true
	}
	// * PUL-17: the gate's imported-history merge (chread_imported.go) rides the request context;
	// * a caller that set it on the input already (the dashboard route) keeps its own. Either way
	// * it is part of the build — both engines merge it — and of the shared build's key.
	if in.Imported == nil {
		in.Imported = importedMergeFrom(ctx)
	}
	// * ...and a gate whose generation lookup failed admitted the request to fail here, with the
	// * classified ClickHouse error, rather than build without the imported days (or read Postgres).
	if err := importedErrFrom(ctx); err != nil {
		return nil, err
	}
	// * The event conditions ride with the compiled filter (CompiledDashboardFilter.Events) onto the
	// * build's input, the one place GetDashboardCHFiltered reads them from. A page with conditions
	// * always arrives with a compiled filter (compilePageFilter); one without would reach the
	// * unfiltered build or per-day state, which cannot honour them, so it is refused as the wiring
	// * fault it is rather than answered for every visitor.
	in.Events = nil
	if filter != nil {
		in.Events = filter.Events
	}
	if pf.HasEvents() && (filter == nil || len(filter.Events) != len(pf.Events)) {
		return nil, database.ErrEventConditionsNeedFilteredBuild
	}
	// The same for "Match any": a build without the OR form would answer "Match all" for the page.
	if pf.Any && (filter == nil || !filter.Any) {
		return nil, database.ErrMatchAnyNeedsFilteredBuild
	}
	build := func(bctx context.Context, limit int) (chdash.BuildResult, error) {
		bin := in
		bin.Limit = limit
		var dsErr error
		if filter == nil && source == sharedBuildDaystateFirst && !live {
			res, ok, err := sharedBuildFromDaystate(bctx, cc, bin, pf)
			if ok {
				return res, nil
			}
			dsErr = err
		}
		// PULSE-346: over DASHBOARD_CH_MAX_RANGE only per-day state may answer an unfiltered
		// range; the raw build's cost grows with every row in range, which is what the cap exists
		// to bound. PUL-17 (ruling Q5, Stage 1): a FILTERED range over the cap may run the raw
		// build when its own scan guard admits the rows in range, and its row guard the rows of
		// the filter's qualifying sessions; either refusal is errFilteredOverBudget (no answer for
		// this shape yet), never the 422 a filtered range inside the cap gets. An unfiltered range
		// whose days the day-state builder has still to build says so (daystateUnservedError), so
		// its refusal is answered "try again in a moment".
		overRange := !chStatsRangeEligible(bin.StartDate, bin.EndDate)
		if overRange && (filter == nil || dashboardCHFilteredMaxScanRows.Load() <= 0) {
			return chdash.BuildResult{}, daystateUnservedError(dsErr, bin)
		}
		if filter == nil {
			dash, err := cc.GetDashboardCH(bctx, bin, snapshotAt, watermarkBudget)
			return chdash.BuildResult{Dash: dash}, err
		}
		if overRange {
			if err := chFilteredOverRangeScanGuard(bctx, cc, bin.SiteID, bin.StartDate, bin.EndDate, 1+len(bin.Events)); err != nil {
				return chdash.BuildResult{}, err
			}
		}
		dash, err := cc.GetDashboardCHFiltered(bctx, bin, snapshotAt, watermarkBudget, filter.Where, filter.Args, filter.SessionScope)
		if overRange {
			err = filteredOverRangeBuildError(err)
		}
		return chdash.BuildResult{Dash: dash}, err
	}
	// * PULSE-291: a SHADOW caller (ctx marked by analytics.MarkShadowRead — routeRead's shadow
	// * branch, chread_dispatch.go's runCHReadShadowCompare, on the detached ctx it hands the
	// * ClickHouse arm) takes acquireDashboardCHLiveSlotForShadow's own non-blocking,
	// * yield-to-live admission instead of the live path's ordinary blocking wait — see that
	// * function's own doc comment for the full race analysis. Every LIVE caller (ctx never
	// * marked: the "on" path, the dashboard's own warmer, every test that builds a
	// * DashboardEngineConfig directly) takes the EXACT branch this function always has —
	// * acquireDashboardCHLiveSlot, same wait, same metrics, byte-for-byte unchanged.
	//
	// * The CDC watermark wait runs BEFORE the slot is taken (pulse-backend#1033). Every build
	// * waits for it (GetDashboardCH/CHFiltered → checkRowGuard), and that wait is a poll of one
	// * tiny statement costing the CDC lag (0.3–0.8 s), not ClickHouse work — but it used to run
	// * INSIDE the slot, so each build held one of the pod's CLICKHOUSE_LIVE_CONCURRENCY slots (2
	// * by default) for the whole wait, and a third concurrent build waited past
	// * DASHBOARD_CH_QUEUE_WAIT and served Postgres as "busy" (measured 05-10-2026: 230 busy
	// * fallbacks in 3 h; a series fallback costs 17.8 s at p95 on Postgres). Waiting first keeps
	// * the slot for the build itself, and the build's own wait inside it is then answered by the
	// * client's watermark memo (chdash.Client.WaitForWatermark) without a read.
	gatedBuild := func(bctx context.Context, limit int) (chdash.BuildResult, error) {
		if err := dashboardCHPreWait(bctx, cc, snapshotAt, watermarkBudget); err != nil {
			return chdash.BuildResult{}, err
		}
		// * PULSE-313: a BACKGROUND build (the dashboard warmer) takes the same yield-to-live
		// * admission as a shadow attempt — nobody is waiting for it — and a refusal is
		// * errBackgroundYielded, which buildDashboard returns instead of building on Postgres.
		if analytics.IsShadowRead(bctx) || isBackgroundBuild(bctx) {
			releaseGate, gateErr := acquireDashboardCHLiveSlotForShadow(bctx)
			if gateErr != nil {
				if !analytics.IsShadowRead(bctx) {
					return chdash.BuildResult{}, errBackgroundYielded
				}
				return chdash.BuildResult{}, gateErr
			}
			defer releaseGate()
			return build(bctx, limit)
		}
		releaseGate, gateErr := acquireDashboardCHLiveSlot(bctx)
		if gateErr != nil {
			return chdash.BuildResult{}, gateErr
		}
		defer releaseGate()
		return build(bctx, limit)
	}

	var sb *chdash.SharedBuild
	if cfg.SharedBuilds == nil {
		res, err := gatedBuild(ctx, in.Limit)
		if err != nil {
			return nil, err
		}
		// A build that reports its snapshot (a day-state merge's pin) is stamped exactly as
		// SharedBuildStore.GetOrBuild stamps it — the pin, clamped to the instant the build
		// finished — never clamped to the request's own earlier instant, which would discard a
		// newer pin (review finding). A raw build keeps the request instant, as before.
		snap := snapshotAt
		if !res.SnapshotAt.IsZero() {
			snap = chdash.BuildSnapshotAt(res.SnapshotAt, time.Now())
		}
		sb = &chdash.SharedBuild{Dash: res.Dash, SnapshotAt: snap, BuiltLimit: in.Limit, FromDaystate: res.FromDaystate}
	} else {
		key := chdash.NewSharedBuildKey(siteID, in.StartDate, in.EndDate, cache.PageFilterHash(pf), live).WithImported(in.Imported.CacheKey())
		if in.WantsMinuteSeries() {
			key = key.WithMinuteSeries()
		}
		isOpenRange := in.EndDate.After(snapshotAt)
		// * PULSE-291 review finding 1: shadow is folded into GetOrBuild's own singleflight key
		// * (never its cache key — sharedBuildSFKey's own doc comment) so a shadow attempt can
		// * never become the leader an ordinary live caller silently joins, or vice versa.
		built, err := cfg.SharedBuilds.GetOrBuild(ctx, key, in.Limit, isOpenRange, analytics.IsShadowRead(ctx), gatedBuild)
		if err != nil {
			return nil, err
		}
		sb = built
	}
	// * PULSE-291 part B: published UNCONDITIONALLY here — not only on the branch that actually
	// * called gatedBuild's closure — so a shadow attempt that reads a CACHE HIT or joins a
	// * singleflight-shared build (sb.SnapshotAt is then that OTHER caller's own, possibly a live
	// * caller's, build instant — never this call's own snapshotAt parameter) still gets correct
	// * skew provenance instead of silently losing it to ClassifyShadowDiff's own
	// * "chSnapshotAt.IsZero() -> mismatch" default. publishShadowSkewMeta's own ctx-tag check
	// * keeps this a no-op on every non-shadow path regardless.
	publishShadowSkewMeta(ctx, cc, siteID, in.StartDate, in.EndDate, filter, sb.SnapshotAt)
	return sb, nil
}

// publishShadowSkewMeta records a build's ClickHouse-side snapshot instant and a late-row counter
// already bound to this exact (client, siteID, range, filters) into ctx's own
// *analytics.ShadowSkewMeta, if the caller installed one — PULSE-291 part B. Only routeRead's
// shadow branch ever does (runCHReadShadowCompare's own WithShadowSkewMeta call on the detached
// ctx it hands the ClickHouse arm), so ShadowSkewMetaFrom's ok is false on every other path
// (live "on", the dashboard's own warmer, every direct sharedBuildOrDirect caller in a test) and
// this is a no-op there — never an extra query, never an extra allocation beyond the lookup
// itself. snapshotAt is the SERVED build's own chdash.SharedBuild.SnapshotAt (sharedBuildOrDirect's
// own caller passes sb.SnapshotAt, never its own snapshotAt parameter) — the same PULSE-223
// CAS-correctness distinction buildDashboardViaClickHouse's own doc comment draws: a cache hit or
// a singleflight follower's build instant can differ from (and predate) this call's own arrival.
func publishShadowSkewMeta(ctx context.Context, cc *chdash.Client, siteID string, start, end time.Time, filter *CompiledDashboardFilter, snapshotAt time.Time) {
	meta, ok := analytics.ShadowSkewMetaFrom(ctx)
	if !ok {
		return
	}
	counter := func(counterCtx context.Context, since time.Time) (int, error) {
		if filter == nil {
			return cc.LateRowCount(counterCtx, siteID, start, end, since)
		}
		return cc.LateRowCountFiltered(counterCtx, siteID, start, end, since, filter.Where, filter.Args, filter.Events)
	}
	meta.SetCHSkew(snapshotAt, counter)
}

// assembleCHDashboardResponse fills the build's OWN base response — the one buildDashboardOnce
// constructs with Site, Imported, ImportedCards and ImportedGoals before choosing an engine, the
// same object the per-card fan-out and the Postgres single pass fill — from a ClickHouse result.
// Starting from an empty DashboardResponse instead dropped `site` (and the import provenance) from
// every ClickHouse-served dashboard; the dashboard page reads `dashboard.site` and renders
// "Site not found" without it, on an HTTP 200. Called only after the ClickHouse build succeeded,
// so a fallback to the per-card path always starts from an untouched base. goalNames (event_name
// → configured goal name, database.GetGoalDisplayNames) supplies the goal card's display_name,
// which ClickHouse cannot: it holds no goals table.
//
// limit is the ORIGINAL request's own TodaySinglePassInput.Limit (PULSE-282 Track A F4) — sb.Dash
// itself may carry up to chdash.SharedBuildListLimit (or more) rows per limit_n-bound card when
// this build was shared with, or escalated by, a Track A6 full-list request (buildDashboardViaClickHouse's
// own doc comment). fillFromTodayDashboard first copies every card at sb.Dash's OWN (possibly
// larger) size, exactly as it always has; the per-card truncation below then re-assigns every
// limit_n-bound field down to limit, so this function's RETURN VALUE is byte-for-byte what a
// caller always received — a response built from a bigger shared build is indistinguishable from
// one built at exactly limit, from the outside. Countries has its OWN statement parameter
// (CountryLimit, never limit_n) and chdash.SharedBuildKey carries no CountryLimit component, so a
// shared entry's Countries size tracks whatever the LARGEST countryLimitFor(limit) among every
// reader who has ever built or escalated this (site, range, filters, live) key within the TTL
// window happened to be — not necessarily this caller's own. It is truncated here, to THIS
// request's own countryLimitFor(limit), exactly like every limit_n-bound card above; Channels
// (unbounded) and GoalCounts (GoalsLimit, always 100, no escalation path) are the only cards
// still genuinely untouched — neither is bound by limit_n or has a per-caller-escalable
// parameter, so fillFromTodayDashboard's own assignment already left them exactly as they would
// have been built at limit alone.
func assembleCHDashboardResponse(base *DashboardResponse, sb *chdash.SharedBuild, interval string, limit int, realtimeCount int, goalNames map[string]string) *DashboardResponse {
	fillFromTodayDashboard(base, sb.Dash)
	// PULSE-282 Track A F4 correctness fix: fillFromTodayDashboard's own blind
	// `response.DailyStats = dash.DailyStats` copy above reflects whichever caller's OWN
	// Interval happened to trigger (or win chdash.SharedBuildStore.GetOrBuild's singleflight
	// race for) the underlying shared build — NOT necessarily THIS caller's own interval, since
	// GetOrBuild's own singleflight key is deliberately not keyed by interval (the statement
	// computes both grains regardless of which caller asked). SeriesHour/SeriesDay, unlike
	// DailyStats, are populated UNCONDITIONALLY by the statement no matter who built it
	// (today_single_pass.go's own doc comment), so SeriesForInterval is the one way to read
	// THIS response's own grain back correctly regardless of who built the shared entry.
	// chread_series.go's own arm (PULSE-282 Track A5/A13) reads sb.SeriesForInterval directly
	// for the identical reason and never goes through this function.
	base.DailyStats = sb.SeriesForInterval(interval)
	base.Countries = sb.Countries(countryLimitFor(limit))
	base.TopPages = sb.TopPages(limit)
	base.EntryPages = sb.EntryPages(limit)
	base.ExitPages = sb.ExitPages(limit)
	base.TopReferrers = sb.TopReferrers(limit)
	base.Languages = sb.Languages(limit)
	base.LanguageGroups = sb.LanguageGroups(limit)
	base.Timezones = sb.Timezones(limit)
	base.Cities = sb.Cities(limit)
	base.Regions = sb.Regions(limit)
	base.Browsers = sb.Browsers(limit)
	base.OS = sb.OS(limit)
	base.Devices = sb.Devices(limit)
	base.ScreenResolutions = sb.ScreenResolutions(limit)
	base.Campaigns = sb.Campaigns(limit)
	base.GoalCounts = chListTruncate(withGoalDisplayNames(sb.Dash.GoalCounts, goalNames), dashboardGoalRows)
	base.RealtimeVisitors = realtimeCount
	return base
}

// withGoalDisplayNames returns the goal rows with DisplayName set to the configured goal name
// wherever one exists for the row's event_name, and left as it was otherwise — exactly what the
// Postgres goal card's LEFT JOIN yields (NULL when no goal is configured for the event). The rows
// are copied, never modified in place, and a nil slice stays nil (the JSON `null` vs `[]`
// distinction is part of the response).
func withGoalDisplayNames(rows []*database.GoalCountStat, names map[string]string) []*database.GoalCountStat {
	if rows == nil {
		return nil
	}
	out := make([]*database.GoalCountStat, len(rows))
	for i, g := range rows {
		row := *g
		if name, ok := names[g.EventName]; ok {
			row.DisplayName = &name
		}
		out[i] = &row
	}
	return out
}

// chShadowTimeout bounds a shadow-mode ClickHouse comparison run — generous relative to
// DashboardCHTimeout because nothing on a request path is waiting for it (tspShadowTimeout's own
// rationale, dashboard_today_single_pass.go).
const chShadowTimeout = 30 * time.Second

// shadowDashboardBuild is the shadow comparison's own ClickHouse read: GetDashboardCH or
// GetDashboardCHFiltered directly, uncached, on the detached context. A request naming event_name
// builds both halves of the split and merges them exactly as sharedBuildForFilters does
// (mergeEventNameBuilds), so shadow mode compares the answer the live path would serve.
func shadowDashboardBuild(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration, filter *CompiledDashboardFilter, pf database.PageFilters) (*database.TodayDashboard, error) {
	build := func(f *CompiledDashboardFilter) (*database.TodayDashboard, error) {
		if f == nil {
			return cc.GetDashboardCH(ctx, in, snapshotAt, watermarkBudget)
		}
		bin := in
		bin.Events = f.Events
		return cc.GetDashboardCHFiltered(ctx, bin, snapshotAt, watermarkBudget, f.Where, f.Args, f.SessionScope)
	}
	pv, split := chEventNameSplit(pf.Dimensions)
	if !split {
		return build(filter)
	}
	pvDash, err := build(chListFilterOrNil(database.PageFilters{Dimensions: pv}))
	if err != nil {
		return nil, err
	}
	evDash, err := build(filter)
	if err != nil {
		return nil, err
	}
	merged := mergeEventNameBuilds(&chdash.SharedBuild{Dash: pvDash}, &chdash.SharedBuild{Dash: evDash})
	return merged.Dash, nil
}

// shadowCompareDashboardEngine runs the ClickHouse engine on a context independent of the
// request that triggered it and compares it against the per-card response already served —
// never affects what that request receives, never panics the caller (own goroutine, own
// recover). Reuses tspShadowDiffs (dashboard_today_single_pass.go): the comparison shape — card
// row counts and a handful of aggregate fields — is identical regardless of which second engine
// is being checked against the per-card build. filter is nil for an unfiltered comparison, the
// request's CompiledDashboardFilter otherwise — same branch buildDashboardViaClickHouse takes,
// so shadow mode watches the SAME filtered path "clickhouse" mode would have served. filters is the
// request's original list: a request naming event_name is compared against the same two-build
// merge buildDashboardViaClickHouse serves (sharedBuildForFilters), not against one population.
func shadowCompareDashboardEngine(cc *chdash.Client, siteID string, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration, want *DashboardResponse, filter *CompiledDashboardFilter, pf database.PageFilters) {
	select {
	case chDashboardShadowSem <- struct{}{}:
	default:
		// * PULSE-236 gate fixer, step 3a: this is chDashboardShadowSem itself having no free
		// * slot — unrelated to ErrWatermarkStale below, which this used to share a label with.
		metrics.DashboardEngineCompareTotal.WithLabelValues("skipped_busy").Inc()
		return
	}
	defer func() { <-chDashboardShadowSem }()

	defer func() {
		if r := recover(); r != nil {
			slog.Error("clickhouse dashboard engine shadow comparison panicked", "siteID", siteID, "recover", r)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), chShadowTimeout)
	defer cancel()

	dash, err := shadowDashboardBuild(ctx, cc, in, snapshotAt, watermarkBudget, filter, pf)
	if err != nil {
		reason := chFallbackReason(err)
		metrics.DashboardEngineCompareTotal.WithLabelValues(chShadowCompareResult(reason)).Inc()
		if chFallbackIsMisconfiguration(reason) {
			slog.Error("clickhouse dashboard engine shadow comparison misconfigured", "siteID", siteID, "error", err)
		}
		return
	}
	got := &DashboardResponse{}
	fillFromTodayDashboard(got, dash)

	diffs := tspShadowDiffs(got, want)
	if len(diffs) == 0 {
		metrics.DashboardEngineCompareTotal.WithLabelValues("equal").Inc()
		return
	}

	// * PULSE-236 gate fixer, step 3b: a diff is not automatically a mismatch —
	// * classifyShadowSkew measures whether it is fully explained by rows that landed between
	// * the Postgres build's own snapshot and this (later) ClickHouse run, reusing the SAME ctx
	// * this comparison already runs on (detached from the request above) — the late-row
	// * measurement is a cheap plain SELECT, not worth a second detached context.
	result, lateRows := classifyShadowSkew(ctx, cc, siteID, in, snapshotAt, diffs, got, want)
	metrics.DashboardEngineCompareTotal.WithLabelValues(result).Inc()
	if result == "ingest_skew" {
		// * INFO, not Warn: a measured, explained difference — see classifyShadowSkew's own doc
		// * comment on why this is never confused with a real divergence (late == 0 forces
		// * "mismatch" unconditionally).
		slog.Info("clickhouse dashboard engine shadow diff explained by late-arriving rows",
			"siteID", siteID, "firstDiff", diffs[0], "diffCount", len(diffs), "lateRows", lateRows)
		return
	}
	// * First differing card only, plus the total count — a path/referrer/goal name is
	// * visitor-supplied and this is a log line, never a place to carry one (tspShadowDiffs'
	// * own doc comment, reused verbatim).
	slog.Warn("clickhouse dashboard engine shadow mismatch", "siteID", siteID, "firstDiff", diffs[0], "diffCount", len(diffs), "lateRows", lateRows)
}
