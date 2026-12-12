package database

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"
	"golang.org/x/sync/errgroup"
)

// * funnelDayQuerier is satisfied by both *sql.DB (every live read) and
// * *sql.Tx (the funnels rollup writer, internal/aggregator/funnels_rollup.go
// * — PULSE-182's lanes contract requires every writer statement to run
// * through the ONE transaction the shared RollupWriter loop opened, never a
// * pool connection of its own). One query builder serves both so the
// * writer's day-scoped measurement and the live reader's can never drift
// * into two implementations of "what does one day's funnel look like."
type funnelDayQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
}

// * funnelDayFanoutLimit bounds how many day-scoped funnel queries run
// * concurrently for one preview/saved-funnel read. Matches GetAllFunnelStats'
// * existing SetLimit(4) (funnels_stats.go) rather than inventing a second
// * concurrency constant — both are bounded against the shared pod's
// * max_connections=100 across two replicas and every tenant (PULSE-182
// * architecture panel, judge.md §6: "start at SetLimit(4) and raise only
// * after measuring headroom").
const funnelDayFanoutLimit = 4

// * funnelDayStats holds ONE site-local day's chained-funnel measurement:
// * per-step reach counts and the RAW per-transition time samples, in
// * SECONDS — never a percentile. Percentiles do not average across days;
// * concatenated raw samples do (sort the union, re-run the identical
// * linear-interpolation PERCENTILE_CONT(0.5) uses — see medianContInterp
// * below). All three slices are indexed like FunnelStats.Steps: index i is
// * step i+1 (1-based). fromPrevTimes[0]/fromEntryTimes[0] are always empty —
// * there is no "previous step" or "entry" transition into the entry step
// * itself.
type funnelDayStats struct {
	reached        []int
	fromPrevTimes  [][]float64
	fromEntryTimes [][]float64
}

// * getFunnelDayStats is getFunnelStatsOptimized (funnels_stats.go) windowed
// * to exactly ONE site-local day, with medians replaced by raw sample
// * arrays. Same chained-CTE body (buildFunnelStepParts, buildChainedStepCTEs
// * — step matching, revisit/repeated-step semantics, wildcard/regex/contains
// * step types, and dimension filters are therefore byte-identical to the
// * live whole-range query), same funnelScanLookahead margin for a later step
// * landing after the day closes.
// *
// * 🔑 WHY A SINGLE DAY IS A VALID UNIT AT ALL: funnelScanLookahead's own
// * comment (funnels_stats.go) already establishes that session_id is salted
// * by the SITE-LOCAL date, so no conversion can span more than one
// * site-local day — a conversion completes within one SESSION. Entries are
// * therefore partitioned across days with no overlap and no double-count:
// * this call's step1_completed only admits entries inside [dayStart,
// * dayEnd), and a DIFFERENT day's call owns every other entry.
// *
// * 🔑 BOUNDARY CONVENTION: dayStart/dayEnd are EXCLUSIVE-upper-bound site-
// * local day bounds (dayEnd = the NEXT day's local midnight) — matching the
// * dashboard rollup writer's own convention (internal/aggregator/rollups.go
// * buildRollupTempTables: "timestamp >= $2 AND timestamp < $3"), not
// * GetFunnelStats' historical inclusive "end of day minus one microsecond"
// * convention. The two are numerically equivalent at Postgres's microsecond
// * timestamp resolution (nothing in this product writes sub-microsecond
// * timestamps), so callers that fan out over an inclusive [from, to] range
// * (funnelDayWindows, below) can safely convert to this function's
// * exclusive-dayEnd convention per day without changing which events match.
func (c *Client) getFunnelDayStats(ctx context.Context, siteID string, steps []FunnelStep, dayStart, dayEnd time.Time, filters []DimensionFilter) (*funnelDayStats, error) {
	return queryFunnelDayStats(ctx, c.getDB(), siteID, steps, dayStart, dayEnd, filters)
}

// * FunnelDayRollup is the writer-facing export of funnelDayStats — named and
// * typed for internal/aggregator (a different package, which cannot see this
// * package's unexported result type) rather than handing out two shapes for
// * one measurement.
type FunnelDayRollup struct {
	Reached        []int
	FromPrevTimes  [][]float64
	FromEntryTimes [][]float64
}

