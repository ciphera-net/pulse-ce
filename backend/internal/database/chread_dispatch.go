package database

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── The ClickHouse read router's leaf-side dispatch (PULSE-236 Track F1) ─────────────────────
//
// Plan: an internal note §2 F1. This is the dispatch
// helper every eligible leaf gains "beside resolveRollupDispatch" (rollup_window.go) — same
// idea (one decision point every dispatched reader goes through once, at the top of its own
// call), same file-area, different axis: resolveRollupDispatch picks Postgres rollup vs raw
// Postgres; routeRead picks Postgres vs ClickHouse.
//
// 🔑 Why this is a free function, not literally "c.routeRead(ctx, …)" as the plan's own prose
// puts it: Go does not allow a generic method on a non-generic receiver type (type parameters
// belong to a free function or to the type itself, never to one method of an already-concrete
// struct), and database.Client is exactly that. Every leaf still gains ONE LINE —
// `return routeRead(ctx, pgLeaf, chArm)` — which is the thing the plan is actually asking for;
// the method-call spelling in the plan's prose is the aspiration, this is its only legal
// Go shape.
//
// 🔑 Why this package does not import internal/analytics/chread (where the real per-surface
// config and the pinned *chdash.Client live): chread embeds a *chdash.Client, and chdash
// itself already imports internal/database (its own header comment — the statement text and
// row mapping are database functions chdash calls). internal/database importing chread would
// therefore cycle: database -> chread -> chdash -> database. CHReadModeResolver below is the
// seam that breaks that: a small interface THIS package declares, satisfied by chread.Client
// (which has the identical two methods already) and installed once at boot by
// cmd/server/main.go via SetCHReadModeResolver — the same inversion the retired rollup_window.go's
// DefaultTodaySource var used to let a lower package be driven from above.
//
// No surface is migrated by this change: every existing leaf's ctx is untagged, so SurfaceFrom
// below returns ok=false on every real call today and routeRead falls through to pgLeaf(ctx) on
// its very first line, with no metric, no resolver call and no behaviour change whatsoever —
// exactly chDashboardEligible's own "ineligible is not an attempt" convention, generalised.

// CHReadModeResolver answers the two questions routeRead needs from the ClickHouse read
// router's config without this package ever importing it (see this file's header comment for
// why). chread.Client implements this directly: ModeFor and Available() are already its own
// methods, with the identical signatures.
type CHReadModeResolver interface {
	// ModeFor resolves surface's current CH_READ_<SURFACE> flag, already folded with the
	// global CH_READS kill switch (config.CHReadOff whenever the router is killed, unconfigured,
	// or has never heard of this surface — chread.Client.ModeFor's own doc comment).
	ModeFor(surface string) config.CHReadMode
	// Available reports whether the pinned ClickHouse connection is currently believed
	// reachable. routeRead skips attempting the ClickHouse arm outright when this is false,
	// the same "skip rather than dial a server already known unreachable" rule
	// chDashboardEligible already applies via chdash.Client.Available().
	Available() bool
	// ShadowSample (PULSE-236 Track F2) is chread.Client.ShadowSample() — config.CHReadShadowSample,
	// carried through this same seam so routeRead's shadow branch can sample whether to attempt
	// the ClickHouse arm at all for this call, without this package importing chread or
	// config.CHReadShadowSample directly — the SAME gate TodaySinglePassShadowSample/
	// DashboardShadowSample already apply to their own shadow attempts (stats.go's
	// `rand.Float64() < sample` before calling in at all, never a post-hoc "ran it but discarded
	// the comparison"). A resolver that returns 0 (chread.Client's own zero-value default, and
	// fakeCHReadResolver's own zero value in this package's tests unless set) means "never
	// shadow-compare this surface" — the Postgres leaf still serves exactly as before, simply
	// with no detached ClickHouse attempt and no AnalyticsReadTotal clickhouse-engine sample for
	// that call.
	ShadowSample() float64
}

var (
	chReadResolverMu sync.RWMutex
	chReadResolver   CHReadModeResolver
)

// SetCHReadModeResolver installs the resolver, called once at boot by cmd/server/main.go after
// constructing the chread.Client. A nil resolver — never installed, every test that does not
// call this — is the safe default: currentCHReadResolver() then returns nil, and routeRead
// treats a nil resolver exactly like "every surface is off": always pgLeaf(ctx), unchanged.
func SetCHReadModeResolver(r CHReadModeResolver) {
	chReadResolverMu.Lock()
	chReadResolver = r
	chReadResolverMu.Unlock()
}

