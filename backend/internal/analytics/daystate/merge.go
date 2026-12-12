package daystate

import "fmt"

// ─── Merge-side SQL, per card group (§4.1 "Read path", step 3) ───────────────────────────────
//
// Every function here is a COMPLETE statement a read path can run on its own, over a {site_id}
// and a {days} list a caller has already decided are eligible (C1-C3, §2.1 — eligibility is the
// read lane's job, not this package's; these statements trust the days they are given). Each
// reads BOTH tiers (schema.sql's settled/settling twins) via tierUnion, because an ordinary
// multi-day range spans both — e.g. "last 7 days" is six settled days and one settling (today).
// A given (site, day) physically exists in exactly ONE tier at a time, so the UNION ALL below
// never double-counts.
//
// Every statement joins the data table to the CALLER-PINNED generation per day
// (pinnedGenerations) on (day, generation) — never trusts ReplacingMergeTree FINAL on the data
// tables themselves to mean "current", because (as tables.go's own doc comment explains) those
// tables carry multiple generations' rows side by side on purpose, and the caller's own pinned
// (day, generation) pairs are the only atomic pointer to which one is live for THIS request. See
// pinnedGenerations' own doc comment for why this is a caller-supplied array pair, not a fresh
// per-statement `ds_meta FINAL` read.
//
// Named-parameter contract shared by every function below: {site_id:UUID}, {days:Array(Date)},
// {generations:Array(UInt64)} (same length and order as {days} — element i is day i's pinned
// generation). Ranked card groups additionally take {limit_n:UInt32} (pages/entry/exit/campaigns)
// or {goals_limit:UInt32} (goals); the three HIDE-eligible dimensions take {hide_unknown:UInt8}
// exactly like the live engine's own cards.

func init() {
	registerFingerprint(func() string { return MergeHeadlineSQL() })
	registerFingerprint(func() string { return MergeSeriesDaySQL() })
	registerFingerprint(func() string { return MergeSeriesHourSQL() })
	registerFingerprint(func() string { return MergeCampaignsSQL() })
	registerFingerprint(func() string { return MergeGoalsSQL() })
	for _, d := range []string{"referrer", "channel", "country", "city", "region", "language",
		"timezone", "browser", "os", "device", "screen_resolution", "language_group"} {
		dd := d
		registerFingerprint(func() string { return MergeDimSQL(dd, false) })
	}
	for _, kind := range []string{"page", "entry", "exit"} {
		k := kind
		registerFingerprint(func() string { return MergePathSQL(k) })
	}
	registerFingerprint(func() string { return MergePagesTableSQL() })
}

// pinnedGenerations resolves (day, generation) from the two arrays the CALLER pinned ONCE,
// before any merge statement ran — never re-resolved here, and never a fresh `ds_meta FINAL`
// read. {days:Array(Date)}/{generations:Array(UInt64)} are the SAME length, same order, zipped
// element-wise by ARRAY JOIN (verified against 25.8.33.6: ARRAY JOINing two same-length arrays
// pairs them positionally, not a cross product).
//
// This replaces what every merge statement used to do on its own — a per-statement
// `SELECT ... FROM ds_meta FINAL` (formerly named metaUnion) — specifically to close a
// generation-atomicity gap (PULSE-260 review): the read path issues
// roughly a dozen separate ClickHouse round trips per request (headline, series, each of 12
// dims, 3 path kinds, campaigns, goals), and every one independently re-resolving "current via
// ds_meta FINAL" let a concurrent builder write — the background sweep's ordinary refresh, or
// any CDC-driven mutation landing mid-request — advance one requested day's generation BETWEEN
// two of those round trips. The response would then silently mix two generations of the SAME
// day across different card groups (e.g. headline pageviews from generation N+1 while the
// country breakdown is still N) — numbers that visibly disagree with each other, exactly the
// defect class this design exists to eliminate. The caller (chdash.GetDashboardDaystate) already
// has every requested day's generation in hand before the first merge query ever runs — from
// DayStateMeta for a day already eligible, or from the on-demand build's own BuildChunkResult —
// so binding it here needs no extra ClickHouse read at all, and is CHEAPER than the FINAL scan
// it replaces.
func pinnedGenerations() string {
	return `(
		SELECT day, generation FROM (
			SELECT {days:Array(Date)} AS d, {generations:Array(UInt64)} AS g
		) ARRAY JOIN d AS day, g AS generation
	)`
}

// tierUnion reads `cols` from both physical copies of a logical table, filtered to the requested
// site/days AND to each day's pinned generation — the data-table twin of pinnedGenerations.
//
// 🔴 The `(day, generation) IN` predicate is load-bearing for cost, not for correctness (the
// caller's INNER JOIN on the same pairs still decides which rows count). Every data table keeps
// every generation side by side (generation is part of the sorting key, so merges never collapse
// them), and a viewed site's open day gains one generation every ~33 s. Without the predicate the
// scan read and deserialised every generation's uniqExact states before the join discarded them:
// measured on production 05-10-2026 for one site's 30 days (654 generations of the open day),
// 1,692 ms / 1.31 GiB per ds_total merge; with it, 55 ms / 26 MiB, same answer (PULSE-296).
func tierUnion(logical, cols string) string {
	return fmt.Sprintf(`(
		SELECT %[2]s FROM %[1]s WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}
			AND (day, generation) IN %[4]s
		UNION ALL
		SELECT %[2]s FROM %[3]s WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}
			AND (day, generation) IN %[4]s
	)`, TableName(logical, Settled), cols, TableName(logical, Settling), pinnedGenerations())
}

