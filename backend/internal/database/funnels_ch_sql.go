package database

import (
	"fmt"
	"strings"
)

// ─── Funnels on ClickHouse: the per-day primitive (PULSE-236 Track D, plan §3) ──────────────────
//
// FunnelDayCHSQL is queryFunnelDayStats' statement (funnels_day.go) for the ClickHouse mirror: one
// site-local day's per-step reach counts and the raw per-transition time samples, in seconds.
// Same definitions, different shape:
//
//   - matching events: the same per-step conditions (FunnelStepCHCondition, buildStepCondition's
//     twin), the same row filter (not excluded, not convicted; plus `_deleted = 0` and FINAL, the
//     mirror's own tombstone and dedup rules), the same scan window: entries in [day_start,
//     day_end), later steps up to funnelScanLookahead (26 h) past day_end.
//   - chaining: Postgres chains step{N}_completed CTEs — step N is the EARLIEST matching event
//     strictly after step N-1's time and within 26 h of the step-1 entry. ClickHouse does not
//     materialise CTEs (each reference re-runs its whole chain), so the chain is computed per
//     session in one pass instead: the session's matching events sorted by timestamp, and each
//     step's time taken with arrayFirstIndex over that sorted array — the first element in time
//     order satisfying the step's condition is exactly the MIN the CTE takes. A session that never
//     reaches step N-1 has index 0 there and so 0 for every later step, as the CTE's JOIN drops it.
//   - samples: (t_N - t_{N-1}) and (t_N - t_1) in seconds per session reaching step N, as
//     groupArrayIf; the Go side computes medians from them exactly as it does for Postgres.
//
// Output columns, one row: reached1..reachedN (UInt64), then for every step 2..N its prev and
// entry sample arrays (Array(Float64)), in queryFunnelDayStats' own scan order.
//
// filterWhere is the page's dimension filter, as a row fragment (chfilter's `where`, its
// placeholders rebound): it keeps whole visits (funnelVisitFilterCH). visitsWhere is the funnel's own
// visits (PageFilters.FunnelVisits), compiled the same way with its own placeholders: a second
// whole-visit filter beside the page's, so each keeps the visits it describes and both must hold.
// conditionsWhere is the page's event conditions (EventConditionsCH), which keep whole visitor-days
// already. Each is "" for none.
//
// Named parameters: {site_id:UUID}, {day_start:DateTime64(6)}, {day_end:DateTime64(6)}, the step
// parameters FunnelStepCHCondition names ({fs<i>_…}), and whatever filterWhere and conditionsWhere
// bind.
func FunnelDayCHSQL(steps []FunnelStep, filterWhere, visitsWhere, conditionsWhere string) (string, map[string]any) {
	params := map[string]any{}
	n := len(steps)
	conds := make([]string, n)
	for i, s := range steps {
		conds[i] = FunnelStepCHCondition(s, i+1, params)
	}

	var mcols []string
	for i := range steps {
		mcols = append(mcols, fmt.Sprintf("ifNull(%s, 0) AS m%d", conds[i], i+1))
	}
	tupleCols := []string{"timestamp"}
	for i := range steps {
		tupleCols = append(tupleCols, fmt.Sprintf("m%d", i+1))
	}

	chain := funnelChainCH(n, 1)

	secs := func(a, b string) string {
		return fmt.Sprintf("(toUnixTimestamp64Micro(%s) - toUnixTimestamp64Micro(%s)) / 1000000.", a, b)
	}
	var out []string
	for k := 1; k <= n; k++ {
		out = append(out, fmt.Sprintf("countIf(i%[1]d > 0) AS reached%[1]d", k))
	}
	for k := 2; k <= n; k++ {
		out = append(out,
			fmt.Sprintf("groupArrayIf(%s, i%d > 0) AS prev%d", secs(fmt.Sprintf("t%d", k), fmt.Sprintf("t%d", k-1)), k, k),
			fmt.Sprintf("groupArrayIf(%s, i%d > 0) AS entry%d", secs(fmt.Sprintf("t%d", k), "t1"), k, k))
	}

	q := fmt.Sprintf(`WITH ev AS (
		SELECT session_id, timestamp, %[1]s
		FROM pulse.events FINAL
		WHERE site_id = {site_id:UUID} AND _deleted = 0 AND excluded = false`+MarkedRowsExcludedCH("")+HeldSessionsExcludedCH("", HoldsScopeSite)+`
			AND timestamp >= {day_start:DateTime64(6)} AND timestamp < {day_end:DateTime64(6)} + INTERVAL %[2]s
			AND (%[3]s)%[4]s
	),
	s AS (
		SELECT session_id, arraySort(x -> x.1, groupArray(tuple(%[5]s))) AS e
		FROM ev GROUP BY session_id
	),
	c AS (
		SELECT %[6]s
		FROM s
	)
	SELECT %[7]s
	FROM c
	SETTINGS do_not_merge_across_partitions_select_final = 1`,
		strings.Join(mcols, ", "), funnelScanLookaheadCH, strings.Join(conds, " OR "),
		funnelVisitFilterCH(filterWhere, funnelDayWindowCH)+funnelVisitFilterCH(visitsWhere, funnelDayWindowCH)+conditionsWhere,
		strings.Join(tupleCols, ", "), strings.Join(chain, ",\n\t\t\t"), strings.Join(out, ",\n\t\t"))
	return q, params
}

