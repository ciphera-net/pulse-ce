package chjourneys

import (
	"fmt"
	"strconv"
	"strings"
)

// ─── The Journeys reads on ClickHouse (run by internal/analytics/chdash, journeys_read.go) ─────
//
// Each one was a Postgres reader in internal/database over session_flows / path_transitions,
// translated question for question; since those tables were retired (11-10-2026, the Journeys
// doc's §13) these are the only implementation:
//
//   - the entry points            → EntryPointsSQL          (journey_flows)
//   - the data window's floor     → FirstDaySQL             (journey_days)
//   - the Sankey (/journeys/flow) → FlowColumnsSQL + FlowLinksSQL (below: journey_transitions, or
//     journey_flows' page_sequence with an entry page or a filter)
//
// The unbounded Sankey readers (TransitionsSQL / FilteredTransitionsSQL) were deleted with GET
// /journeys/transitions (the Journeys doc's §12.10).
//
// A read is TWO statements: PinnedDaysSQL resolves each day of the range to its live generation
// once, then the data statement reads exactly those (day, generation) pairs ({days} and
// {generations}, zipped). One statement with the pointer as a subquery would leave the pointer's
// snapshot and the data table's snapshot to be taken at two moments ClickHouse does not order, so a
// write landing between them could pair a new pointer with a data snapshot that predates its rows
// (day-state's merge.go records the same gap and closes it the same way). The pinned pairs also
// survive GCSuperseded: it deletes a superseded generation only once its successor has been live
// for GCSupersededGrace.
//
// 🔑 Ties. Every tie is broken by path in byte order (the plain String column), so the order of
// equal counts — and, for the entry points' LIMIT 50, the MEMBERS at the cut-off — is fixed. The
// retired Postgres readers broke ties the same way (COLLATE "C") from PUL-17 on; before it they
// broke none, which left both to the plan.
//
// Dates. Every bound is a calendar date ('YYYY-MM-DD'): a range's start and end are the site-local
// calendar dates of startDate and endDate, the dates the retired Postgres readers compared against
// (lib/pq sent a time.Time as text in its own location and Postgres cast it to DATE). chdash
// formats them that way (dayParam).

// PinnedDaysSQL is the per-day pointer: the live, non-tombstoned generation of each day in range.
// FINAL collapses a day's competing pointer rows to the highest version (a replaced day); the
// `deleted = 0` filter runs after it (a non-key column is not moved before FINAL: 25.8's
// optimize_move_to_prewhere_if_final is off), so a tombstone hides its day rather than
// resurrecting the row it superseded.
const PinnedDaysSQL = `
	SELECT toString(day), generation
	FROM journey_days FINAL
	WHERE site_id = {site_id:UUID} AND day >= {start_day:Date} AND day <= {end_day:Date} AND deleted = 0
	ORDER BY day`

// pinnedPairs is the data statements' restriction to the pinned (day, generation) pairs. The
// range predicate is repeated in front of it on purpose: it is what the primary key prunes on.
const pinnedPairs = `(%[1]s, generation) IN (SELECT arrayJoin(arrayZip({days:Array(Date)}, {generations:Array(UInt64)})))`

// EntryPathWhere narrows the filtered flow statements to sessions that entered on {entry_path}.
const EntryPathWhere = `
	  AND entry_path = {entry_path:String}`

// EntryPointsSQL is the entry points: the 50 most common entry paths of the range's sessions
// matching the journeys dimension filters, ties by path.
func EntryPointsSQL(filterWhere string) string {
	return `
	SELECT entry_path, toInt64(count()) AS sessions
	FROM journey_flows
	WHERE site_id = {site_id:UUID} AND flow_date >= {start_day:Date} AND flow_date <= {end_day:Date}
	  AND (flow_date, generation) IN (SELECT arrayJoin(arrayZip({days:Array(Date)}, {generations:Array(UInt64)})))` +
		filterWhere + `
	GROUP BY entry_path
	ORDER BY sessions DESC, entry_path
	LIMIT 50`
}

// FirstDaySQL is the Journeys data window's floor (database.GetSiteDataWindows): the first day
// whose CURRENT pointer (FINAL) names at least one session — the first day holding a flow row (the
// retired Postgres floor was min(flow_date) over session_flows). NULL when there is none. `sessions >
// 0` also excludes tombstones: every tombstone (a day replaced by nothing, a reset) is written with
// zero sessions (Store.WriteDayRows, Store.ResetSite).
const FirstDaySQL = `
	SELECT toString(minOrNull(day))
	FROM journey_days FINAL
	WHERE site_id = {site_id:UUID} AND sessions > 0`