// * QueryFunnelDayStatsTx is getFunnelDayStats run against a caller-owned
// * transaction instead of the connection pool — the ONE entry point
// * internal/aggregator's funnels rollup writer uses, so a saved funnel's
// * persisted row and a live preview's day-scoped query are always the exact
// * same SQL. No page filter ever applies: funnel_daily is built without them, per
// * the design doc's D3 scope boundary (filtered long ranges stay phase 2); the
// * funnel's own visits do, below, because they are part of what the funnel counts.
// *
// * readStart (PULSE-333 phase 2) is the writer's own read-start instant (its database clock,
// * read before this call — internal/aggregator's writeFunnelsDay) — when the day's rows come
// * from ClickHouse (CHFunnelDailySurface on), the arm waits for the CDC watermark to reach
// * readStart EXACTLY, never the live reads' tolerant wait (funnels_rollup_ch.go's own doc comment
// * has the reasoning). On Postgres readStart is unused — the unchanged tx-scoped SELECT already
// * runs inside the writer's own transaction, which started at or after it.
//
// visits are the funnel's own visits (Funnel.VisitFilters, migration 291; nil for every visit): what the funnel is,
// so its stored days count only those visits, as every live read of the funnel does. A day has no page filter, so on
// Postgres the visits take the statement's one whole-visit filter.
func QueryFunnelDayStatsTx(ctx context.Context, tx *sql.Tx, siteID string, steps []FunnelStep, visits []DimensionFilter, dayStart, dayEnd, readStart time.Time) (*FunnelDayRollup, error) {
	pgLeaf := func(ctx context.Context) (*FunnelDayRollup, error) {
		d, err := queryFunnelDayStats(ctx, tx, siteID, steps, dayStart, dayEnd, visits)
		if err != nil {
			return nil, err
		}
		return &FunnelDayRollup{Reached: d.reached, FromPrevTimes: d.fromPrevTimes, FromEntryTimes: d.fromEntryTimes}, nil
	}
	return routeRead(ctx, pgLeaf, func(ctx context.Context) (*FunnelDayRollup, error) {
		arm := currentFunnelDailyCHArm()
		if arm == nil {
			return nil, errFunnelDailyCHUnconfigured
		}
		return arm(ctx, siteID, steps, visits, dayStart, dayEnd, readStart)
	})
}