const totalCols = `site_id, day, generation, pageviews, visits, bounce_visits, duration_sum, duration_measured_visits,
	scroll_depth_sum, scroll_depth_measured_visits, visible_duration_sum, visible_duration_measured_visits,
	scroll_25, scroll_50, scroll_75, scroll_100, scroll_sessions, visitors`

// currentTotalCTE is the `cur` CTE every ds_total-backed merge (headline, series_day) shares:
// the current-generation rows of ds_total/ds_total_settling for the requested days.
func currentTotalCTE() string {
	return fmt.Sprintf(`cur AS (
		SELECT t.* FROM %s t
		INNER JOIN %s m ON m.day = t.day AND m.generation = t.generation
	)`, tierUnion("ds_total", totalCols), pinnedGenerations())
}

// MergeHeadlineSQL sums every day's additive headline/scroll columns and unions the visitor
// sets, producing exactly ONE row — h_out's shape, computed from Σ instead of a raw scan.
//
// 🔴 Two tiers (`sums` then the outer SELECT), not one flat aggregate list — the same
// same-name-alias hazard today_single_pass_ch_sql.go's own doc comment names for `vsession_id`
// (ClickHouse resolves a bare identifier against an EARLIER alias in the SAME select list):
// `sum(bounce_visits) AS bounce_visits` followed, in the SAME list, by
// `sum(bounce_visits)` again (inside bounce_rate's own expression) resolves the SECOND
// reference against the FIRST's alias, nesting one aggregate inside another
// (`ILLEGAL_AGGREGATION`, measured directly against 25.8.33.6). Aliasing every raw sum to a
// name that does NOT shadow its own source column in `sums`, then computing every ratio in a
// separate outer SELECT over that CTE, sidesteps it entirely.
func MergeHeadlineSQL() string {
	sums := `sums AS (
		SELECT
			coalesce(sum(pageviews), 0) AS pv,
			uniqExactMerge(visitors) AS visitors,
			sum(bounce_visits) AS bv,
			sum(visits) AS vs,
			sum(duration_sum) AS dur_sum,
			sum(duration_measured_visits) AS dur_n,
			sum(scroll_depth_sum) AS sd_sum,
			sum(scroll_depth_measured_visits) AS sd_n,
			sum(visible_duration_sum) AS vd_sum,
			sum(visible_duration_measured_visits) AS vd_n,
			sum(scroll_25) AS scroll_25, sum(scroll_50) AS scroll_50, sum(scroll_75) AS scroll_75,
			sum(scroll_100) AS scroll_100, sum(scroll_sessions) AS scroll_sessions
		FROM cur
	)`
	return fmt.Sprintf(`WITH %s,
			%s
		SELECT
			pv AS pageviews, visitors,
			bv AS bounce_visits, vs AS visits,
			toFloat64(bv) / nullIf(toFloat64(vs), 0) * 100 AS bounce_rate,
			dur_sum / nullIf(toFloat64(dur_n), 0) AS avg_duration,
			dur_n AS duration_measured_visits,
			sd_sum / nullIf(toFloat64(sd_n), 0) AS avg_scroll_depth,
			vd_sum / nullIf(toFloat64(vd_n), 0) AS avg_visible_duration,
			scroll_25, scroll_50, scroll_75, scroll_100, scroll_sessions
		FROM sums`, currentTotalCTE(), sums)
}

// MergeSeriesDaySQL: one row PER DAY, read (never merged — each day's ds_total row already is
// that day's whole answer), with the SAME "visitors = 0 implies visits/ratios NULL" rule the
// live engine's series_day card applies, computed here from the day's own sums.
func MergeSeriesDaySQL() string {
	agg := `agg AS (
		SELECT day,
			sum(pageviews) AS pageviews,
			sum(visits) AS visits,
			sum(bounce_visits) AS bounce_visits,
			sum(duration_sum) AS duration_sum,
			sum(duration_measured_visits) AS duration_measured_visits,
			sum(scroll_depth_sum) AS scroll_depth_sum,
			sum(scroll_depth_measured_visits) AS scroll_depth_measured_visits,
			sum(visible_duration_sum) AS visible_duration_sum,
			sum(visible_duration_measured_visits) AS visible_duration_measured_visits,
			uniqExactMerge(visitors) AS visitors
		FROM cur
		GROUP BY day
	)`
	return fmt.Sprintf(`WITH %s,
			%s
		SELECT day, pageviews, visitors,
			CASE WHEN visitors > 0 THEN toInt64(visits) ELSE NULL END AS visits,
			CASE WHEN visitors > 0
				THEN toFloat64(bounce_visits) / nullIf(toFloat64(visits), 0) * 100 END AS bounce_rate,
			CASE WHEN visitors > 0
				THEN duration_sum / nullIf(toFloat64(duration_measured_visits), 0) END AS avg_duration,
			CASE WHEN visitors > 0
				THEN scroll_depth_sum / nullIf(toFloat64(scroll_depth_measured_visits), 0) END AS avg_scroll_depth,
			CASE WHEN visitors > 0
				THEN visible_duration_sum / nullIf(toFloat64(visible_duration_measured_visits), 0) END AS avg_visible_duration
		FROM agg
		ORDER BY day`, currentTotalCTE(), agg)
}