// funnelVisitFilterCH applies the page's dimension filter to whole visits, in every funnel statement
// here: filterWhere (the compiled filter's row fragment, " AND …") keeps every event of each session
// with at least one event in the statement's scan window that fits it, in the "all" or "any" mode
// it was compiled in. It used to be applied to each event row, so a page filter dropped every other
// page's events: under "page is /checkout" a funnel from / to /checkout lost its first step's
// events and read 0 at every step. The steps' own matching still sees every event of a kept session.
//
// window is the statement's own scan window (its ev CTE's), over the statement's own parameters.
// "" for no filter, so an unfiltered statement keeps its text byte for byte.
func funnelVisitFilterCH(filterWhere, window string) string {
	if filterWhere == "" {
		return ""
	}
	return `
			AND session_id IN (SELECT session_id FROM pulse.events FINAL
				WHERE site_id = {site_id:UUID} AND _deleted = 0 AND excluded = false` + MarkedRowsExcludedCH("") + HeldSessionsExcludedCH("", HoldsScopeSite) + window + filterWhere + `)`
}

// The statements' scan windows for funnelVisitFilterCH, as their ev CTEs write them: the day
// statement's (also the breakdown's and the trends'), and the exit pages'.
const (
	funnelDayWindowCH  = ` AND timestamp >= {day_start:DateTime64(6)} AND timestamp < {day_end:DateTime64(6)} + INTERVAL ` + funnelScanLookaheadCH
	funnelExitWindowCH = ` AND timestamp >= {from:DateTime64(6)} AND timestamp <= {to:DateTime64(6)}`
)

// funnelChainCH is THE ClickHouse definition of funnel chaining, shared by every funnel statement
// here (the day primitive, the breakdown) the way buildChainedStepCTEs is on Postgres: over a
// session's matching events `e`, sorted by timestamp (tuple element 1), with step k's boolean at
// tuple element k + mOffset. i1/t1 is the entry: the first step-1 match before {day_end} (the
// exclusive entry bound). Every later step k is the first match strictly after step k-1's time
// and within 26 h of the entry; i_k = 0 when the session never reaches it (and so every later
// index is 0, as the Postgres JOIN drops the session). t_k is only meaningful where i_k > 0.
func funnelChainCH(n, mOffset int) []string {
	chain := []string{
		fmt.Sprintf("arrayFirstIndex(x -> x.%d = 1 AND x.1 < {day_end:DateTime64(6)}, e) AS i1", 1+mOffset),
		"e[greatest(i1, 1)].1 AS t1",
	}
	for k := 2; k <= n; k++ {
		chain = append(chain,
			fmt.Sprintf("if(i%[2]d = 0, 0, arrayFirstIndex(x -> x.%[3]d = 1 AND x.1 > t%[2]d AND x.1 <= t1 + INTERVAL %[4]s, e)) AS i%[1]d",
				k, k-1, k+mOffset, funnelScanLookaheadCH),
			fmt.Sprintf("e[greatest(i%[1]d, 1)].1 AS t%[1]d", k))
	}
	return chain
}