// ─── /journeys/flow (§12.9 of the Journeys doc): the Sankey bounded to the top K pages per column ─
//
// database/journeys_flow.go's header has the shape and the reasons; these are its two statements on
// ClickHouse, run after PinnedDaysSQL like every read above, over journey_transitions when nothing
// narrows the chart and over journey_flows' page_sequence when an entry page or a filter does —
// the split, and the hops, the deleted /journeys/transitions readers had. Neither statement builds
// the (step, from, to) table those readers built (2.2 M keys for the largest site's month, §6.1):
// the first groups by (column, path), the second by (hop, rank, rank).
//
// Measured on production's engine, read only, on a generated month at the largest site's measured
// shape (2.19 M depth-4 keys; §12.9): columns 1.3–3.6 s at 232–304 MiB, links 1.9–2.7 s at 12–18
// MiB, against 5.8 s, 748 MiB (spilling) and 2.19 M result rows for the deleted TransitionsSQL on
// the same rows.

// flowColumnsFromTransitions is step 1's (column, path, sessions) over journey_transitions: a hop-0
// row is counted in column 0 (its from_path) AND column 1 (its to_path), a hop-h row in column h+1.
const flowColumnsFromTransitions = `
		SELECT col, if(col = 0, from_path, to_path) AS path, toInt64(sum(session_count)) AS sessions
		FROM journey_transitions
		ARRAY JOIN if(step_index = 0, [0, 1], [step_index + 1]) AS col
		WHERE site_id = {site_id:UUID} AND transition_date >= {start_day:Date} AND transition_date <= {end_day:Date}
		  AND (transition_date, generation) IN (SELECT arrayJoin(arrayZip({days:Array(Date)}, {generations:Array(UInt64)})))
		  AND step_index < {hops:UInt32}
		GROUP BY col, path`

// flowColumnsFromFlows is the same over journey_flows: column c is page c+1 (1-based i = c+1) of a
// session with at least one transition, for c ≤ D−1 — the hops FlowLinksSQL reads (i < length,
// i ≤ hops) read column-wise: page i is a to_path of hop i−2 for i ≥ 2, page 1 the from_path of
// hop 0, and a one-page session has no hop at all.
func flowColumnsFromFlows(entryWhere, filterWhere string) string {
	return `
		SELECT toUInt32(i - 1) AS col, page_sequence[i] AS path, toInt64(count()) AS sessions
		FROM journey_flows
		ARRAY JOIN arrayEnumerate(page_sequence) AS i
		WHERE site_id = {site_id:UUID} AND flow_date >= {start_day:Date} AND flow_date <= {end_day:Date}
		  AND (flow_date, generation) IN (SELECT arrayJoin(arrayZip({days:Array(Date)}, {generations:Array(UInt64)})))` +
		entryWhere + filterWhere + `
		  AND length(page_sequence) >= 2 AND i <= {cols:UInt32}
		GROUP BY col, path`
}

// FlowColumnsSQL is step 1: per column, the exact session total and distinct page count over EVERY
// page (before any cut), and the top K as two parallel arrays in rank order. groupArraySorted(K)
// over (−sessions, path) keeps the K smallest tuples — sessions DESC, then path in byte order (a
// String compares by bytes) — in one aggregation: the same rows as `ORDER BY col, sessions DESC,
// path LIMIT K BY col` over the grouped pages (verified byte-identical on the generated month) with
// no window over, and no sort of, the ~1 M grouped pages, which measured 10–15% more CPU. K is the
// Go constant, written into the statement because an aggregate function's parameter must be a
// literal. filtered selects journey_flows (with entryWhere / filterWhere) over journey_transitions.
func FlowColumnsSQL(filtered bool, entryWhere, filterWhere string, k int) string {
	inner := flowColumnsFromTransitions
	if filtered {
		inner = flowColumnsFromFlows(entryWhere, filterWhere)
	}
	return `
	SELECT toInt64(col), col_sessions, col_pages, arrayMap(x -> x.2, top), arrayMap(x -> -x.1, top)
	FROM
	(
		SELECT col, toInt64(sum(sessions)) AS col_sessions, toInt64(count()) AS col_pages,
		       groupArraySorted(` + strconv.Itoa(k) + `)((-sessions, path)) AS top
		FROM (` + inner + `
		)
		GROUP BY col
	)
	ORDER BY col`
}