// mergeSeriesBucketSQL is MergeSeriesWeekSQL/MergeSeriesMonthSQL's shared shape: one row PER
// BUCKET (week or month), merged ACROSS every pinned day the bucket covers — unlike
// MergeSeriesDaySQL (one row per day, each day's ds_total row already IS that day's whole
// answer), a week/month bucket spans several days' own uniqExact STATES and must
// uniqExactMerge them together rather than summing each day's already-finalized integer
// (handover 35 §1.5: "visitors are NOT additive across days"). bucketExpr is the ClickHouse
// expression bucketing `day` ("toStartOfWeek(day, 1)" — mode 1 is Monday-anchored, matching
// Postgres's DATE_TRUNC('week', ...) ISO default; "toStartOfMonth(day)").
//
// A bucket's date is its own start, computed from the pinned days themselves — so a bucket whose
// first/last day falls outside [start, end] never appears with days it was not asked about: the
// caller only ever pins days actually in range (pinDaystateDays), so a bucket's own sum is
// exactly the subset of its calendar week/month the request asked for (a "partial" edge bucket,
// the same shape the raw Postgres branch's own bucket_series produces by clipping the DATA, not
// the bucket's label). The reader (chdash.mergeSeriesWeekMonth) zero-fills any bucket this
// statement has no row for at all — MergeSeriesDaySQL's own doc comment on why a day with
// genuinely zero events is simply ABSENT, never present with zeros, applies identically here one
// level up.
func mergeSeriesBucketSQL(bucketExpr string) string {
	agg := fmt.Sprintf(`agg AS (
		SELECT %s AS bucket,
			sum(pageviews) AS pageviews,
			sum(visits) AS visits,
			sum(bounce_visits) AS bounce_visits,
			sum(duration_sum) AS duration_sum,
			sum(duration_measured_visits) AS duration_measured_visits,
			sum(scroll_depth_sum) AS scroll_depth_sum,
			sum(scroll_depth_measured_visits) AS scroll_depth_measured_visits,
			sum(visible_duration_sum) AS visible_duration_sum,
			sum(visible_duration_measured_visits) AS visible_duration_measured_visits,
			uniqExactMerge(visitors) AS visitors
		FROM cur
		GROUP BY bucket
	)`, bucketExpr)
	return fmt.Sprintf(`WITH %s,
			%s
		SELECT bucket, pageviews, visitors,
			CASE WHEN visitors > 0 THEN toInt64(visits) ELSE NULL END AS visits,
			CASE WHEN visitors > 0
				THEN toFloat64(bounce_visits) / nullIf(toFloat64(visits), 0) * 100 END AS bounce_rate,
			CASE WHEN visitors > 0
				THEN duration_sum / nullIf(toFloat64(duration_measured_visits), 0) END AS avg_duration,
			CASE WHEN visitors > 0
				THEN scroll_depth_sum / nullIf(toFloat64(scroll_depth_measured_visits), 0) END AS avg_scroll_depth,
			CASE WHEN visitors > 0
				THEN visible_duration_sum / nullIf(toFloat64(visible_duration_measured_visits), 0) END AS avg_visible_duration
		FROM agg
		ORDER BY bucket`, currentTotalCTE(), agg)
}

// MergeSeriesWeekSQL and MergeSeriesMonthSQL are deliberately NOT registered in DefHash, like
// MergeAllDimsSQL: they are read-only merges over columns the schema (hashed in full) already
// defines, and registering a template changes DefHash, which makes every built day of every site
// ineligible (def_hash_mismatch) until the builder has rebuilt them all.
// TestReadOnlyMergeTemplatesStayOutOfDefHash pins this.

// MergeSeriesWeekSQL: one row per ISO (Monday-anchored) week bucket.
func MergeSeriesWeekSQL() string { return mergeSeriesBucketSQL("toStartOfWeek(day, 1)") }

// MergeSeriesMonthSQL: one row per calendar month bucket.
func MergeSeriesMonthSQL() string { return mergeSeriesBucketSQL("toStartOfMonth(day)") }

const bucketCols = `site_id, day, generation, hour, pageviews, visitors, visits, bounce_rate, avg_duration, avg_scroll_depth, avg_visible_duration`

// MergeSeriesHourSQL: hour-series rows in range. Every row is already finished (ds_bucket's own
// doc comment) — this is a plain read, sorted, never a merge.
func MergeSeriesHourSQL() string {
	return fmt.Sprintf(`WITH cur AS (
			SELECT b.* FROM %s b
			INNER JOIN %s m ON m.day = b.day AND m.generation = b.generation
		)
		SELECT hour, pageviews, visitors, visits, bounce_rate, avg_duration, avg_scroll_depth, avg_visible_duration
		FROM cur ORDER BY hour`, tierUnion("ds_bucket", bucketCols), pinnedGenerations())
}

const dimCols = `site_id, day, generation, dim, value, parent, pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, visitors`