// funnelScanLookaheadCH is funnelScanLookahead ('26 hours') in ClickHouse interval syntax.
const funnelScanLookaheadCH = "26 HOUR"

// FunnelStepCHCondition is buildStepCondition's ClickHouse twin for step number idx (1-based),
// registering its values in params under names prefixed fs<idx>_. Same matching rules:
//
//   - event step: event_name equality, AND every property filter — is: `->>` equals; contains:
//     `->>` ILIKE the escaped %value%; is_not: `->>` IS NULL OR differs; not_contains: `->>` IS
//     NULL OR NOT ILIKE. `->>` is CHJSONTextExpr, the byte-exact twin of Postgres's operator.
//   - page step: a pageview whose path equals (exact), ILIKEs the escaped %value% (contains) or
//     matches the pattern (regex: RE2 `match`, an unanchored search like Postgres `~`; RE2 is the
//     regex semantics of funnel steps — funnels_ch_seam.go has the ARE comparison).
//
// The result can be NULL (a NULL `->>` compared); callers wrap it in ifNull(…, 0) where a 0/1 is
// needed, which is what Postgres's WHERE does with a NULL.
func FunnelStepCHCondition(step FunnelStep, idx int, params map[string]any) string {
	p := func(suffix string, v any) string {
		name := fmt.Sprintf("fs%d_%s", idx, suffix)
		params[name] = v
		return name
	}
	if step.GetCategory() == "event" {
		parts := []string{fmt.Sprintf("event_name = {%s:String}", p("event", step.Value))}
		for j, pf := range step.PropertyFilters {
			key := p(fmt.Sprintf("pk%d", j), pf.Key)
			text := CHJSONTextExpr(key)
			switch pf.Operator {
			case "is":
				parts = append(parts, fmt.Sprintf("%s = {%s:String}", text, p(fmt.Sprintf("pv%d", j), pf.Value)))
			case "contains":
				parts = append(parts, fmt.Sprintf("%s ILIKE {%s:String}", text, p(fmt.Sprintf("pv%d", j), "%"+likePatternEscaper.Replace(pf.Value)+"%")))
			case "is_not":
				parts = append(parts, fmt.Sprintf("(%[1]s IS NULL OR %[1]s != {%[2]s:String})", text, p(fmt.Sprintf("pv%d", j), pf.Value)))
			case "not_contains":
				parts = append(parts, fmt.Sprintf("(%[1]s IS NULL OR %[1]s NOT ILIKE {%[2]s:String})", text, p(fmt.Sprintf("pv%d", j), "%"+likePatternEscaper.Replace(pf.Value)+"%")))
			}
		}
		return "(" + strings.Join(parts, " AND ") + ")"
	}
	switch step.Type {
	case "contains":
		return fmt.Sprintf("(event_name = 'pageview' AND path ILIKE {%s:String})", p("path", "%"+likePatternEscaper.Replace(step.Value)+"%"))
	case "regex":
		return fmt.Sprintf("(event_name = 'pageview' AND match(path, {%s:String}))", p("path", step.Value))
	default:
		return fmt.Sprintf("(event_name = 'pageview' AND path = {%s:String})", p("path", step.Value))
	}
}