func currentCHReadResolver() CHReadModeResolver {
	chReadResolverMu.RLock()
	defer chReadResolverMu.RUnlock()
	return chReadResolver
}

// chreadShadowSem bounds how many shadow-mode ClickHouse attempts run AT ONCE, pod-wide across
// every surface — mirrors internal/api/dashboard_engine.go's chDashboardShadowSem exactly
// (same size, same reasoning): shadow attempts are monitoring, never on a request path, and
// must never compete with real user work for anything, including each other piling up.
var chreadShadowSem = make(chan struct{}, 2)

// chreadShadowTimeout bounds one detached shadow-mode ClickHouse attempt — mirrors
// internal/api/dashboard_engine.go's chShadowTimeout (same value, same reasoning: generous,
// because nothing on a request path is waiting for it).
const chreadShadowTimeout = 30 * time.Second

// Result labels for pulse_analytics_read_total's "result" dimension — see
// internal/metrics/pulse_metrics.go's AnalyticsReadTotal doc comment for the full contract
// (why postgres gets four values and clickhouse only two).
const (
	chreadResultOK            = "ok"
	chreadResultError         = "error"
	chreadResultFallbackOK    = "fallback_ok"
	chreadResultFallbackError = "fallback_error"
)

// routeRead is Track F1's leaf-side dispatch helper. ctx carries the surface tag
// (analytics.WithSurface) a handler (or, once a real surface is migrated, the leaf itself) set
// before calling in; pgLeaf is the existing Postgres implementation, UNCHANGED; chArm is the
// surface's ClickHouse arm — for Track F1 itself, only ever a fabricated closure in a test,
// since no real surface is migrated yet (plan §2 F1: "add a no-op/example surface only in
// tests").
//
// Dispatch, in order:
//  1. No surface tag, or no resolver installed: straight to pgLeaf(ctx). Not counted — an
//     untagged leaf is invisible to the router by construction (analytics.WithSurface's own
//     doc comment). After the ingest cut both are refused instead (UntaggedRead, "no_router").
//  2. ctx is already marked as running inside a ClickHouse fallback (analytics.IsFallback):
//     straight to pgLeaf(ctx), still counted (as a fallback outcome) but WITHOUT consulting
//     ModeFor again — NON-NEGOTIABLE: never a second ClickHouse attempt inside a fallback.
//  3. ModeFor(surface) == CHReadOff: pgLeaf(ctx), counted as ok|error (not a fallback — the
//     surface is simply not on ClickHouse right now).
//  4. ModeFor == CHReadShadow: pgLeaf(ctx) is served and returned; chArm runs DETACHED (its
//     own ctx, its own bounded timeout and semaphore — never the caller's ctx or deadline),
//     purely for measurement, and can never affect what is returned or how long this call
//     takes to return it.
//  5. ModeFor == CHReadOn: chArm(ctx) runs first. Success serves its result directly (engine
//     "clickhouse", result "ok") — pgLeaf is never called. Failure marks ctx with
//     analytics.MarkFallback and runs pgLeaf on THAT marked ctx, counted as fallback_ok /
//     fallback_error.
//
// RouteRead exposes routeRead to a caller outside this package whose Postgres and ClickHouse arms
// already share routeRead's exact shape — `func(ctx) (T, error)` — closely enough that a
// dedicated `...Routed` wrapper method (GetEventPropertyKeysRouted, GetOrgPageviewUsageRouted,
// …) would be pure boilerplate. PULSE-282 Track A6's 13 full-list leaves are exactly this: one
// shape (`func(ctx) ([]T, error)`, T varying per leaf's own row type), called from
// internal/api's own handler, so ONE generic export here replaces what would otherwise be 13
// near-identical methods. Every existing single-purpose `...Routed` method is unaffected and
// stays as it is — this is for a caller that wants the router with no bespoke wrapper of its own,
// not a replacement for the named pattern.
func RouteRead[T any](ctx context.Context, pgLeaf func(context.Context) (T, error), chArm func(context.Context) (T, error)) (T, error) {
	return routeRead(ctx, pgLeaf, chArm)
}