// MergeDimSQL merges one standard dimension's per-(value, parent) state across the requested
// days — ds_dim's row per (site, day, dim, value, parent), summed additively and
// uniqExactMerge'd for visitors, ranked `visitors DESC, pageviews DESC`
// (database.DaystateDimOrderBy) exactly like the live engine's own dimension cards. hideUnknown
// mirrors d.Hide's three dimensions (country/city/region) — the caller passes false for every
// other dimension (the WHERE clause is inert then, since {hide_unknown:UInt8} binds 0).
//
// 🔴 The parent half of the clause is gated on dimKey, not applied unconditionally — a real bug
// this had until PULSE-260's read-path lane exercised hide_unknown=1 for real (nothing in this
// package's own equivalence suite ever bound hide_unknown to anything but 0, so it went
// undetected here). `country` has NO parent column (build_sql.go's dsDimParentExpr:
// ParentCol=="" -> parent is stored as the LITERAL empty string, never NULL or the text
// "Unknown") — so the old unconditional parent clause was true for every OTHER dim's rows but
// FALSE for every country row (its own parent, the empty string, is literally the second value
// that clause excluded), silently zeroing the entire country card whenever a site's
// HideUnknownLocations is on.
// city/region genuinely have a parent (the country) and must still keep refusing an
// Unknown/blank one — today_single_pass_ch_sql.go's own `if d.parentCol != ""` branch already
// draws this same distinction structurally; this mirrors it by name since MergeDimSQL is not
// handed a DaystateDim to introspect.
//
// 🔴 EXACT THRESHOLD PRUNING (PULSE-293, measured 05-10-2026: the busiest site's referrer merge
// hit the per-user memory cap at 4-way fan-out, up to 1.14 GiB for ONE dimension — merging
// `uniqExactMerge` over EVERY (value, parent) state in range although the card only ever returns
// the caller's own top-N). This statement is now a THREE-phase read, the exact-threshold form of
// MergePathSQL's own two-phase candidate selection above, generalised from an additive ranking
// column (pageviews/visits) to the exact-merged, non-additive `visitors` every standard dimension
// actually ranks by:
//
//  1. `cheap` sums pageviews (and the other additive columns) per (value, parent) — no
//     uniqExactMerge at all, so this pass is cheap regardless of how many distinct values exist.
//  2. `topk` takes the {dim_limit:UInt32} values with the largest pageviews (K = the caller's own
//     display limit for this card — in.Limit or in.CountryLimit, the SAME number truncateDimRows
//     already cuts to on the Go side); `thresh` merges EXACT visitors for just those K values and
//     takes their minimum, V_N.
//  3. The final SELECT merges exact visitors (and every other output column) for every value
//     whose pageviews >= V_N — an EXACT superset of the true top-{dim_limit} by visitors, never an
//     approximation: a per-row invariant of ds_dim's own derivation is `visitors <= pageviews`
//     (every visitor counted for a value contributed at least one of that value's pageviews), so
//     any value with pageviews < V_N has visitors < V_N too and cannot outrank the K-th candidate.
//     Proof V_N never exceeds the TRUE K-th-largest visitors value v*_K (so the superset can only
//     ever be too generous, never too small): suppose V_N > v*_K. Then every one of the K values
//     in `topk` has visitors > v*_K — but at most K-1 values in total can have visitors strictly
//     greater than the K-th largest value, by definition of "K-th largest" (sort every value's
//     visitors descending; the first K-1 positions are the only ones that can exceed position K's
//     own value) — contradiction. So V_N <= v*_K always, and the ORDER BY/truncation below (and
//     the caller's own stable re-sort, daystate_read.go's mergeDim) is exactly as correct as
//     merging every value outright. When fewer than {dim_limit:UInt32} values exist at all, `topk`
//     is simply every value, V_N becomes the GLOBAL minimum visitors, and every value trivially
//     clears `pageviews >= V_N` (pageviews >= visitors >= the global minimum) — no special case
//     needed, the one formula degrades to "merge everyone" on its own.
//
// 🔴 JOIN DIRECTION, NOT JUST THE FILTER, DECIDES WHETHER STEP 3 IS ACTUALLY CHEAP (review finding
// on the first version of this statement, re-measured directly against 25.8.33.6 via
// system.query_log.memory_usage): `cur` carries `visitors`, an AggregateFunction(uniqExact,
// String) column whose per-row state can be large, so whichever side of a JOIN becomes ClickHouse's
// HASH-TABLE BUILD side pays for materialising that column for every row on that side — a hash
// join builds its table from the side named after the `JOIN` keyword, never the side named after
// the leading `FROM`. The first cut of this statement filtered AFTER joining
// (`FROM cheap c ... LEFT JOIN cur ON ... WHERE c.pageviews >= t.v_n`), which made `cur` the build
// side with NO filter applied yet — the full dimension's worth of visitor states, loaded into the
// hash table, regardless of how few rows the WHERE clause would keep. Measured: that shape used
// MORE memory than the un-pruned, single-pass statement it was meant to replace, in every
// distribution tried, including the one where pruning narrows the final result to a handful of
// rows — the join build dominated, not the candidate selection. The `winners` CTE below computes
// the kept set ENTIRELY from `cheap`/`thresh` (never touching `cur` a second time to build it),
// so the final join is `cur INNER JOIN winners` — `cur` streamed on the FROM side, `winners` (at
// most as large as `cheap`, usually far smaller) on the JOIN side as the hash build table. Every
// row of `cur` is still read once here (reading is not avoided — merging the right candidates'
// exact state is the whole point), but the server now holds only `winners`-sized state in memory
// for the join itself, matching the un-pruned statement's own cost instead of exceeding it.
//
// 🔴 MEASURED, NOT ASSUMED (system.query_log.memory_usage, clickhouse/clickhouse-server:25.8.33.6,
// five distributions): a 350,000-value Pareto-skewed fixture sized to the busiest site's own
// measured 485k pageviews/day x 30 days costs 682 MB here vs 1,182 MB un-pruned (-42%); the same
// shape at 5 days (300k values, ~2.4M events) costs 192 MB vs 293 MB (-35%); a 310-value long-tail
// fixture with ties at the cut (dim_merge_pruning_test.go's own fixture) costs under 1 MB either
// way; a fat-tail fixture where pruning narrows 2,100 values to 100 costs 95 MB vs 114 MB (-17%,
// genuinely cheaper even though the RESULT shrinks by 95%, which the first cut of this statement
// was not). 🔴 ONE case stays measurably worse, by construction, and is called out rather than
// hidden: 300,000 values ALL TIED at pageviews=visitors=1 (every value equally "best", the
// pathological opposite of a real dimension's long tail) costs 230 MB here vs 150 MB un-pruned
// (+53%) at dim_limit=100, because a total tie means `winners` (this statement's own candidate
// set, derived from `cheap`) degenerates to the FULL value set — no pruning is possible BY
// CONSTRUCTION, not by a flaw in the join above — while `cheap` itself is still read TWICE
// (once to rank `topk` by pageviews, once again to build `winners` once V_N is known: a genuine
// data dependency — V_N is not known until AFTER merging `topk`'s own exact visitors against
// `cur`, so `winners`'s filter cannot be folded into the SAME pass that produces `topk`). That
// second read is a real, booked cost with no realistic traffic shape to amortise it against,
// unlike every measured case above; eliminating it needs a MATERIALIZED `cheap` (a real ClickHouse
// temporary table on a pinned connection, the same shape GetDashboardCH's own four-stage setup
// already uses elsewhere in this client) rather than a WITH-CTE, which ClickHouse re-executes on
// every textual reference. Left as SQL-only for now — see daystate_read.go's own
// daystateMergeConcurrency for the concurrency-side mitigation this residual cost (and the
// realistic-case memory this statement DOES carry) was re-sized against; a total-tie dimension of
// this cardinality has not been observed in production and is not the shape the design's own
// §4.9a measured.
//
// `channel` and `language_group` (merge.go's init(), daystate_read.go's two dedicated goroutines)
// pass {dim_limit:UInt32}=0 — LIMIT 0 makes `topk` empty, so `thresh` falls back to its own
// coalesce(…, 0) and V_N=0, making `pageviews >= 0` (always true) a deliberate no-op: both cards
// are NEVER truncated downstream (todaySinglePassDims' own empty limitParam, truncateDimRows'
// `default: return rows`), so there is no "top-{dim_limit}" to bound against and every value's
// exact visitors is needed regardless — pruning would have nothing to prune.
func MergeDimSQL(dimKey string, hideUnknown bool) string {
	hide := ""
	if hideUnknown {
		parentClause := ""
		if dimKey == "city" || dimKey == "region" {
			parentClause = " AND parent NOT IN ('Unknown', '')"
		}
		hide = fmt.Sprintf(" AND ({hide_unknown:UInt8} = 0 OR (value NOT IN ('Unknown', '')%s))", parentClause)
	}
	// 🔴 The final ORDER BY (below) qualifies `pageviews` as `w.pageviews`, never bare — measured
	// directly against 25.8.33.6: the unaliased `cur` in the final FROM exposes its OWN raw
	// `pageviews` column alongside `winners w`'s, and ClickHouse resolves a bare ORDER BY identifier
	// against every exposed SOURCE column before it falls back to a SELECT-list alias of the same
	// name — an unqualified `ORDER BY pageviews DESC` raised `ambiguous identifier 'pageviews'`
	// even though the SELECT list's own `w.pageviews` was perfectly unambiguous. `visitors` needs
	// no such qualification: no OTHER table in this FROM/JOIN chain exposes a plain `visitors`
	// column of a comparable type (`cur.visitors` is the raw `AggregateFunction(uniqExact, …)`
	// state, not a sortable scalar, so it is never a candidate for bare-identifier resolution).
	return fmt.Sprintf(`WITH cur AS (
			SELECT d.* FROM %s d
			INNER JOIN %s m ON m.day = d.day AND m.generation = d.generation
			WHERE d.dim = '%s'
		),
		cheap AS (
			SELECT value, parent,
				coalesce(sum(pageviews), 0) AS pageviews,
				sum(bounce_visits) AS bounce_visits, sum(visits) AS visits,
				sum(duration_sum) AS duration_sum, sum(duration_measured_visits) AS duration_measured_visits
			FROM cur
			GROUP BY value, parent
			HAVING true%s
		),
		topk AS (
			SELECT value, parent FROM cheap ORDER BY pageviews DESC LIMIT {dim_limit:UInt32}
		),
		thresh AS (
			SELECT coalesce(min(x.visitors), 0) AS v_n FROM (
				SELECT uniqExactMerge(cur.visitors) AS visitors
				FROM cur INNER JOIN topk ON topk.value = cur.value AND topk.parent = cur.parent
				GROUP BY cur.value, cur.parent
			) x
		),
		-- winners is computed entirely from cheap/thresh, never from cur, so the final join below
		-- can put cur on the streamed side and winners on the small hash-build side (this
		-- function's own Go doc comment, "JOIN DIRECTION, NOT JUST THE FILTER", has the reasoning).
		winners AS (
			SELECT c.value AS value, c.parent AS parent, c.pageviews,
				c.bounce_visits, c.visits, c.duration_sum, c.duration_measured_visits
			FROM cheap c CROSS JOIN thresh t
			WHERE c.pageviews >= t.v_n
		)
		SELECT w.value AS value, w.parent AS parent,
			w.pageviews,
			uniqExactMerge(cur.visitors) AS visitors,
			toFloat64(w.bounce_visits) / nullIf(toFloat64(w.visits), 0) * 100 AS bounce_rate,
			w.duration_sum / nullIf(toFloat64(w.duration_measured_visits), 0) AS avg_duration
		FROM cur
		INNER JOIN winners w ON w.value = cur.value AND w.parent = cur.parent
		GROUP BY w.value, w.parent, w.pageviews, w.bounce_visits, w.visits, w.duration_sum, w.duration_measured_visits
		ORDER BY visitors DESC, w.pageviews DESC`, tierUnion("ds_dim", dimCols), pinnedGenerations(), dimKey, hide)
}