// FunnelExitPagesCHSQL is getExitPagesForStep's statement for the ClickHouse mirror: the top 10
// exit pages of sessions that matched step stepIdx+1's condition but never step stepIdx+2's,
// inside 26 h of their step-1 entry. Same deliberately looser semantics as the Postgres query
// (its own doc): a step is "matched the condition", never re-chained; the entry is the session's
// first step-1 match; the matching scan is [from, to] with no look-ahead; the drop time is the
// session's last step-(stepIdx+1) match in the window; its exit pages are its pageviews in
// (drop_time, drop_time + 1 h] — every pageview of the session, not filtered by the dimension
// filter, as the Postgres join back to `events` is not. Counted per path by distinct session.
// filterWhere keeps whole visits in the matching scan (funnelVisitFilterCH, over [from, to]), and
// conditionsWhere is the page's event conditions, as FunnelDayCHSQL takes them.
//
// One difference, on purpose: Postgres orders `visitors DESC LIMIT 10` with no tie-break, so two
// paths tied at the cut may swap between runs; this orders `visitors DESC, path` (plan §4.2.6).
//
// Named parameters: {site_id:UUID}, {from:DateTime64(6)}, {to:DateTime64(6)}, the step parameters,
// and whatever filterWhere and conditionsWhere bind.
func FunnelExitPagesCHSQL(steps []FunnelStep, stepIdx int, filterWhere, visitsWhere, conditionsWhere string) (string, map[string]any) {
	params := map[string]any{}
	conds := make([]string, len(steps))
	var mcols []string
	for i, s := range steps {
		conds[i] = FunnelStepCHCondition(s, i+1, params)
		mcols = append(mcols, fmt.Sprintf("ifNull(%s, 0) AS m%d", conds[i], i+1))
	}
	cur, next := stepIdx+1, stepIdx+2
	q := fmt.Sprintf(`WITH ev AS (
		SELECT session_id, timestamp, %[1]s
		FROM pulse.events FINAL
		WHERE site_id = {site_id:UUID} AND _deleted = 0 AND excluded = false`+MarkedRowsExcludedCH("")+HeldSessionsExcludedCH("", HoldsScopeSite)+`
			AND timestamp >= {from:DateTime64(6)} AND timestamp <= {to:DateTime64(6)}
			AND (%[2]s)%[3]s
	),
	s AS (
		SELECT session_id, minIf(timestamp, m1 = 1) AS entry, groupArray(tuple(timestamp, m%[4]d, m%[5]d)) AS e
		FROM ev GROUP BY session_id
		HAVING countIf(m1 = 1) > 0
	),
	w AS (
		SELECT session_id,
			arrayFilter(x -> x.1 >= entry AND x.1 <= entry + INTERVAL %[6]s, e) AS win
		FROM s
	),
	dropped AS (
		SELECT session_id, arrayMax(arrayMap(x -> x.1, arrayFilter(x -> x.2 = 1, win))) AS drop_time
		FROM w
		WHERE arrayExists(x -> x.2 = 1, win) AND NOT arrayExists(x -> x.3 = 1, win)
	)
	SELECT p.path AS path, toInt64(uniqExact(p.session_id)) AS visitors
	FROM pulse.events AS p FINAL
	INNER JOIN dropped AS d ON p.session_id = d.session_id
	WHERE p.site_id = {site_id:UUID} AND p._deleted = 0 AND p.excluded = false`+MarkedRowsExcludedCH("p.")+HeldSessionsExcludedCH("p.", HoldsScopeSite)+`
		AND p.event_name = 'pageview'
		AND p.timestamp > {from:DateTime64(6)} AND p.timestamp <= {to:DateTime64(6)} + INTERVAL 1 HOUR
		AND p.timestamp > d.drop_time AND p.timestamp <= d.drop_time + INTERVAL 1 HOUR
	GROUP BY p.path
	ORDER BY visitors DESC, path
	LIMIT 10
	SETTINGS do_not_merge_across_partitions_select_final = 1`,
		strings.Join(mcols, ", "), strings.Join(conds, " OR "), funnelVisitFilterCH(filterWhere, funnelExitWindowCH)+funnelVisitFilterCH(visitsWhere, funnelExitWindowCH)+conditionsWhere,
		cur, next, funnelScanLookaheadCH)
	return q, params
}