// FlowLinksSQL is step 2: every drawn hop (hops = D−1) grouped by the rank of its from-page in
// column hop's top and of its to-page in column hop+1's top, −1 outside — (other)→(other)
// included, so a hop's links sum to its sessions. The tops arrive as one constant parameter per
// column, {c0} … {c<D−1>}, and each hop's lookup is a multiIf branch over them.
//
// 🔴 Not `indexOf({tops:Array(Array(String))}[hop + 1], from_path)`, the obvious form: the array
// element there depends on the row, so ClickHouse materialises a 50-path array FOR EVERY ROW —
// measured 17.5 s and 694 MiB for the generated month's depth-4 links, against ~1–2 s and 15 MiB
// with constant arrays. Of the constant forms, transform (a hash lookup built once) measured 40%
// less CPU on production than indexOf (a linear scan of 50 strings per row): 1.8 s vs 3.0 s CPU at
// depth 4, 2.4 s vs 3.8 s at depth 6, identical results.
func FlowLinksSQL(filtered bool, entryWhere, filterWhere string, cols int) string {
	hops := cols - 1
	if !filtered {
		return `
	SELECT toInt64(step_index) AS hop, ` + flowRankExpr("step_index", "from_path", 0, hops) + ` AS from_idx,
	       ` + flowRankExpr("step_index", "to_path", 1, hops) + ` AS to_idx, toInt64(sum(session_count)) AS sessions
	FROM journey_transitions
	WHERE site_id = {site_id:UUID} AND transition_date >= {start_day:Date} AND transition_date <= {end_day:Date}
	  AND (transition_date, generation) IN (SELECT arrayJoin(arrayZip({days:Array(Date)}, {generations:Array(UInt64)})))
	  AND step_index < {hops:UInt32}
	GROUP BY hop, from_idx, to_idx
	ORDER BY hop, sessions DESC, from_idx, to_idx`
	}
	return `
	SELECT toInt64(i - 1) AS hop, ` + flowRankExpr("i - 1", "page_sequence[i]", 0, hops) + ` AS from_idx,
	       ` + flowRankExpr("i - 1", "page_sequence[i + 1]", 1, hops) + ` AS to_idx, toInt64(count()) AS sessions
	FROM journey_flows
	ARRAY JOIN arrayEnumerate(page_sequence) AS i
	WHERE site_id = {site_id:UUID} AND flow_date >= {start_day:Date} AND flow_date <= {end_day:Date}
	  AND (flow_date, generation) IN (SELECT arrayJoin(arrayZip({days:Array(Date)}, {generations:Array(UInt64)})))` +
		entryWhere + filterWhere + `
	  AND i < length(page_sequence) AND i <= {hops:UInt32}
	GROUP BY hop, from_idx, to_idx
	ORDER BY hop, sessions DESC, from_idx, to_idx`
}

// FlowEntryOnlySQL is step 3: the visits that saw ONE page only (no column holds them, as a journey
// has two pages or more), grouped by the rank of that page in column 0's top, −1 outside it — so the
// Journeys page can draw who left after the first page (database.JourneyFlow.EntryOnly). Always over
// journey_flows, which holds every session of a day (the producer writes one-page sessions too:
// database/journeys_day.go flushSession), with the same pinned days, entry page and filters as the
// columns. Column 0's top arrives as {c0}, the links statement's own parameter. At most 51 rows.
// ranked is false when column 0 has no top (no visit went past its first page): every one-page visit
// is then outside it, and the statement names no {c0} (a lookup over an empty array is not asked for).
func FlowEntryOnlySQL(entryWhere, filterWhere string, ranked bool) string {
	idx := "toInt64(-1)"
	if ranked {
		idx = flowRankExpr("0", "entry_path", 0, 1)
	}
	return `
	SELECT ` + idx + ` AS idx, toInt64(count()) AS sessions
	FROM journey_flows
	WHERE site_id = {site_id:UUID} AND flow_date >= {start_day:Date} AND flow_date <= {end_day:Date}
	  AND (flow_date, generation) IN (SELECT arrayJoin(arrayZip({days:Array(Date)}, {generations:Array(UInt64)})))` +
		entryWhere + filterWhere + `
	  AND length(page_sequence) = 1
	GROUP BY idx
	ORDER BY idx`
}

// FlowTopParam names the parameter carrying column c's top — FlowLinksSQL's {c<c>:Array(String)}.
func FlowTopParam(c int) string { return "c" + strconv.Itoa(c) }

// flowRankExpr is the rank of value in column (hop + offset)'s top, −1 when absent: transform over
// that column's constant array and [0 … n−1], one multiIf branch per hop.
func flowRankExpr(hopExpr, value string, offset, hops int) string {
	rank := func(h int) string {
		p := "{" + FlowTopParam(h+offset) + ":Array(String)}"
		return "transform(" + value + ", " + p + ", range(toInt64(length(" + p + "))), toInt64(-1))"
	}
	if hops == 1 {
		return rank(0)
	}
	var b strings.Builder
	b.WriteString("multiIf(")
	for h := 0; h < hops-1; h++ {
		fmt.Fprintf(&b, "%s = %d, %s, ", hopExpr, h, rank(h))
	}
	b.WriteString(rank(hops - 1))
	b.WriteString(")")
	return b.String()
}