// MergeAllDimsSQL merges EVERY standard dimension's per-(dim, value, parent) state across the
// requested days in ONE statement, one pass over ds_dim (PULSE-335, pulse-backend#1060): the same
// sums and uniqExactMerge per (value, parent) MergeDimSQL computes, the same hide_unknown rule, the
// same ranking (visitors DESC, pageviews DESC, then value and parent ascending, the tie-break the
// Go side's mergeDim re-sort applies), cut per dimension by row_number() to that dimension's own
// display limit: {limit_dims:Array(String)} at {dim_limit:UInt32}, {country_dims:Array(String)} at
// {country_limit:UInt32}, every other dimension uncut. A limit of 0 is uncut too, as it is for
// MergeDimSQL (no pruning) and truncateDimRows (no truncation). The caller decides which dimension goes in
// which list and which are hidden ({hide_dims:Array(String)}, and {parent_hide_dims:Array(String)}
// for those whose parent is refused too), so this text names no dimension itself.
//
// 🔑 WHY ONE STATEMENT. The per-dimension merge (MergeDimSQL) runs twelve statements and reads
// `cur` three times in each (cheap, thresh, the final join): measured on production 07-10-2026
// over six hours, every dimension cost the same ~230 ms, `channel` (a dozen values) as much as
// `referrer`, because each statement's read covers the day's ds_dim granules whatever dimension
// it filters on, visitor states included. Twelve dimensions were 77% of every merge's CPU. One
// statement reads the granules once. Measured on the largest site's single closed day: all twelve
// dimensions in 0.39 s, 171 MiB and 0.53 CPU-s, against ~0.38 CPU-s for the referrer dimension
// alone through MergeDimSQL.
//
// 🔴 MEMORY GROWS WITH THE RANGE: there is no pruning here, so every (dim, value, parent) state is
// merged in memory at once. The same site's seven days cost 893 MiB in this statement, where
// MergeDimSQL's exact-threshold pruning keeps each dimension far smaller (its own doc comment). The
// caller therefore uses it only up to chdash's daystateOnePassMaxRows (the pinned days' summed
// ds_meta.row_count) and keeps MergeDimSQL for longer or busier ranges.
//
// 🔴 DELIBERATELY NOT REGISTERED IN DefHash (no registerFingerprint call in init()): DefHash marks
// stored state stale, and every built day carries the hash it was built under, so adding a
// template to it makes every day of every site ineligible until the builder has rebuilt them all.
// This statement is read-only over columns the schema (hashed in full) already defines; a change
// to it changes no stored state. TestReadOnlyMergeTemplatesStayOutOfDefHash pins this.
func MergeAllDimsSQL() string {
	return fmt.Sprintf(`WITH cur AS (
			SELECT d.* FROM %s d
			INNER JOIN %s m ON m.day = d.day AND m.generation = d.generation
		),
		agg AS (
			SELECT dim, value, parent,
				coalesce(sum(pageviews), 0) AS pageviews,
				uniqExactMerge(visitors) AS visitors,
				sum(bounce_visits) AS bounce_visits, sum(visits) AS visits,
				sum(duration_sum) AS duration_sum, sum(duration_measured_visits) AS duration_measured_visits
			FROM cur
			WHERE {hide_unknown:UInt8} = 0
				OR dim NOT IN {hide_dims:Array(String)}
				OR (value NOT IN ('Unknown', '') AND (dim NOT IN {parent_hide_dims:Array(String)} OR parent NOT IN ('Unknown', '')))
			GROUP BY dim, value, parent
		),
		ranked AS (
			SELECT dim, value, parent, pageviews, visitors,
				toFloat64(bounce_visits) / nullIf(toFloat64(visits), 0) * 100 AS bounce_rate,
				duration_sum / nullIf(toFloat64(duration_measured_visits), 0) AS avg_duration,
				row_number() OVER (PARTITION BY dim ORDER BY visitors DESC, pageviews DESC, value ASC, parent ASC) AS rn
			FROM agg
		)
		SELECT dim, value, parent, pageviews, visitors, bounce_rate, avg_duration
		FROM ranked
		WHERE rn <= multiIf(dim IN {limit_dims:Array(String)} AND {dim_limit:UInt32} > 0, toUInt64({dim_limit:UInt32}),
			dim IN {country_dims:Array(String)} AND {country_limit:UInt32} > 0, toUInt64({country_limit:UInt32}),
			toUInt64(18446744073709551615))
		ORDER BY dim, rn`, tierUnion("ds_dim", dimCols), pinnedGenerations())
}