func routeRead[T any](ctx context.Context, pgLeaf func(context.Context) (T, error), chArm func(context.Context) (T, error)) (T, error) {
	surface, ok := analytics.SurfaceFrom(ctx)
	if !ok {
		// * PUL-16 Phase 2: a read whose shape no ClickHouse arm covers yet arrives marked
		// * (analytics.WithIneligible) instead of tagged. Counted, then the leaf runs — the only
		// * implementation that shape has today.
		if ineligible, marked := analytics.IneligibleFrom(ctx); marked {
			return RouteIneligible(ctx, ineligible, pgLeaf)
		}
		if PostgresEventsRetired() {
			// * After the ingest cut a routed read that arrives neither tagged nor marked is refused
			// * too, never run on its Postgres leaf (Phase 4 §4A.15): the leaf reads `events`, frozen
			// * at the cut and to be dropped. Every production call site tags or marks its ctx (audited
			// * 12-10-2026, all 84), so this is the refusal a future untagged caller gets instead of
			// * a silent stale answer — and, once the table is dropped, instead of a missing-relation
			// * error.
			var zero T
			return zero, RefusePostgresRead(UntaggedRead, "untagged")
		}
		return pgLeaf(ctx)
	}
	resolver := currentCHReadResolver()
	if resolver == nil {
		if PostgresEventsRetired() {
			// * After the ingest cut (cut gate 8) a tagged read with no router is refused, never
			// * served from the Postgres leaf. cmd/server refuses to boot the cut with CH_READS off,
			// * so only a miswired process reaches this.
			var zero T
			return zero, RefusePostgresRead(surface, "no_router")
		}
		return pgLeaf(ctx)
	}

	if analytics.IsFallback(ctx) {
		if PostgresEventsRetired() {
			var zero T
			return zero, RefusePostgresRead(surface, "nested_fallback")
		}
		return runCHReadPostgres(ctx, surface, pgLeaf, true)
	}

	mode := resolver.ModeFor(surface)
	switch mode {
	case config.CHReadOn:
		// * 🔴 NO POSTGRES FALLBACK (PUL-16, ruling 09-10-2026). An "on" surface is served by
		// * ClickHouse or fails with a classified error: a ClickHouse outage, a stale watermark, a
		// * full live gate or the row guard is a failed read the caller reports, never a silent
		// * Postgres one. ClickHouse runs one replica by decision, so an outage shows dashboards an
		// * error state until it is back. The one exception is a shape ClickHouse cannot answer yet
		// * (daystate_ineligible below), for which Postgres is the only implementation, not a
		// * fallback, until it gets a ClickHouse arm (an internal note
		// * one-analytical-db-design.md §4.3).
		if !resolver.Available() {
			metrics.AnalyticsReadTotal.WithLabelValues(surface, "clickhouse", chreadResultError).Inc()
			metrics.AnalyticsReadErrorTotal.WithLabelValues(surface, "unavailable").Inc()
			var zero T
			return zero, fmt.Errorf("%s: %w", surface, ErrClickHouseUnavailable)
		}
		chStart := time.Now()
		result, chErr := chArm(ctx)
		metrics.AnalyticsReadSeconds.WithLabelValues(surface, "clickhouse").Observe(time.Since(chStart).Seconds())
		if chErr == nil {
			metrics.AnalyticsReadTotal.WithLabelValues(surface, "clickhouse", chreadResultOK).Inc()
			return result, nil
		}
		metrics.AnalyticsReadTotal.WithLabelValues(surface, "clickhouse", chreadResultError).Inc()
		// Every fallback names its reason (PULSE-296): with every surface on, result="error" alone
		// could not say whether a surface is losing reads to a full live gate, the row guard, the
		// watermark budget or a real ClickHouse failure. The class vocabulary is fixed, so the
		// label stays bounded; the log line carries no request input beyond the surface.
		class := chreadErrorClass(chErr)
		if class == "daystate_ineligible" || class == "filtered_over_budget" {
			// * Not a failure: a shared build over DASHBOARD_CH_MAX_RANGE that per-day state could
			// * not answer (errSharedBuildOverRange), or a FILTERED one whose scan or qualifying
			// * sessions are over the raw build's budget (errFilteredOverBudget, PUL-17 ruling Q5
			// * Stage 1). ClickHouse has no answer for either shape yet; Postgres is its only
			// * implementation until Phase 2 gives it one.
			// * 🔴 After the ingest cut that implementation reads a table frozen at the cut: refused
			// * (counted as refused_<class>), never a silent stale answer (cut gate 8). A range per-day
			// * state does not cover YET (chErr carries ErrRangePreparing) is refused as Preparing, which
			// * the API answers "try again in a moment" rather than as a shape it cannot build.
			if PostgresEventsRetired() {
				var zero T
				return zero, RefusePostgresReadWithCause(surface, class, chErr)
			}
			metrics.AnalyticsReadFallbackTotal.WithLabelValues(surface, class).Inc()
			return runCHReadPostgres(ctx, surface, pgLeaf, true)
		}
		metrics.AnalyticsReadErrorTotal.WithLabelValues(surface, class).Inc()
		if class != "canceled" {
			slog.Warn("chread: clickhouse arm failed; returning the error (no postgres fallback)", "surface", surface, "class", class)
		}
		var zero T
		return zero, fmt.Errorf("%s: %w", surface, chErr)

	case config.CHReadShadow:
		// * PULSE-236 Track F2: the Postgres leaf runs and is returned FIRST — unlike Track F1's
		// * original shape, which fired the ClickHouse arm concurrently with it — because a real
		// * comparison (runCHReadShadowCompare below) needs this call's own result to diff
		// * against, the same "serve Postgres, compare after" order shadowCompareDashboardEngine
		// * already uses (internal/api/dashboard_engine.go). This changes nothing about what is
		// * returned or how long the CALLER waits: the comparison attempt remains entirely
		// * detached, on its own context, after this function has already returned.
		//
		// * PULSE-291 part B: pgSnapshotAt is captured HERE, immediately before the Postgres leaf
		// * actually runs, in the identical Go wall-clock domain events.created_at is stamped in
		// * (internal/api/events.go's ingest handler, time.Now() at HTTP-receipt — the SAME clock
		// * domain classifyShadowSkew's own doc comment already establishes for the dashboard's
		// * older shadow mechanism: no DB-side NOW() appears anywhere in this comparison, so there
		// * is no cross-clock-domain skew for a pod/DB clock difference to introduce). rangeEnd is
		// * read from ctx (analytics.WithRangeEnd — each Track A surface's own *SurfaceCtx helper
		// * sets it alongside WithSurface) so a CLOSED range is compared strictly, rather than
		// * routeRead's own generic-over-T shape forcing a zero time.Time through as it used to.
		if PostgresEventsRetired() {
			// * Shadow serves Postgres. cmd/server refuses to boot the cut with a known surface in
			// * shadow, so only a surface it does not know reaches this.
			var zero T
			return zero, RefusePostgresRead(surface, "surface_shadow")
		}
		pgSnapshotAt := time.Now()
		rangeEnd, _ := analytics.RangeEndFrom(ctx)
		result, err := runCHReadPostgres(ctx, surface, pgLeaf, false)
		if err == nil && resolver.Available() && shadowSampled(resolver.ShadowSample()) {
			runCHReadShadowCompare(surface, chArm, result, pgSnapshotAt, rangeEnd)
		}
		return result, err

	default: // config.CHReadOff, or any unrecognised value — fail to the safe side.
		if PostgresEventsRetired() {
			// * After the cut the safe side is a refusal: an "off" surface is served by Postgres
			// * `events`, frozen at the cut. cmd/server refuses to boot the cut with a known surface
			// * off, so only a surface it does not know (ModeFor answers off) reaches this.
			var zero T
			return zero, RefusePostgresRead(surface, "surface_off")
		}
		return runCHReadPostgres(ctx, surface, pgLeaf, false)
	}
}