func queryFunnelDayStats(ctx context.Context, q funnelDayQuerier, siteID string, steps []FunnelStep, dayStart, dayEnd time.Time, filters []DimensionFilter) (*funnelDayStats, error) {
	numSteps := len(steps)
	if numSteps == 0 {
		return &funnelDayStats{}, nil
	}

	stepBoolCols, allStepConditions, args, argOffset := buildFunnelStepParts(siteID, steps, dayStart, dayEnd)
	filterClause, filterArgs := BuildFilterClause(filters, argOffset+1)
	args = append(args, filterArgs...)

	var stepCTEs []string
	stepCTEs = append(stepCTEs, `
		step1_completed AS (
			SELECT session_id, MIN(timestamp) as step_time
			FROM matching_events
			WHERE m1 AND timestamp < $3
			GROUP BY session_id
		)`)
	stepCTEs = append(stepCTEs, buildChainedStepCTEs(numSteps)...)

	var selectCols []string
	selectCols = append(selectCols, "(SELECT COUNT(*) FROM step1_completed) AS reached1")
	for i := 2; i <= numSteps; i++ {
		selectCols = append(selectCols, fmt.Sprintf(
			"(SELECT COUNT(*) FROM step%d_completed) AS reached%d", i, i))
	}
	// * Raw sample arrays, one pair per non-entry step — the day-scoped
	// * replacement for getFunnelStatsOptimized's PERCENTILE_CONT columns.
	// * COALESCE(..., '{}') so a step nobody reached this day scans as an
	// * empty array (never NULL, which pq.Array cannot scan into []float64).
	for i := 2; i <= numSteps; i++ {
		selectCols = append(selectCols, fmt.Sprintf(
			"(SELECT COALESCE(array_agg(EXTRACT(EPOCH FROM (sc.step_time - sp.step_time))), '{}') FROM step%d_completed sc JOIN step%d_completed sp ON sc.session_id = sp.session_id) AS prev%d",
			i, i-1, i))
		selectCols = append(selectCols, fmt.Sprintf(
			"(SELECT COALESCE(array_agg(EXTRACT(EPOCH FROM (sc.step_time - s1.step_time))), '{}') FROM step%d_completed sc JOIN step1_completed s1 ON sc.session_id = s1.session_id) AS entry%d",
			i, i))
	}

	query := fmt.Sprintf(`
		WITH matching_events AS (
			SELECT
				session_id,
				timestamp,
				%s
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+`
			  AND timestamp >= $2 AND timestamp < $3::timestamptz + INTERVAL %s
			  AND (%s)
			  %s
		),
		%s
		SELECT %s
	`,
		strings.Join(stepBoolCols, ", "),
		funnelScanLookahead,
		strings.Join(allStepConditions, " OR "),
		funnelVisitFilterPG(filterClause, funnelDayWindowPG),
		strings.Join(stepCTEs, ","),
		strings.Join(selectCols, ", "))

	queryCtx, cancel := context.WithTimeout(ctx, funnelStatsQueryTimeout)
	defer cancel()

	reached := make([]int, numSteps)
	scanArgs := make([]interface{}, 0, numSteps+2*(numSteps-1))
	for i := range reached {
		scanArgs = append(scanArgs, &reached[i])
	}
	prevArrs := make([]pq.Float64Array, numSteps-1)
	entryArrs := make([]pq.Float64Array, numSteps-1)
	for i := 0; i < numSteps-1; i++ {
		scanArgs = append(scanArgs, &prevArrs[i], &entryArrs[i])
	}

	if err := q.QueryRowContext(queryCtx, query, args...).Scan(scanArgs...); err != nil {
		return nil, fmt.Errorf("funnel day stats query failed: %w", err)
	}

	fromPrev := make([][]float64, numSteps)
	fromEntry := make([][]float64, numSteps)
	for i := 0; i < numSteps-1; i++ {
		fromPrev[i+1] = []float64(prevArrs[i])
		fromEntry[i+1] = []float64(entryArrs[i])
	}

	return &funnelDayStats{reached: reached, fromPrevTimes: fromPrev, fromEntryTimes: fromEntry}, nil
}

// * funnelDayWindows splits an INCLUSIVE [from, to] range (the convention
// * every caller of GetFunnelStats/PreviewFunnelStats already uses — "to" is
// * end-of-day: startOfDay + 24h - 1µs, from parseDateRange/ResolvePeriod)
// * into per-site-local-day [start, end) windows in getFunnelDayStats'
// * EXCLUSIVE-dayEnd convention. The walk is the same calendar-aware AddDate
// * idiom GetFunnelTrends already uses for its own bucket walk, not a new one.
// *
// * 🔴 CORRECTED (PULSE-182 fix-round, 01-10-2026): this used to claim "from
// * is always already a constructed local midnight for every real caller" —
// * false for period=1h/24h (ResolvePeriod anchors both to `now`, not to
// * midnight), and this function has NO way to notice: it always walks WHOLE
// * days starting at from's calendar date, so fed a sub-day or otherwise
// * non-day-aligned [from, to] it silently returns the containing day(s) in
// * full, wider than what was asked for. That was the bug — a 1h/24h funnel
// * read dispatched here came back as the WHOLE day's stats. Fixed not here
// * but at the callers: funnelRangeIsRollupEligible (below) is the gate every
// * caller of this function (fanOutFunnelDays, readFunnelStatsMerged) now
// * sits behind, so by the time a [from, to] pair reaches this walk, the
// * "from is local midnight AND to is a day boundary" precondition is
// * already proven, not assumed.
func funnelDayWindows(from, to time.Time) []struct{ start, end time.Time } {
	loc := from.Location()
	day := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, loc)
	var windows []struct{ start, end time.Time }
	for !day.After(to) {
		next := day.AddDate(0, 0, 1)
		windows = append(windows, struct{ start, end time.Time }{day, next})
		day = next
	}
	return windows
}

// * funnelRangeIsRollupEligible is the ONE gate all three funnel stats
// * dispatchers (GetFunnelStats, GetAllFunnelStats, PreviewFunnelStats) check
// * before routing a read through the rollup/day-decomposition path
// * (readFunnelStatsMerged / fanOutFunnelDays, both built on funnelDayWindows
// * above) instead of the original whole-range chained query
// * (getFunnelStatsOptimized). Mirrors the dashboard reader's own rule —
// * "rollup-eligible iff no filters and start is site-local midnight" — with
// * an END condition this lane's day-decomposition path additionally needs:
// * funnelDayWindows can only ever answer in WHOLE site-local days, so a
// * request whose end is not itself a day boundary (period=1h, period=24h,
// * or any other sub-day/rolling window — none of which ResolvePeriod
// * anchors to midnight) must take the original path, or the decomposed
// * answer silently widens to the containing day(s) — the BLOCKER this fixes.
// *
// * The day walk below is deliberately the EXACT same AddDate-based walk
// * funnelDayWindows performs (never Add(24h) — a DST day is 23 or 25 hours),
// * so "eligible" and "how the windows are actually computed" cannot drift
// * apart: this function returns true only when that walk, started at from's
// * midnight, lands EXACTLY one microsecond past `to` — the inclusive
// * end-of-day convention ResolvePeriod/parseDateRange already use for every
// * whole-day period (see utils_extra.go's "End-of-day boundaries subtract a
// * MICROSECOND" note). A `to` earlier than that (a sub-day end, e.g.
// * period=1h/24h) or later (impossible from any real caller, but handled
// * the same way) both correctly return false.
func funnelRangeIsRollupEligible(from, to time.Time, pf PageFilters) bool {
	// * funnel_daily is built UNFILTERED (D3's own scope boundary — see
	// * GetFunnelStats' doc) — a filtered read can never be safely answered
	// * from it, whatever the range. An event condition is a filter (it takes the
	// * request's PageFilters, not a bool, so no caller can forget the conditions).
	if !pf.Empty() {
		return false
	}

	loc := from.Location()
	startOfDay := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, loc)
	if !from.Equal(startOfDay) {
		return false
	}

	day := startOfDay
	for !day.After(to) {
		day = day.AddDate(0, 0, 1)
	}
	return day.Add(-time.Microsecond).Equal(to)
}

// * fanOutFunnelDays runs getFunnelDayStats once per day in [from, to],
// * bounded-concurrency (funnelDayFanoutLimit), and merges the results
// * EXACTLY — this is the one mechanism behind BOTH PreviewFunnelStats (every
// * day is live; there is nothing to save for an unsaved, ad-hoc funnel) and
// * the saved-funnel reader's live arm (today, plus any day funnel_daily
// * does not yet have a confirmed row for). A day-scoped query is the same
// * cost class as the audit's measured 1-day funnel (2.6-9.1s pre-index), so
// * a 30-day preview is <=30 such queries at funnelDayFanoutLimit-way
// * concurrency — seconds, not "scan the whole window at once" (ruling
// * D8: no caps, for every view).
func (c *Client) fanOutFunnelDays(ctx context.Context, siteID string, steps []FunnelStep, from, to time.Time, pf PageFilters) (*funnelStatsResult, error) {
	windows := funnelDayWindows(from, to)
	days := make([]*funnelDayStats, len(windows))

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(funnelDayFanoutLimit)
	for i, w := range windows {
		g.Go(func() error {
			d, err := c.funnelDayStatsRouted(gctx, siteID, steps, w.start, w.end, pf)
			if err != nil {
				return err
			}
			days[i] = d
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	return mergeFunnelDayStats(days, len(steps)), nil
}

// * sumFunnelDayStats sums reach counts and concatenates raw transition-time
// * samples across however many days were measured, into ONE combined day-
// * shaped value — the additive half of every multi-day funnel merge in this
// * design. Reach counts are additive because a session cannot repeat across
// * days (funnelScanLookahead's salted-session-id fact) — simpler than the
// * dashboard's own visitor problem, which needs a sketch BECAUSE a vkey CAN
// * repeat across days. nil entries in days are skipped (a day whose
// * concurrent fetch never ran, e.g. a zero-length window) rather than
// * panicking. Kept separate from the median computation below so the
// * saved-funnel reader (funnels_rollup_read.go) can sum its stored rollup
// * days and its live days SEPARATELY, then combine both sums before taking
// * one final median — concatenation must happen before interpolation, not
// * after, or the merge stops being exact.
func sumFunnelDayStats(days []*funnelDayStats, numSteps int) *funnelDayStats {
	out := &funnelDayStats{
		reached:        make([]int, numSteps),
		fromPrevTimes:  make([][]float64, numSteps),
		fromEntryTimes: make([][]float64, numSteps),
	}
	for _, d := range days {
		if d == nil {
			continue
		}
		for i := 0; i < numSteps && i < len(d.reached); i++ {
			out.reached[i] += d.reached[i]
		}
		for i := 0; i < numSteps && i < len(d.fromPrevTimes); i++ {
			out.fromPrevTimes[i] = append(out.fromPrevTimes[i], d.fromPrevTimes[i]...)
		}
		for i := 0; i < numSteps && i < len(d.fromEntryTimes); i++ {
			out.fromEntryTimes[i] = append(out.fromEntryTimes[i], d.fromEntryTimes[i]...)
		}
	}
	return out
}

// * funnelStatsResultFromDay turns one (possibly already-summed) day-shaped
// * value into the wire-level funnelStatsResult, taking the median ONCE, at
// * the end — see sumFunnelDayStats' comment for why this is a separate step.
func funnelStatsResultFromDay(d *funnelDayStats, numSteps int) *funnelStatsResult {
	result := &funnelStatsResult{counts: append([]int(nil), d.reached...)}
	if numSteps >= 2 {
		last := numSteps - 1
		result.medianConvert = medianContInterp(d.fromEntryTimes[last])
		result.convertSamples = d.fromEntryTimes[last]
		result.stepMedians = make([]*float64, numSteps-1)
		for i := 1; i < numSteps; i++ {
			result.stepMedians[i-1] = medianContInterp(d.fromPrevTimes[i])
		}
	}
	return result
}

// * mergeFunnelDayStats is sumFunnelDayStats + funnelStatsResultFromDay in
// * one call — the day fan-out's (PreviewFunnelStats, and the saved-funnel
// * reader's live-only days) merge path, where there is no separate rollup
// * sum to combine with first.
func mergeFunnelDayStats(days []*funnelDayStats, numSteps int) *funnelStatsResult {
	return funnelStatsResultFromDay(sumFunnelDayStats(days, numSteps), numSteps)
}

// * medianContInterp reproduces Postgres's PERCENTILE_CONT(0.5) WITHIN GROUP
// * algorithm exactly: sort ascending, interpolate linearly at the 0.5
// * fractional rank. Per the Postgres docs' own formula (1-based RN = 1 +
// * 0.5*(N-1); converted to a 0-based index here, which only shifts the
// * origin and leaves the interpolation weights unchanged): odd N lands
// * exactly on the middle element (frac=0), even N averages the two middle
// * elements (frac=0.5) — both are what PERCENTILE_CONT(0.5) itself returns.
// * Returns nil over an empty sample set, matching the live query's own
// * nullable-median convention (a step nobody reached has no median, not 0).
func medianContInterp(samples []float64) *float64 {
	n := len(samples)
	if n == 0 {
		return nil
	}
	sorted := make([]float64, n)
	copy(sorted, samples)
	sort.Float64s(sorted)

	rank := 0.5 * float64(n-1)
	lo := int(math.Floor(rank))
	hi := int(math.Ceil(rank))
	if lo == hi {
		v := sorted[lo]
		return &v
	}
	frac := rank - float64(lo)
	v := sorted[lo] + frac*(sorted[hi]-sorted[lo])
	return &v
}