const pathCols = `site_id, day, generation, kind, path, pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, visitors`

// MergePathSQL is the two-phase pages/entry/exit merge (§2.2's own "candidates only" rule,
// applied here at READ time): phase 1 sums the ADDITIVE ranking column only (pageviews for
// "page", visits for "entry"/"exit") per path with no visitor merge at all, to find the
// {limit_n}-th largest; phase 2 merges `uniqExactMerge(visitors)` for exactly the paths that
// cleared that cut. This is the expensive-set-merge-avoidance the design names explicitly for
// the long tail of paths that can never rank.
func MergePathSQL(kind string) string {
	rankCol := "pageviews"
	if kind != "page" {
		rankCol = "visits"
	}
	// 🔴 `cheap` deliberately does NOT alias a second `sum(rankCol)` to `rank_value` alongside
	// `sum(pageviews) AS pageviews`/`sum(visits) AS visits` — measured directly against
	// 25.8.33.6: when the SAME aggregate expression (`sum(pageviews)`) appears twice in one
	// SELECT list under two different aliases and one of them equals the source column name
	// (`AS pageviews`), the server raises `ILLEGAL_AGGREGATION` ("found inside another
	// aggregate function") on the SECOND occurrence — reproduced in isolation down to
	// `SELECT sum(x) AS a, sum(x) AS x FROM t GROUP BY path`, even though EITHER one alone, or
	// two DIFFERENT self-named aliases (`sum(a) AS a, sum(b) AS b`), parses fine. `rankCol`
	// below reuses whichever of the two already-named columns applies — never a third copy of
	// the same expression.
	return fmt.Sprintf(`WITH cur AS (
			SELECT d.* FROM %s d
			INNER JOIN %s m ON m.day = d.day AND m.generation = d.generation
			WHERE d.kind = '%s'
		),
		cheap AS (
			SELECT path, sum(pageviews) AS pageviews, sum(visits) AS visits,
				sum(bounce_visits) AS bounce_visits, sum(duration_sum) AS duration_sum,
				sum(duration_measured_visits) AS duration_measured_visits
			FROM cur GROUP BY path
		),
		cand AS (
			SELECT path FROM cheap WHERE %[4]s >= (
				SELECT coalesce(min(%[4]s), 0) FROM (
					SELECT %[4]s FROM cheap ORDER BY %[4]s DESC LIMIT greatest({limit_n:UInt32}, 1)
				)
			)
		)
		SELECT c.path AS path, c.pageviews, c.visits, c.bounce_visits, c.duration_sum, c.duration_measured_visits,
			uniqExactMerge(v.visitors) AS visitors
		FROM cheap c JOIN cand ON cand.path = c.path
		LEFT JOIN cur v ON v.path = c.path
		GROUP BY c.path, c.pageviews, c.visits, c.bounce_visits, c.duration_sum, c.duration_measured_visits
		ORDER BY c.%s DESC, c.path`,
		tierUnion("ds_path", pathCols), pinnedGenerations(), kind, rankCol, rankCol)
}