// RouteIneligible runs pgLeaf for a read whose request shape surface's ClickHouse arm cannot
// answer yet, counting it on pulse_analytics_read_ineligible_total{surface} (PUL-16 Phase 2: the
// Postgres-only reads, measured so they can be given ClickHouse arms in volume order and proven
// gone). The mark is cleared on the ctx the leaf gets, so a nested routed leaf is not counted
// twice. For a call site that decides eligibility itself and never reaches routeRead.
//
// After the ingest cut (PostgresEventsRetired) the leaf is never run: the read is refused, counted on
// pulse_analytics_read_fallback_total{surface, reason="refused_ineligible"} instead (cut gate 8).
func RouteIneligible[T any](ctx context.Context, surface string, pgLeaf func(context.Context) (T, error)) (T, error) {
	if PostgresEventsRetired() {
		var zero T
		return zero, RefusePostgresRead(surface, "ineligible")
	}
	metrics.AnalyticsReadIneligibleTotal.WithLabelValues(surface).Inc()
	return pgLeaf(analytics.WithIneligible(ctx, ""))
}

// ErrClickHouseUnavailable is an "on" surface's read when ClickHouse is believed unreachable
// (chdash.Client.Available() false: a connection-class failure, or no answer yet since boot).
// Since PUL-16 it is returned to the caller instead of routing the read to Postgres.
var ErrClickHouseUnavailable = errors.New("clickhouse unavailable")