// FunnelBreakdownCHDimExpr is the ClickHouse expression for a breakdown dimension: the same raw
// column GetFunnelBreakdown reads (dimensionToColumn — the mirror carries every one under the same
// name), or the channel classification (chChannelCaseExpr, ChannelCaseExpr's twin). ok is false
// for a dimension the Postgres query would reject too.
func FunnelBreakdownCHDimExpr(dimension string) (string, bool) {
	if dimension == "channel" {
		return "(" + chChannelCaseExpr("referrer", "utm_medium") + ")", true
	}
	col, ok := dimensionToColumn[dimension]
	return col, ok
}

// FunnelBreakdownCHSQL is GetFunnelBreakdown's statement for the ClickHouse mirror. Same rules:
// each entering session is attributed to the dimension value of its step-1 entry event (the
// chain's i1 — the earliest step-1 match, the summary's own entry), entries in [day_start,
// day_end) with later steps up to 26 h past it (callers pass day_end = to + 1 µs, as for the
// whole-range stats); visitors are the sessions whose chain (funnelChainCH, the summary's own
// definition) reaches the target step; every value is a row, whatever its entrant count (the
// n >= 5 floor went on 21-10-2026, D8); ordered visitors DESC, entrants DESC, value, top 20. Grouped by the RAW value and only then labelled '(unknown)' for NULL, as Postgres
// groups `s1.dim_value` and coalesces in the SELECT. filterWhere and conditionsWhere as FunnelDayCHSQL
// takes them.
//
// Named parameters: {site_id:UUID}, {day_start:DateTime64(6)}, {day_end:DateTime64(6)}, the step
// parameters, and whatever filterWhere and conditionsWhere bind.
func FunnelBreakdownCHSQL(steps []FunnelStep, targetStep int, dimExpr, filterWhere, visitsWhere, conditionsWhere string) (string, map[string]any) {
	params := map[string]any{}
	n := len(steps)
	conds := make([]string, n)
	var mcols []string
	tupleCols := []string{"timestamp", "dim"}
	for i, s := range steps {
		conds[i] = FunnelStepCHCondition(s, i+1, params)
		mcols = append(mcols, fmt.Sprintf("ifNull(%s, 0) AS m%d", conds[i], i+1))
		tupleCols = append(tupleCols, fmt.Sprintf("m%d", i+1))
	}
	q := fmt.Sprintf(`WITH ev AS (
		SELECT session_id, timestamp, toNullable(toString(%[1]s)) AS dim, %[2]s
		FROM pulse.events FINAL
		WHERE site_id = {site_id:UUID} AND _deleted = 0 AND excluded = false`+MarkedRowsExcludedCH("")+HeldSessionsExcludedCH("", HoldsScopeSite)+`
			AND timestamp >= {day_start:DateTime64(6)} AND timestamp < {day_end:DateTime64(6)} + INTERVAL %[3]s
			AND (%[4]s)%[5]s
	),
	s AS (
		SELECT session_id, arraySort(x -> x.1, groupArray(tuple(%[6]s))) AS e
		FROM ev GROUP BY session_id
	),
	c AS (
		SELECT %[7]s, e[greatest(i1, 1)].2 AS entry_dim
		FROM s
	),
	per_dim AS (
		SELECT entry_dim, countIf(i%[8]d > 0) AS v, count() AS en
		FROM c WHERE i1 > 0
		GROUP BY entry_dim
	)
	SELECT coalesce(entry_dim, '(unknown)') AS dim_value, toInt64(v) AS visitors, toInt64(en) AS entrants,
		v / en * 100. AS conversion
	FROM per_dim
	ORDER BY visitors DESC, entrants DESC, dim_value ASC
	LIMIT 20
	SETTINGS do_not_merge_across_partitions_select_final = 1`,
		dimExpr, strings.Join(mcols, ", "), funnelScanLookaheadCH, strings.Join(conds, " OR "),
		funnelVisitFilterCH(filterWhere, funnelDayWindowCH)+funnelVisitFilterCH(visitsWhere, funnelDayWindowCH)+conditionsWhere,
		strings.Join(tupleCols, ", "), strings.Join(funnelChainCH(n, 2), ",\n\t\t\t"), targetStep)
	return q, params
}