const pageCols = `site_id, day, generation, path, page_time_sum, page_time_measured, scroll_sum, scroll_measured,
	entry_bounce_visits`

// MergePagesTableSQL answers the Pages table (PULSE-236 B1, plan §9.1) over N pinned days: one
// row per path with database.PageTableRow's columns in its scan order (path, pageviews, visitors,
// entries, exits, exit_rate, avg_time_on_page, entry_bounce_rate, avg_scroll_depth).
//
// Pageviews and visitors are ds_path's page rows, so this table and the dashboard's Pages card
// agree by construction; entries and exits are ds_path's entry/exit visit counts; the three
// per-pageview averages come from ds_page (see InsertPageSQL). Two-phase like MergePathSQL: the
// additive pageviews rank first, every path at or above the N-th value (ties included) becomes a
// candidate, and only candidates have their visitor sets merged, so the final
// `ORDER BY pageviews DESC, visitors DESC` is exact. `path` is the final tie-break (plan §4.2.6).
//
// Ratios are NULL, never 0, where their denominator is 0 (PageTableRow's F11 contract): an
// unmeasured time on page, a page nobody entered on, a site with no scroll beacons.
//
// Aliases never repeat a source column's name (pv, vis, ent, ext ...): see MergePathSQL's
// ILLEGAL_AGGREGATION note. Named parameters: {site_id:UUID}, {days:Array(Date)},
// {generations:Array(UInt64)}, {limit_n:UInt32}.
func MergePagesTableSQL() string {
	return fmt.Sprintf(`WITH cur AS (
			SELECT d.kind AS kind, d.path AS path, d.pageviews AS pageviews, d.visits AS visits, d.visitors AS visitors
			FROM %[1]s d
			INNER JOIN %[2]s m ON m.day = d.day AND m.generation = d.generation
		),
		cheap AS (
			SELECT path, sum(pageviews) AS pv FROM cur WHERE kind = 'page' GROUP BY path
		),
		cand AS (
			SELECT path, pv FROM cheap WHERE pv >= (
				SELECT coalesce(min(pv), 0) FROM (
					SELECT pv FROM cheap ORDER BY pv DESC LIMIT greatest({limit_n:UInt32}, 1)
				)
			)
		),
		vis AS (
			SELECT path, uniqExactMerge(visitors) AS vis FROM cur
			WHERE kind = 'page' AND path IN (SELECT path FROM cand)
			GROUP BY path
		),
		ee AS (
			SELECT path, sumIf(visits, kind = 'entry') AS ent, sumIf(visits, kind = 'exit') AS ext FROM cur
			WHERE kind IN ('entry', 'exit') AND path IN (SELECT path FROM cand)
			GROUP BY path
		),
		pg AS (
			SELECT g.path AS path, sum(g.page_time_sum) AS pts, sum(g.page_time_measured) AS ptm,
				sum(g.scroll_sum) AS ss, sum(g.scroll_measured) AS sm, sum(g.entry_bounce_visits) AS eb
			FROM %[3]s g
			INNER JOIN %[2]s m ON m.day = g.day AND m.generation = g.generation
			WHERE g.path IN (SELECT path FROM cand)
			GROUP BY g.path
		)
		SELECT c.path AS path, toInt64(c.pv) AS pageviews, toInt64(v.vis) AS visitors,
			toInt64(coalesce(e.ent, 0)) AS entries, toInt64(coalesce(e.ext, 0)) AS exits,
			if(c.pv = 0, NULL, coalesce(e.ext, 0) / c.pv * 100) AS exit_rate,
			if(coalesce(g.ptm, 0) = 0, NULL, g.pts / g.ptm) AS avg_time_on_page,
			if(coalesce(e.ent, 0) = 0, NULL, coalesce(g.eb, 0) / e.ent * 100) AS entry_bounce_rate,
			if(coalesce(g.sm, 0) = 0, NULL, g.ss / g.sm) AS avg_scroll_depth
		FROM cand c
		INNER JOIN vis v ON v.path = c.path
		LEFT JOIN ee e ON e.path = c.path
		LEFT JOIN pg g ON g.path = c.path
		ORDER BY pageviews DESC, visitors DESC, path
		LIMIT {limit_n:UInt32}`,
		tierUnion("ds_path", pathCols), pinnedGenerations(), tierUnion("ds_page", pageCols))
}