// runCHReadPostgres runs pgLeaf, timing and counting it under engine "postgres". asFallback
// selects which pair of result labels apply (chreadResultFallbackOK/Error vs chreadResultOK/
// Error — AnalyticsReadTotal's own doc comment has the full contract) and, when true, marks the
// ctx handed to pgLeaf with analytics.MarkFallback so any NESTED routeRead call sharing this ctx
// never attempts ClickHouse again for the rest of this request chain.
func runCHReadPostgres[T any](ctx context.Context, surface string, pgLeaf func(context.Context) (T, error), asFallback bool) (T, error) {
	if asFallback {
		ctx = analytics.MarkFallback(ctx)
	}
	start := time.Now()
	result, err := pgLeaf(ctx)
	metrics.AnalyticsReadSeconds.WithLabelValues(surface, "postgres").Observe(time.Since(start).Seconds())
	okLabel, errLabel := chreadResultOK, chreadResultError
	if asFallback {
		okLabel, errLabel = chreadResultFallbackOK, chreadResultFallbackError
	}
	if err != nil {
		metrics.AnalyticsReadTotal.WithLabelValues(surface, "postgres", errLabel).Inc()
	} else {
		metrics.AnalyticsReadTotal.WithLabelValues(surface, "postgres", okLabel).Inc()
	}
	return result, err
}

// shadowSampled reports whether this shadow attempt should run at all, given rate — the
// resolver's own ShadowSample() value. Special-cased at both ends so a configured 0 or 1 never
// touches rand at all (rate<=0 can never sample, rate>=1 always does — functionally identical to
// a bare `rand.Float64() < rate` either way, but deterministic in a test and free of a wasted
// call to a shared global PRNG for the overwhelmingly common "surface never samples" case: every
// surface not yet migrated has ShadowSample()==0 via chread.Client's own zero-value default).
func shadowSampled(rate float64) bool {
	if rate <= 0 {
		return false
	}
	if rate >= 1 {
		return true
	}
	return rand.Float64() < rate
}