// FunnelTrendsCHSQL is GetFunnelTrends' raw statement (the filtered / sub-day path) for the
// ClickHouse mirror: per site-local DATE of each session's step-1 entry, the sessions that
// entered and the sessions whose chain (funnelChainCH) reached the last step. Entries in
// [day_start, day_end) (callers pass day_end = to + 1 µs), later steps up to 26 h past it — the
// whole-range stats' own window. The entry date is toDate(toTimeZone(t1, {tz})), Postgres's
// (step_time AT TIME ZONE tz)::date; a query parameter is a constant to ClickHouse, which is all
// toTimeZone needs (only a window PARTITION BY list rejects one, build_sql.go's own note).
// filterWhere and conditionsWhere as FunnelDayCHSQL takes them.
//
// Named parameters: {site_id:UUID}, {day_start:DateTime64(6)}, {day_end:DateTime64(6)},
// {tz:String}, the step parameters, and whatever filterWhere and conditionsWhere bind.
func FunnelTrendsCHSQL(steps []FunnelStep, filterWhere, visitsWhere, conditionsWhere string) (string, map[string]any) {
	params := map[string]any{}
	n := len(steps)
	conds := make([]string, n)
	var mcols []string
	tupleCols := []string{"timestamp"}
	for i, s := range steps {
		conds[i] = FunnelStepCHCondition(s, i+1, params)
		mcols = append(mcols, fmt.Sprintf("ifNull(%s, 0) AS m%d", conds[i], i+1))
		tupleCols = append(tupleCols, fmt.Sprintf("m%d", i+1))
	}
	q := fmt.Sprintf(`WITH ev AS (
		SELECT session_id, timestamp, %[1]s
		FROM pulse.events FINAL
		WHERE site_id = {site_id:UUID} AND _deleted = 0 AND excluded = false`+MarkedRowsExcludedCH("")+HeldSessionsExcludedCH("", HoldsScopeSite)+`
			AND timestamp >= {day_start:DateTime64(6)} AND timestamp < {day_end:DateTime64(6)} + INTERVAL %[2]s
			AND (%[3]s)%[4]s
	),
	s AS (
		SELECT session_id, arraySort(x -> x.1, groupArray(tuple(%[5]s))) AS e
		FROM ev GROUP BY session_id
	),
	c AS (
		SELECT %[6]s
		FROM s
	)
	SELECT toString(toDate(toTimeZone(t1, {tz:String}))) AS day, toInt64(count()) AS entered, toInt64(countIf(i%[7]d > 0)) AS completed
	FROM c WHERE i1 > 0
	GROUP BY day ORDER BY day
	SETTINGS do_not_merge_across_partitions_select_final = 1`,
		strings.Join(mcols, ", "), funnelScanLookaheadCH, strings.Join(conds, " OR "),
		funnelVisitFilterCH(filterWhere, funnelDayWindowCH)+funnelVisitFilterCH(visitsWhere, funnelDayWindowCH)+conditionsWhere,
		strings.Join(tupleCols, ", "), strings.Join(funnelChainCH(n, 1), ",\n\t\t\t"), n)
	return q, params
}