const campaignCols = `site_id, day, generation, utm_source, utm_medium, utm_campaign, utm_term, utm_content,
	pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, visitors`

// MergeCampaignsSQL merges EVERY tuple (§2.2: "ranked by visitors, so every tuple's set is
// merged" — no cheap pre-filter phase, unlike pages/entry/exit, because campaign cardinality is
// expected to stay small and ranking by an exact-merged visitor count needs the real set anyway).
func MergeCampaignsSQL() string {
	return fmt.Sprintf(`WITH cur AS (
			SELECT c.* FROM %s c
			INNER JOIN %s m ON m.day = c.day AND m.generation = c.generation
		)
		SELECT utm_source, utm_medium, utm_campaign, utm_term, utm_content,
			uniqExactMerge(visitors) AS visitors,
			coalesce(sum(pageviews), 0) AS pageviews,
			toFloat64(sum(bounce_visits)) / nullIf(toFloat64(sum(visits)), 0) * 100 AS bounce_rate,
			sum(duration_sum) / nullIf(toFloat64(sum(duration_measured_visits)), 0) AS avg_duration
		FROM cur
		GROUP BY utm_source, utm_medium, utm_campaign, utm_term, utm_content
		ORDER BY visitors DESC, utm_source, utm_medium, utm_campaign, utm_term, utm_content
		LIMIT {limit_n:UInt32}`, tierUnion("ds_campaign", campaignCols), pinnedGenerations())
}

const goalCols = `site_id, day, generation, event_name, count, visitors`

// MergeGoalsSQL merges every event_name's count and visitor set.
func MergeGoalsSQL() string {
	return fmt.Sprintf(`WITH cur AS (
			SELECT g.* FROM %s g
			INNER JOIN %s m ON m.day = g.day AND m.generation = g.generation
		)
		SELECT event_name, toInt64(sum(count)) AS count, toInt64(uniqExactMerge(visitors)) AS visitors
		FROM cur
		GROUP BY event_name
		ORDER BY count DESC, event_name
		LIMIT {goals_limit:UInt32}`, tierUnion("ds_goal", goalCols), pinnedGenerations())
}