// runCHReadShadowCompare attempts chArm off the response path, DELIBERATELY on its own detached
// context (context.Background(), never the live request's — a cancelled/finished request must
// not cut a shadow attempt short, the same reasoning shadowCompareDashboardEngine's own doc
// comment gives), bounded by chreadShadowTimeout, gated by chreadShadowSem (a full semaphore
// skips the attempt entirely rather than queuing behind other shadow work — shadow traffic must
// never back up), and recovers from a panic in chArm itself so a broken ClickHouse arm can never
// take the serving goroutine down with it. want is the result routeRead already served from
// Postgres for this same call — PULSE-236 Track F2's own addition over Track F1's original
// metrics-only runCHReadShadow: once chArm succeeds, its result is diffed against want with
// ShadowDiff/ClassifyShadowDiff (chread_shadow_compare.go) and the outcome is counted under
// AnalyticsReadCompareTotal, generalising shadowCompareDashboardEngine to every router surface.
//
// pgSnapshotAt is routeRead's own capture of "immediately before the Postgres leaf ran" (its own
// call site's doc comment); rangeEnd is the request's real range end, read from ctx by routeRead
// (analytics.RangeEndFrom) — PULSE-291 part B, both threaded into ClassifyShadowDiff below instead
// of the zero time.Time this used to pass unconditionally. The detached ctx this function builds
// is marked analytics.MarkShadowRead (PULSE-291 part A) and carries a fresh
// analytics.ShadowSkewMeta (WithShadowSkewMeta) BEFORE chArm ever runs: a Track A surface's own
// ClickHouse arm (chStatsArm and its three siblings, internal/api/chread_*.go) reads that meta
// back off ITS OWN ctx parameter (a descendant of this one — context.Value walks up the parent
// chain through the context.WithTimeout wrapping chArm's own implementation adds, so the lookup
// still finds it) and fills in the ClickHouse-side snapshot instant and a late-row counter once its
// own build succeeds; this function reads the SAME meta back, off the SAME ctx, once chArm itself
// returns, to build ClassifyShadowDiff's "got" wrapper below. A surface that never fills the meta
// (every surface besides the four Track A ones that call sharedBuildOrDirect's gatedBuild, and any
// Track A arm whose build itself failed) leaves it at its zero value — CHSkew() then returns a
// zero time and a nil counter, which the wrapper below turns into a zero ShadowSnapshotAt()
// (ClassifyShadowDiff's own "chSnapshotAt.IsZero() -> mismatch" short-circuit), the exact same
// safe default as a result type that never implemented ShadowSnapshotAt at all.
func runCHReadShadowCompare[T any](surface string, chArm func(context.Context) (T, error), want T, pgSnapshotAt time.Time, rangeEnd time.Time) {
	select {
	case chreadShadowSem <- struct{}{}:
	default:
		metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "skipped_busy").Inc()
		return
	}
	go func() {
		defer func() { <-chreadShadowSem }()
		defer func() {
			if r := recover(); r != nil {
				slog.Error("chread: shadow compare panicked", "surface", surface, "recover", r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), chreadShadowTimeout)
		defer cancel()
		ctx = analytics.MarkShadowRead(ctx)
		ctx, skewMeta := analytics.WithShadowSkewMeta(ctx)

		start := time.Now()
		got, err := chArm(ctx)
		metrics.AnalyticsReadSeconds.WithLabelValues(surface, "clickhouse").Observe(time.Since(start).Seconds())
		if err != nil {
			if errors.Is(err, analytics.ErrShadowLiveBusy) {
				// * PULSE-291 part A: the live-concurrency gate had no slot it could spare for a
				// * shadow attempt without risking live traffic queuing behind it — ClickHouse was
				// * never actually called (chCtx/gatedBuild returned before dialing anything), so
				// * this is counted as its own result, never clickhouse/error (which would read as
				// * "ClickHouse answered with a failure") and never ch_error below (same reason).
				metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "skipped_live_busy").Inc()
				return
			}
			metrics.AnalyticsReadTotal.WithLabelValues(surface, "clickhouse", chreadResultError).Inc()
			metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "ch_error").Inc()
			// The CLASS only, never err.Error(): a ClickHouse exception can quote the statement,
			// and its literals can be visitor-supplied. Unlogged, two production ch_errors on
			// 04-10-2026 could not be told apart (row guard vs watermark vs timeout).
			slog.Warn("chread: shadow clickhouse error", "surface", surface, "class", chreadErrorClass(err))
			return
		}
		metrics.AnalyticsReadTotal.WithLabelValues(surface, "clickhouse", chreadResultOK).Inc()

		diffs := ShadowDiff(got, want)
		if len(diffs) == 0 {
			metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, "equal").Inc()
			return
		}
		// * PULSE-291 part B: got/want are wrapped (never the real routed values, which may
		// * implement neither interface) in the two small ShadowSnapshotAt/ShadowLateRowCounter
		// * adapters below, carrying the metadata the arm/leaf recorded rather than requiring the
		// * routed result TYPE itself to grow per-engine fields (analytics.ShadowSkewMeta's own
		// * doc comment on why: routeRead is generic over ONE T shared by both engines).
		chSnapshotAt, lateRowCounter := skewMeta.CHSkew()
		classifyGot := shadowSkewResult{snapshotAt: chSnapshotAt, lateRowCounter: lateRowCounter}
		classifyWant := shadowSkewResult{snapshotAt: pgSnapshotAt}
		result, lateRows := ClassifyShadowDiff(ctx, diffs, classifyGot, classifyWant, rangeEnd)
		metrics.AnalyticsReadCompareTotal.WithLabelValues(surface, result).Inc()
		if result == "ingest_skew" {
			// * INFO, not Warn — a measured, explained difference, the same distinction
			// * classifyShadowSkew's own doc comment draws (never confused with a real
			// * divergence: ClassifyShadowDiff only ever returns "ingest_skew" after an actual
			// * lateRows > 0 measurement, never assumed).
			slog.Info("chread: shadow diff explained by late-arriving rows",
				"surface", surface, "firstDiff", diffs[0].Path, "diffCount", len(diffs), "lateRows", lateRows)
			return
		}
		// * First differing field NAME only, never a value — diffs[0].Path is a struct field
		// * path (e.g. "Stats.Pageviews"), never a path/referrer/goal name a visitor supplied
		// * (ShadowFieldDiff's own doc comment).
		slog.Warn("chread: shadow mismatch",
			"surface", surface, "firstDiff", diffs[0].Path, "diffCount", len(diffs), "lateRows", lateRows)
	}()
}

// shadowSkewResult implements ShadowSnapshotAt (always) and ShadowLateRowCounter (when
// lateRowCounter is non-nil) for ClassifyShadowDiff's own got/want parameters, without requiring
// the ACTUAL routed result type (shared, by construction, between the Postgres leaf and the
// ClickHouse arm — routeRead's own [T any] shape, this file's header comment) to carry per-engine
// fields of its own. Constructed fresh per shadow-compare attempt from analytics.ShadowSkewMeta
// (the ClickHouse side) and pgSnapshotAt (the Postgres side, routeRead's own plain parameter) —
// never persisted, never part of what any caller actually receives.
type shadowSkewResult struct {
	snapshotAt     time.Time
	lateRowCounter func(ctx context.Context, since time.Time) (int, error)
}

func (s shadowSkewResult) ShadowSnapshotAt() time.Time { return s.snapshotAt }

func (s shadowSkewResult) ShadowLateRowCount(ctx context.Context, since time.Time) (int, error) {
	if s.lateRowCounter == nil {
		return 0, nil
	}
	return s.lateRowCounter(ctx, since)
}

// chreadErrorClass names a ClickHouse arm failure by a fixed vocabulary, for logs. The
// sentinel texts are chdash's (ErrTooManyRows, ErrWatermarkStale); this package cannot import
// chdash (chdash imports database), so they are matched by their fixed message text.
func chreadErrorClass(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, ErrClickHouseUnavailable):
		return "unavailable"
	case errors.Is(err, ErrImportedHistoryNotReady):
		return ImportedNotReadyClass
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	msg := err.Error()
	lowerMsg := strings.ToLower(msg)
	switch {
	case strings.Contains(msg, "estimated row count exceeds"):
		return "row_guard"
	case strings.Contains(msg, "cdc watermark has not reached"):
		return "watermark_stale"
	case strings.Contains(msg, "MEMORY_LIMIT_EXCEEDED"):
		return "memory_limit"
	// ClickHouse's TOTAL/server-wide OOM (code 241, the OvercommitTracker) is a distinct text
	// shape from the per-query MEMORY_LIMIT_EXCEEDED case above ("(total) memory limit exceeded",
	// never carrying that exact uppercase constant) — same underlying condition (the server
	// refused the query for memory), so it must land in the same class rather than "other".
	// Matched case-insensitively since the exact capitalisation isn't a stable server contract.
	case strings.Contains(lowerMsg, "memory limit") && strings.Contains(lowerMsg, "exceeded"):
		return "memory_limit"
	case strings.Contains(msg, "TIMEOUT_EXCEEDED"):
		return "timeout"
	case strings.Contains(msg, "per-day state cannot answer a range over"):
		// internal/api's errSharedBuildOverRange (PULSE-346): a range over DASHBOARD_CH_MAX_RANGE
		// that per-day state could not serve; the raw build is never run over that cap.
		return "daystate_ineligible"
	case strings.Contains(msg, "is over the raw build's budget"):
		// internal/api's errFilteredOverBudget (PUL-17, ruling Q5 Stage 1): a filtered range over
		// DASHBOARD_CH_MAX_RANGE whose rows in range (the scan guard) or qualifying sessions (the
		// filtered row guard) are over budget. Matched after "estimated row count exceeds" on
		// purpose: a filtered range inside the cap keeps row_guard, its own refusal.
		return "filtered_over_budget"
	case strings.Contains(msg, "not configured"):
		return "unconfigured"
	case strings.Contains(msg, "live concurrency gate"), strings.Contains(msg, "declined the live-concurrency gate"):
		// internal/api's errDashboardCHBusy and analytics.ErrShadowLiveBusy: every live slot was
		// taken. Matched by text like every class above — internal/api imports this package, so
		// its sentinel cannot be referenced here.
		return "busy"
	}
	return "other"
}
