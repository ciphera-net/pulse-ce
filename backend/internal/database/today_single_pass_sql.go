package database

import (
	"fmt"
	"strings"
)

// ─── The Today single-pass statement (PULSE-224) ──────────────────────────────────────────────
//
// Spec: an internal note (PULSE-224). For an
// unfiltered period=today build with zero closed days, the 20 raw "today" reconstructions the
// per-card functions in this package build independently (dimension_rates.go and the dashboard
// rollups' today arms, rollup_*.go, retired with the rollup tables in PUL-17 Phase 2) are
// replaced by ONE statement that scans `events` once,
// sorts once, computes visit marks once (`marks`), aggregates visits once (`visits`), and
// derives every card from those two CTEs. §3 of the spec is the worked derivation; this file is
// its Go transcription, built from the SAME package-level constants the per-card queries
// themselves compose (dimension_rates.go's VisitBoundaryPredicate/NextGapExpr/PageTimeExpr,
// hll.go's HLLAddAggExpr/HLLCardinalityExpr, filters.go's channelCaseExpr, language_groups.go's
// LanguageGroupKeyExpr) — never a second copy of any of them.
//
// 🔴 D3 (spec §5.3): every visit-marking window below carries `, id` as its final tie-break,
// UNCONDITIONALLY — "the single statement uses it regardless" of whether D3 is adopted for the
// twenty per-card queries it replaces. Only a session with two events sharing the exact same
// `timestamp` can ever observe the difference (the fixture has zero such ties).
//
// 🔑 D2 (spec §5.3, §3.4): every ranked card's ORDER BY carries its row's own KEY columns as a
// trailing tie-break, so a genuine tie resolves deterministically here even where the per-card
// path it replaces leaves tie order to the planner. This is why §5.2 of the spec reports some
// cards matching only up to tie order, never byte-for-byte on a tied row's position.

// todaySinglePassRawCols are the 11 raw dimension columns the shared base CTEs carry through from
// `events` to `marks`/`visits`/`nu` — the same column list every "standard dimension" card's own
// ordered_events CTE selects (dimension_rates.go's rawCols), just carried ONCE instead of once
// per card.
var todaySinglePassRawCols = []string{
	"referrer", "utm_medium", "country", "city", "region",
	"language", "timezone", "browser", "os", "device_type", "screen_resolution",
}

// todaySinglePassDim describes one of the twelve "standard dimension" cards the single-pass
// statement's uniform-visit shortcut (spec §3.3) applies to. special distinguishes the two
// dimensions whose value is not a bare COALESCE of one raw column: "channel" (channelCaseExpr,
// read over referrer+utm_medium) and "language_group" (LanguageGroupKeyExpr, read over
// language). hide marks the three dimensions site.HideUnknownLocations can suppress
// (country/city/region) — exactly rollupDimensionBreakdownImpl's own hideUnknown set.
type todaySinglePassDim struct {
	key            string
	col            string
	fallback       string
	parentCol      string
	parentFallback string
	special        string // "" | "channel" | "language_group"
	ranked         bool   // false only for language_group, which is never row-limited the ordinary way
	limitParam     string // "$6" or "$7" (country); "" when unlimited (channel, language_group)
	hide           bool
}

// todaySinglePassDimOrderBy is every ranked standard dimension's own ranking (live.orderBy in
// dimension_rates.go/rollup_dimension.go) — visitors first, pageviews as the tiebreak, matching
// every one of GetReferrerStats/GetChannelStats/GetCountryStats/.../GetScreenResolutionStats.
const todaySinglePassDimOrderBy = `visitors DESC, pageviews DESC`

var todaySinglePassDims = []todaySinglePassDim{
	{key: "referrer", col: "referrer", fallback: "Direct", ranked: true, limitParam: "$6"},
	{key: "channel", special: "channel", ranked: true},
	{key: "country", col: "country", fallback: "Unknown", ranked: true, limitParam: "$7", hide: true},
	{key: "city", col: "city", fallback: "Unknown", parentCol: "country", parentFallback: "Unknown", ranked: true, limitParam: "$6", hide: true},
	{key: "region", col: "region", fallback: "Unknown", parentCol: "country", parentFallback: "Unknown", ranked: true, limitParam: "$6", hide: true},
	{key: "language", col: "language", fallback: "Unknown", ranked: true, limitParam: "$6"},
	{key: "timezone", col: "timezone", fallback: "Unknown", ranked: true, limitParam: "$6"},
	{key: "browser", col: "browser", fallback: "Unknown", ranked: true, limitParam: "$6"},
	{key: "os", col: "os", fallback: "Unknown", ranked: true, limitParam: "$6"},
	{key: "device", col: "device_type", fallback: "Unknown", ranked: true, limitParam: "$6"},
	{key: "screen_resolution", col: "screen_resolution", fallback: "Unknown", ranked: true, limitParam: "$6"},
	{key: "language_group", special: "language_group"},
}

// todaySPColRef qualifies a raw column name with alias (e.g. "v.country"), or returns it bare
// when alias is "" — the `visits` CTE's own uniformity flags are computed directly over `marks`
// (no alias needed there); the two aggregation blocks that read FROM visits v / FROM nu n do.
func todaySPColRef(alias, col string) string {
	if alias == "" {
		return col
	}
	return alias + "." + col
}

// valueExpr is the dimension's own value expression (dimensionRatesSpec.selectExprs, minus its
// alias), qualified for alias.
func (d todaySinglePassDim) valueExpr(alias string) string {
	switch d.special {
	case "channel":
		return fmt.Sprintf("(SELECT %s FROM (SELECT %s AS referrer, %s AS utm_medium) s)",
			channelCaseExpr, todaySPColRef(alias, "referrer"), todaySPColRef(alias, "utm_medium"))
	case "language_group":
		return fmt.Sprintf("(SELECT %s FROM (SELECT %s AS language) s)",
			LanguageGroupKeyExpr, todaySPColRef(alias, "language"))
	default:
		return fmt.Sprintf("COALESCE(%s, '%s')", todaySPColRef(alias, d.col), d.fallback)
	}
}

// parentExpr is city/region's country parent, or the empty-text literal every other dimension's
// `parent` column carries (the convention the retired dimension_daily rollup used).
func (d todaySinglePassDim) parentExpr(alias string) string {
	if d.parentCol == "" {
		return "''::text"
	}
	return fmt.Sprintf("COALESCE(%s, '%s')", todaySPColRef(alias, d.parentCol), d.parentFallback)
}

// todaySinglePassRawColBit is this raw column's bit position in `chg` (spec §6.4 backlog item
// 5): 1<<i for todaySinglePassRawCols[i] == col. Panics on an unknown column — a programming
// error, never request input.
func todaySinglePassRawColBit(col string) int {
	for i, c := range todaySinglePassRawCols {
		if c == col {
			return 1 << i
		}
	}
	panic("todaySinglePassRawColBit: unknown raw column " + col)
}

// todaySinglePassHourBit is `chg`'s one extra bit, one past the last raw column, for the series
// card's own uniformity probe (hour, not a raw dimension — see todaySinglePassChangeMaskExpr).
var todaySinglePassHourBit = 1 << len(todaySinglePassRawCols)

// changeMaskBits is the subset of `chg`'s bits this dimension's value depends on — the LAG-based
// replacement (spec §6.4 backlog item 5, prototype BL.sql) for the old per-visit
// MIN/MAX(COLLATE "C") agreement check: a visit is uniform on this dimension iff NONE of these
// bits was set on any of its member pageviews (BIT_OR(chg) FILTER (WHERE NOT is_first), computed
// once in `visits_raw`). channel depends on referrer AND utm_medium (its two raw inputs, exactly
// the old NULL-safe pair the per-visit check compared); language_group on language alone;
// city/region also carry their country PARENT's bit, since a visit whose country changes cannot
// be uniform on city or region either, even if the city/region text itself happens to coincide
// (spec §3.3's warning).
func (d todaySinglePassDim) changeMaskBits() int {
	switch d.special {
	case "channel":
		return todaySinglePassRawColBit("referrer") | todaySinglePassRawColBit("utm_medium")
	case "language_group":
		return todaySinglePassRawColBit("language")
	default:
		bits := todaySinglePassRawColBit(d.col)
		if d.parentCol != "" {
			bits |= todaySinglePassRawColBit(d.parentCol)
		}
		return bits
	}
}

// todaySinglePassChangeMaskExpr is `ev`'s own `chg` column: a bitwise OR of "did this raw
// dimension (or the series card's hour bucket) change from the previous event in the same
// (session_id, is_pv) partition", computed in the SAME window `w` ev already sorts for
// prev_ts/next_ts — no second sort. `visits_raw` folds it with BIT_OR(...) FILTER (WHERE NOT
// is_first) into one integer `vmask`, from which every uni_<dim> and uni_hour flag is a plain
// bitwise test (spec §6.4 backlog item 5: the measured-cheaper alternative to the 26 per-visit
// MIN/MAX(COLLATE "C") text accumulators the previous design used). tzParam is the bind
// parameter naming the site's timezone ("$4").
func todaySinglePassChangeMaskExpr(tzParam string) string {
	var parts []string
	for i, c := range todaySinglePassRawCols {
		parts = append(parts, fmt.Sprintf("(CASE WHEN %s IS DISTINCT FROM LAG(%s) OVER w THEN %d ELSE 0 END)", c, c, 1<<i))
	}
	hour := fmt.Sprintf("DATE_TRUNC('hour', timestamp AT TIME ZONE %s)", tzParam)
	parts = append(parts, fmt.Sprintf("(CASE WHEN %s IS DISTINCT FROM LAG(%s) OVER w THEN %d ELSE 0 END)", hour, hour, todaySinglePassHourBit))
	return strings.Join(parts, " |\n\t\t\t")
}

// buildTodaySinglePassQuery assembles the complete parameterised ($1..$9) statement. Computed
// once at package init (todaySinglePassSQL below) — it has no per-request variation.
func buildTodaySinglePassQuery() string {
	const C = `COLLATE "C"`
	const PV = `(event_name = 'pageview')`
	rawCols := strings.Join(todaySinglePassRawCols, ", ")

	var ctes []string

	// 1. ONE scan, ONE sort: every qualifying event of the day, LAG/LEAD among the session's
	// own pageviews (D3: `, id` breaks a same-timestamp tie deterministically).
	// 🔴 referrer/utm_medium are listed ONCE, in the utm_* block — never also via rawCols,
	// which already carries them. A column appearing twice in `ev`'s own projection makes every
	// downstream reference to it ("marks", "nu") ambiguous ("column reference … is ambiguous"),
	// not merely redundant.
	ctes = append(ctes, fmt.Sprintf(`ev AS (
		SELECT id, session_id, visitor_id, timestamp, event_name, %s AS is_pv,
			path, referrer, utm_source, utm_medium, utm_campaign, utm_term, utm_content,
			country, city, region, device_type, screen_resolution, browser, os, language, timezone,
			duration, visible_duration, engaged_duration, scroll_depth,
			LAG(timestamp) OVER w AS prev_ts,
			LEAD(timestamp) OVER w AS next_ts,
			(%s) AS chg
		FROM events
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+`
			AND timestamp >= $2 AND timestamp <= $3
		WINDOW w AS (PARTITION BY session_id %s, %s ORDER BY timestamp, id)
	)`, PV, todaySinglePassChangeMaskExpr("$4"), C, PV))

	// 2. Visit marks, computed ONCE: `vid` numbers every pageview's visit (VisitNumberExpr's
	// running-boundary-count idiom, re-expressed over the whole day instead of per session);
	// `sno` numbers every pageview's SESSION, used wherever a card needs COUNT(DISTINCT
	// session). `is_first`/`is_last` are the entry/exit predicate; `page_time` is PageTimeExpr
	// verbatim (dimension_rates.go) over this CTE's own prev_ts/next_ts.
	ctes = append(ctes, fmt.Sprintf(`marks AS MATERIALIZED (
		SELECT session_id, visitor_id, timestamp, id, is_pv, event_name,
			path, utm_source, utm_campaign, utm_term, utm_content, %s,
			visible_duration, scroll_depth, chg,
			CASE WHEN is_pv THEN SUM(CASE WHEN is_pv AND (%s) THEN 1 ELSE 0 END)
				OVER (ORDER BY session_id %s, is_pv, timestamp, id ROWS UNBOUNDED PRECEDING) END AS vid,
			SUM(CASE WHEN prev_ts IS NULL THEN 1 ELSE 0 END)
				OVER (ORDER BY session_id %s, is_pv, timestamp, id ROWS UNBOUNDED PRECEDING) AS sno,
			(%s) AS is_first,
			(next_ts IS NULL OR %s > 1800) AS is_last,
			%s AS page_time,
			DATE_TRUNC('hour', timestamp AT TIME ZONE $4) AS hour
		FROM ev
	)`, rawCols, VisitBoundaryPredicate, C, C, VisitBoundaryPredicate, NextGapExpr, PageTimeExpr))

	// A narrow copy of `marks` for the consumers that never need the eleven wide raw-dimension
	// columns (pg_cheap/pg_today's candidate join, campaigns' c_slice, and the scroll card) — spec
	// §6.4 backlog item 3: splitting per-event wide text away from the rows that do not read it
	// means those five re-scans (of the seven total over `marks`) pay for 13 narrow columns, not
	// marks' full width. `visits_raw` and `nu` still read the wide `marks` directly; they are the
	// only two consumers that need a visit's or a pageview's own dimension values.
	ctes = append(ctes, `marks_narrow AS MATERIALIZED (
		SELECT session_id, visitor_id, timestamp, id, is_pv, path, vid,
			utm_source, utm_medium, utm_campaign, utm_term, utm_content, scroll_depth
		FROM marks
	)`)

	// uniformity flags (spec §3.3), derived from ONE integer per visit (spec §6.4 backlog item
	// 5): `vmask` is marks' own `chg` bits, folded with BIT_OR across every member pageview
	// except the visit's first (whose "change from the previous event" is a different session or
	// a different visit, not a within-visit change). Each uni_<dim>/uni_hour flag below is then a
	// trivial bitwise test against vmask — not a second aggregate — so `visits_raw`'s per-group
	// state is ONE int wider for all twelve dimensions combined, not twelve pairs of per-visit
	// MIN/MAX(COLLATE "C") text accumulators.
	var unis []string
	for _, d := range todaySinglePassDims {
		unis = append(unis, fmt.Sprintf("(vmask & %d) = 0 AS uni_%s", d.changeMaskBits(), d.key))
	}
	unis = append(unis, fmt.Sprintf("(vmask & %d) = 0 AS uni_hour", todaySinglePassHourBit))
	firsts := make([]string, len(todaySinglePassRawCols))
	for i, c := range todaySinglePassRawCols {
		firsts[i] = fmt.Sprintf("any_value(%s) FILTER (WHERE is_first) AS %s", c, c)
	}

	// 3. ONE row per visit: every card's whole-visit properties (duration, signal, scroll,
	// entry/exit path, first_hour, the 11 raw dims AT entry — needed by nothing downstream
	// except the uniform-visit shortcut's own value expressions) plus `vmask`.
	ctes = append(ctes, fmt.Sprintf(`visits_raw AS (
		SELECT vid,
			any_value(session_id) AS session_id,
			any_value(sno) AS sno,
			COALESCE(MIN(visitor_id), any_value(session_id)) AS vkey,
			COUNT(*) AS event_count,
			SUM(page_time) AS duration,
			BOOL_OR(page_time IS NOT NULL) AS has_duration_signal,
			AVG(scroll_depth) AS avg_scroll_depth,
			AVG(visible_duration) AS avg_visible_duration,
			MIN(timestamp) AS t0, MAX(timestamp) AS t1,
			any_value(path) FILTER (WHERE is_first) AS entry_path,
			any_value(path) FILTER (WHERE is_last) AS exit_path,
			any_value(hour) FILTER (WHERE is_first) AS first_hour,
			%s,
			COALESCE(BIT_OR(chg) FILTER (WHERE NOT is_first), 0) AS vmask
		FROM marks WHERE is_pv
		GROUP BY vid
	)`, strings.Join(firsts, ",\n\t\t\t")))
	// `visits` stays the MATERIALIZED name every downstream CTE already reads from — this extra
	// layer only turns `vmask` into its twelve boolean faces; visits_raw is a plain,
	// single-reference CTE the planner folds into this projection, not a second aggregation pass.
	ctes = append(ctes, fmt.Sprintf(`visits AS MATERIALIZED (
		SELECT vid, session_id, sno, vkey, event_count, duration, has_duration_signal,
			avg_scroll_depth, avg_visible_duration, t0, t1, entry_path, exit_path, first_hour,
			%s,
			%s
		FROM visits_raw
	)`, rawCols, strings.Join(unis, ",\n\t\t\t")))

	// 4. The pageviews of visits that vary on ANY dimension or hour, carrying that visit's
	// already-aggregated properties (no later join needed).
	var allUniConds []string
	for _, d := range todaySinglePassDims {
		allUniConds = append(allUniConds, "v.uni_"+d.key)
	}
	allUniConds = append(allUniConds, "v.uni_hour")
	uniCols := make([]string, len(todaySinglePassDims))
	for i, d := range todaySinglePassDims {
		uniCols[i] = "v.uni_" + d.key
	}
	nuRaw := make([]string, len(todaySinglePassRawCols))
	for i, c := range todaySinglePassRawCols {
		nuRaw[i] = "m." + c
	}
	ctes = append(ctes, fmt.Sprintf(`nu AS MATERIALIZED (
		SELECT m.vid, m.session_id, m.visitor_id, %s,
			m.visible_duration, m.scroll_depth, m.page_time, m.hour,
			v.sno, v.event_count AS v_event_count, v.duration AS v_duration, v.has_duration_signal AS v_sig,
			%s, v.uni_hour
		FROM marks m JOIN visits v ON v.vid = m.vid
		WHERE m.is_pv AND NOT (%s)
	)`, strings.Join(nuRaw, ", "), strings.Join(uniCols, ", "), strings.Join(allUniConds, " AND ")))

	// ─── headline (computed over `visits`) ──────────────
	hCols := "pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, scroll_sum, scroll_count, visible_sum, visible_count, visitors_hll"
	// * The typed empty arms (hTyped, dTyped and the literals below) give every UNION its column
	// * types — bigint counts, float8 sums, hll sketches — so the cross-visit sums are float8, not
	// * numeric, exactly as every per-card query's own types are (spec §3.2). They used to be
	// * `SELECT … FROM dashboard_daily/dimension_daily/dashboard_hourly WHERE false`; those tables
	// * were retired (PUL-17 Phase 2), so the types are spelled out instead — the same types the
	// * tables declared.
	hTyped := "NULL::bigint AS pageviews, NULL::bigint AS visits, NULL::bigint AS bounce_visits, NULL::float8 AS duration_sum, NULL::bigint AS duration_measured_visits, NULL::float8 AS scroll_sum, NULL::bigint AS scroll_count, NULL::float8 AS visible_sum, NULL::bigint AS visible_count, NULL::hll AS visitors_hll"
	ctes = append(ctes, fmt.Sprintf(`h_today AS (
		SELECT COALESCE(SUM(event_count), 0) AS pageviews, COUNT(*) AS visits,
			COUNT(*) FILTER (WHERE event_count = 1) AS bounce_visits,
			COALESCE(SUM(duration) FILTER (WHERE has_duration_signal), 0) AS duration_sum,
			COUNT(*) FILTER (WHERE has_duration_signal) AS duration_measured_visits,
			COALESCE(SUM(avg_scroll_depth) FILTER (WHERE avg_scroll_depth IS NOT NULL), 0) AS scroll_sum,
			COUNT(avg_scroll_depth) AS scroll_count,
			COALESCE(SUM(avg_visible_duration) FILTER (WHERE avg_visible_duration IS NOT NULL), 0) AS visible_sum,
			COUNT(avg_visible_duration) AS visible_count,
			%s AS visitors_hll
		FROM visits
	)`, HLLAddAggExpr("vkey")))
	ctes = append(ctes, fmt.Sprintf(`h_out AS (
		SELECT COALESCE(SUM(pageviews), 0) AS pageviews, %s AS visitors,
			SUM(bounce_visits)::float / NULLIF(SUM(visits), 0) * 100 AS bounce_rate,
			SUM(duration_sum) / NULLIF(SUM(duration_measured_visits), 0) AS avg_duration,
			SUM(scroll_sum) / NULLIF(SUM(scroll_count), 0) AS avg_scroll_depth,
			SUM(visible_sum) / NULLIF(SUM(visible_count), 0) AS avg_visible_duration,
			COALESCE(SUM(bounce_visits), 0) AS bounce_visits,
			COALESCE(SUM(duration_measured_visits), 0) AS duration_measured_visits,
			COALESCE(SUM(visits), 0) AS visits
		FROM (SELECT %s WHERE false
			UNION ALL SELECT %s FROM h_today) combined
	)`, HLLCardinalityExpr("visitors_hll"), hTyped, hCols))

	// ─── hourly series (one row per site-local hour) ──────────────────────────────
	ctes = append(ctes, `s_sh AS (
		SELECT first_hour AS hour, sno, event_count, duration, has_duration_signal, avg_scroll_depth, avg_visible_duration
		FROM visits WHERE uni_hour
		UNION ALL
		SELECT m.hour, any_value(m.sno), COUNT(*), SUM(m.page_time), BOOL_OR(m.page_time IS NOT NULL), AVG(m.scroll_depth), AVG(m.visible_duration)
		FROM nu m WHERE NOT m.uni_hour
		GROUP BY m.hour, m.vid
	)`)
	ctes = append(ctes, `s_today AS (
		SELECT hour AS bucket, COALESCE(SUM(event_count), 0) AS pageviews, COUNT(*) AS visits,
			COUNT(*) FILTER (WHERE event_count = 1) AS bounce_visits,
			COALESCE(SUM(duration) FILTER (WHERE has_duration_signal), 0) AS duration_sum,
			COUNT(*) FILTER (WHERE has_duration_signal) AS duration_measured_visits,
			COALESCE(SUM(avg_scroll_depth) FILTER (WHERE avg_scroll_depth IS NOT NULL), 0) AS scroll_sum,
			COUNT(avg_scroll_depth) AS scroll_count,
			COALESCE(SUM(avg_visible_duration) FILTER (WHERE avg_visible_duration IS NOT NULL), 0) AS visible_sum,
			COUNT(avg_visible_duration) AS visible_count,
			COUNT(DISTINCT sno) AS visitors
		FROM s_sh GROUP BY hour
	)`)
	sCols := "bucket, pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, scroll_sum, scroll_count, visible_sum, visible_count, visitors"
	ctes = append(ctes, fmt.Sprintf(`s_out AS (
		SELECT hs.hour AS date, COALESCE(s.pageviews, 0) AS pageviews, COALESCE(s.visitors, 0) AS visitors, s.visits,
			s.bounce_rate, s.avg_duration, s.avg_scroll_depth, s.avg_visible_duration
		FROM (SELECT generate_series(DATE_TRUNC('hour', $2 AT TIME ZONE $4),
			DATE_TRUNC('hour', LEAST($5, NOW()) AT TIME ZONE $4), '1 hour'::interval) AS hour) hs
		LEFT JOIN (
			SELECT bucket, SUM(pageviews)::bigint AS pageviews, SUM(visitors)::bigint AS visitors, SUM(visits) AS visits,
				SUM(bounce_visits)::float / NULLIF(SUM(visits), 0) * 100 AS bounce_rate,
				SUM(duration_sum) / NULLIF(SUM(duration_measured_visits), 0) AS avg_duration,
				SUM(scroll_sum) / NULLIF(SUM(scroll_count), 0) AS avg_scroll_depth,
				SUM(visible_sum) / NULLIF(SUM(visible_count), 0) AS avg_visible_duration
			FROM (SELECT NULL::timestamp AS bucket, NULL::bigint AS pageviews, NULL::bigint AS visits, NULL::bigint AS bounce_visits,
					NULL::float8 AS duration_sum, NULL::bigint AS duration_measured_visits, NULL::float8 AS scroll_sum, NULL::bigint AS scroll_count,
					NULL::float8 AS visible_sum, NULL::bigint AS visible_count, NULL::bigint AS visitors
				WHERE false
				UNION ALL SELECT %s FROM s_today) x
			GROUP BY bucket) s ON s.bucket = hs.hour
	)`, sCols))

	// ─── standard dimensions: uniform visits in ONE pass over `visits` (spec §6.4 backlog item 4:
	// the twelve separate per-dimension scans merged into a single LATERAL unnest, mirroring
	// nu_slice's own technique below for the non-uniform case) — everything else from one scan
	// of `nu` (spec §3.3) ──────────────────────────────────────────────────────────────────────
	dCols := "value, parent, pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, visitors_hll"
	dTyped := "NULL::text AS value, NULL::text AS parent, NULL::bigint AS pageviews, NULL::bigint AS visits, NULL::bigint AS bounce_visits, NULL::float8 AS duration_sum, NULL::bigint AS duration_measured_visits, NULL::hll AS visitors_hll"
	var uniformValuesRows []string
	for _, d := range todaySinglePassDims {
		uniformValuesRows = append(uniformValuesRows, fmt.Sprintf(`('%s', CASE WHEN v.uni_%s THEN %s END, %s, v.uni_%s)`,
			d.key, d.key, d.valueExpr("v"), d.parentExpr("v"), d.key))
	}
	ctes = append(ctes, fmt.Sprintf(`v_slice AS (
		SELECT x.dim, x.value, x.parent, v.event_count, v.has_duration_signal, v.duration, v.vkey
		FROM visits v CROSS JOIN LATERAL (VALUES
			%s
		) x(dim, value, parent, need)
		WHERE x.need
	)`, strings.Join(uniformValuesRows, ",\n\t\t\t")))
	uniformPart := fmt.Sprintf(`SELECT dim, value, parent,
			SUM(event_count)::bigint AS pageviews, COUNT(*) AS visits,
			COUNT(*) FILTER (WHERE event_count = 1) AS bounce_visits,
			COALESCE(SUM(duration) FILTER (WHERE has_duration_signal), 0) AS duration_sum,
			COUNT(*) FILTER (WHERE has_duration_signal) AS duration_measured_visits,
			%s AS visitors_hll
		FROM v_slice
		GROUP BY dim, value, parent`, HLLAddAggExpr("vkey"))
	var valuesRows []string
	for _, d := range todaySinglePassDims {
		pm := d.parentExpr("n")
		valuesRows = append(valuesRows, fmt.Sprintf(`('%s', CASE WHEN NOT n.uni_%s THEN %s END, %s, NOT n.uni_%s)`,
			d.key, d.key, d.valueExpr("n"), pm, d.key))
	}
	ctes = append(ctes, fmt.Sprintf(`nu_slice AS (
		SELECT x.dim, x.value, x.parent, n.vid, MIN(n.visitor_id) AS mv, COUNT(*) AS cnt, any_value(n.session_id) AS sid,
			any_value(n.v_event_count) AS ec, any_value(n.v_duration) AS dur, any_value(n.v_sig) AS sig
		FROM nu n CROSS JOIN LATERAL (VALUES
			%s
		) x(dim, value, parent, need)
		WHERE x.need
		GROUP BY x.dim, x.value, x.parent, n.vid
	)`, strings.Join(valuesRows, ",\n\t\t\t")))
	nonUniformPart := fmt.Sprintf(`SELECT x.dim, x.value, x.parent,
			SUM(x.cnt)::bigint AS pageviews, COUNT(*) AS visits,
			COUNT(*) FILTER (WHERE x.ec = 1) AS bounce_visits,
			COALESCE(SUM(x.dur) FILTER (WHERE x.sig), 0) AS duration_sum,
			COUNT(*) FILTER (WHERE x.sig) AS duration_measured_visits,
			%s AS visitors_hll
		FROM nu_slice x
		GROUP BY x.dim, x.value, x.parent`, HLLAddAggExpr("COALESCE(x.mv, x.sid)"))
	ctes = append(ctes, "dim_today AS (\n\t\t"+uniformPart+"\n\t\tUNION ALL\n\t\t"+nonUniformPart+"\n\t)")
	ctes = append(ctes, fmt.Sprintf(`dim_out AS (
		SELECT dim, value, parent, SUM(pageviews)::bigint AS pageviews, %s AS visitors,
			SUM(bounce_visits)::float / NULLIF(SUM(visits), 0) * 100 AS bounce_rate,
			SUM(duration_sum) / NULLIF(SUM(duration_measured_visits), 0) AS avg_duration
		FROM (SELECT ''::text AS dim, %s WHERE false
			UNION ALL SELECT dim, %s FROM dim_today) c
		GROUP BY dim, value, parent
	)`, HLLCardinalityExpr("visitors_hll"), dTyped, dCols))

	// ─── pages: rank on plain row counts; HLL only for the candidate set (two-phase,
	// rollupDimensionBreakdownRanked's own argument) ──────────────────────────────────────────
	ctes = append(ctes, `pg_cheap AS (SELECT path, COUNT(*)::bigint AS pageviews FROM marks_narrow WHERE is_pv GROUP BY path)`)
	// 🔴 GREATEST($6, 1) - 1, never a bare $6 - 1: limit=0 would otherwise bind OFFSET -1, which
	// Postgres rejects outright ("OFFSET must not be negative") instead of degrading. Flooring the
	// limit at 1 before subtracting makes limit=0 read OFFSET 0 (the single highest-ranked row) —
	// it degrades to a one-row boundary instead of erroring, the same shape as the per-card
	// boundary query's own COALESCE(..., 0) escape hatch (rollupDimensionBreakdownTwoPhase's
	// `WHERE rn = $p` simply matches nothing when $p is 0, likewise falling through to its
	// COALESCE default rather than failing).
	ctes = append(ctes, `pg_cand AS (SELECT path FROM pg_cheap WHERE pageviews >= COALESCE((SELECT pageviews FROM pg_cheap ORDER BY pageviews DESC LIMIT 1 OFFSET (GREATEST($6, 1) - 1)), 0))`)
	ctes = append(ctes, fmt.Sprintf(`pg_today AS (
		SELECT x.path AS value, ''::text AS parent, SUM(x.cnt)::bigint AS pageviews, COUNT(*) AS visits,
			COUNT(*) FILTER (WHERE v.event_count = 1) AS bounce_visits,
			COALESCE(SUM(v.duration) FILTER (WHERE v.has_duration_signal), 0) AS duration_sum,
			COUNT(*) FILTER (WHERE v.has_duration_signal) AS duration_measured_visits,
			%s AS visitors_hll
		FROM (SELECT m.path, m.vid, MIN(m.visitor_id) AS mv, COUNT(*) AS cnt
			FROM marks_narrow m WHERE m.is_pv AND m.path IN (SELECT path FROM pg_cand)
			GROUP BY m.path, m.vid) x
		JOIN visits v ON v.vid = x.vid
		GROUP BY x.path
	)`, HLLAddAggExpr("COALESCE(x.mv, v.session_id)")))
	ctes = append(ctes, fmt.Sprintf(`pg_out AS (
		SELECT value AS path, SUM(pageviews)::bigint AS pageviews, %s AS visitors,
			SUM(bounce_visits)::float / NULLIF(SUM(visits), 0) * 100 AS bounce_rate,
			SUM(duration_sum) / NULLIF(SUM(duration_measured_visits), 0) AS avg_duration
		FROM (SELECT %s WHERE false UNION ALL SELECT %s FROM pg_today) c
		GROUP BY value, parent
	)`, HLLCardinalityExpr("visitors_hll"), dTyped, dCols))

	// ─── entry / exit the visit's own first/last pageview ────────
	for _, ee := range []struct{ name, col string }{{"entry", "entry_path"}, {"exit", "exit_path"}} {
		ctes = append(ctes, fmt.Sprintf(`%s_cheap AS (SELECT %s AS value, COUNT(*)::bigint AS visits FROM visits GROUP BY %s)`, ee.name, ee.col, ee.col))
		// Same GREATEST($6, 1) - 1 floor as pg_cand above, same reason: limit=0 must degrade to a
		// one-row boundary, never bind a negative OFFSET.
		ctes = append(ctes, fmt.Sprintf(`%s_cand AS (SELECT value FROM %s_cheap WHERE visits >= COALESCE((SELECT visits FROM %s_cheap ORDER BY visits DESC LIMIT 1 OFFSET (GREATEST($6, 1) - 1)), 0))`, ee.name, ee.name, ee.name))
		ctes = append(ctes, fmt.Sprintf(`%s_out AS (
			SELECT value AS path, SUM(visits)::bigint AS visits, %s AS visitors
			FROM (SELECT NULL::text AS value, NULL::bigint AS visits, NULL::hll AS visitors_hll WHERE false
				UNION ALL
				SELECT %s, COUNT(*), %s FROM visits WHERE %s IN (SELECT value FROM %s_cand) GROUP BY %s) c
			GROUP BY value
		)`, ee.name, HLLCardinalityExpr("visitors_hll"), ee.col, HLLAddAggExpr("vkey"), ee.col, ee.name, ee.col))
	}

	// ─── campaigns any utm event; a pageview belongs to its own
	// visit, any other event by time span ─────────────────────────────────────────────────────
	ctes = append(ctes, `c_slice AS (
		SELECT utm_source, utm_medium, utm_campaign, utm_term, utm_content, session_id, vid,
			COALESCE(MIN(visitor_id), session_id) AS vkey, COUNT(*) AS slice_pageviews
		FROM (
			SELECT m.utm_source, COALESCE(m.utm_medium, '') AS utm_medium, COALESCE(m.utm_campaign, '') AS utm_campaign,
				COALESCE(m.utm_term, '') AS utm_term, COALESCE(m.utm_content, '') AS utm_content, m.session_id, m.vid, m.visitor_id
			FROM marks_narrow m WHERE m.is_pv AND m.utm_source IS NOT NULL AND m.utm_source != ''
			UNION ALL
			SELECT m.utm_source, COALESCE(m.utm_medium, ''), COALESCE(m.utm_campaign, ''),
				COALESCE(m.utm_term, ''), COALESCE(m.utm_content, ''), m.session_id, v.vid, m.visitor_id
			FROM marks_narrow m LEFT JOIN visits v ON v.session_id = m.session_id AND m.timestamp BETWEEN v.t0 AND v.t1
			WHERE NOT m.is_pv AND m.utm_source IS NOT NULL AND m.utm_source != ''
		) e
		GROUP BY 1, 2, 3, 4, 5, session_id, vid
	)`)
	ctes = append(ctes, fmt.Sprintf(`c_today AS (
		SELECT sl.utm_source AS value,
			sl.utm_medium || E'\x1f' || sl.utm_campaign || E'\x1f' || sl.utm_term || E'\x1f' || sl.utm_content AS parent,
			SUM(sl.slice_pageviews)::bigint AS pageviews, COUNT(v.vid) AS visits,
			COUNT(*) FILTER (WHERE v.event_count = 1) AS bounce_visits,
			COALESCE(SUM(v.duration) FILTER (WHERE v.has_duration_signal), 0) AS duration_sum,
			COUNT(*) FILTER (WHERE v.has_duration_signal) AS duration_measured_visits,
			%s AS visitors_hll
		FROM c_slice sl LEFT JOIN visits v ON v.vid = sl.vid
		GROUP BY 1, 2
	)`, HLLAddAggExpr("sl.vkey")))
	ctes = append(ctes, fmt.Sprintf(`c_out AS (
		SELECT value AS utm_source, split_part(parent, E'\x1f', 1) AS utm_medium, split_part(parent, E'\x1f', 2) AS utm_campaign,
			split_part(parent, E'\x1f', 3) AS utm_term, split_part(parent, E'\x1f', 4) AS utm_content,
			%s AS visitors, SUM(pageviews)::bigint AS pageviews,
			SUM(bounce_visits)::float / NULLIF(SUM(visits), 0) * 100 AS bounce_rate,
			SUM(duration_sum) / NULLIF(SUM(duration_measured_visits), 0) AS avg_duration
		FROM (SELECT %s WHERE false UNION ALL SELECT %s FROM c_today) combined
		GROUP BY value, parent
	)`, HLLCardinalityExpr("visitors_hll"), dTyped, dCols))

	// ─── goals SESSION grain, not visit grain ────────────────────────
	ctes = append(ctes, fmt.Sprintf(`g_out AS (
		SELECT n.event_name, n.count::int AS count, n.visitors::int AS visitors, g.name AS display_name
		FROM (SELECT event_name, SUM(cnt)::bigint AS count, %s AS visitors
			FROM (SELECT NULL::text AS event_name, NULL::bigint AS cnt, NULL::hll AS visitors_hll WHERE false
				UNION ALL
				SELECT event_name, SUM(cnt)::bigint, %s
				FROM (SELECT event_name, session_id, COALESCE(MIN(visitor_id), session_id) AS vkey, COUNT(*) AS cnt
					FROM marks WHERE NOT is_pv GROUP BY event_name, session_id) ps
				GROUP BY event_name) x
			GROUP BY event_name) n
		LEFT JOIN goals g ON g.site_id = $1 AND g.event_name = n.event_name
	)`, HLLCardinalityExpr("visitors_hll"), HLLAddAggExpr("vkey")))

	// ─── scroll depth its OWN population and its OWN visit marking ──
	ctes = append(ctes, fmt.Sprintf(`sc_out AS (
		SELECT COALESCE(SUM(scroll_25), 0) AS scroll_25, COALESCE(SUM(scroll_50), 0) AS scroll_50, COALESCE(SUM(scroll_75), 0) AS scroll_75,
			COALESCE(SUM(scroll_100), 0) AS scroll_100, COALESCE(SUM(scroll_total), 0) AS total_sessions
		FROM (SELECT NULL::bigint AS scroll_25, NULL::bigint AS scroll_50, NULL::bigint AS scroll_75, NULL::bigint AS scroll_100, NULL::bigint AS scroll_total WHERE false
			UNION ALL
			SELECT COUNT(*) FILTER (WHERE max_depth >= 25), COUNT(*) FILTER (WHERE max_depth >= 50),
				COUNT(*) FILTER (WHERE max_depth >= 75), COUNT(*) FILTER (WHERE max_depth >= 100), COUNT(*)
			FROM (SELECT svid, MAX(scroll_depth) AS max_depth
				FROM (SELECT scroll_depth,
						SUM(CASE WHEN %s THEN 1 ELSE 0 END)
							OVER (ORDER BY session_id %s, timestamp, id ROWS UNBOUNDED PRECEDING) AS svid
					FROM (SELECT session_id, timestamp, id, scroll_depth,
							LAG(timestamp) OVER (PARTITION BY session_id %s ORDER BY timestamp, id) AS prev_ts
						FROM marks_narrow WHERE scroll_depth IS NOT NULL) o) mk
				GROUP BY svid) sm) combined
	)`, VisitBoundaryPredicate, C, C))

	// ─── tagged result set ────────────────────────────────────────────────────────────────────
	const T = "NULL::text"
	var sel []string
	sel = append(sel, fmt.Sprintf(`SELECT 'headline'::text AS card, 1::bigint AS ord, %[1]s AS k1, %[1]s AS k2, %[1]s AS k3, %[1]s AS k4, %[1]s AS k5, NULL::timestamp AS ts,
		pageviews::bigint AS n1, visitors AS n2, bounce_visits::bigint AS n3, duration_measured_visits::bigint AS n4, visits::bigint AS n5,
		bounce_rate AS f1, avg_duration AS f2, avg_scroll_depth AS f3, avg_visible_duration AS f4 FROM h_out`, T))
	sel = append(sel, fmt.Sprintf(`SELECT 'series', ROW_NUMBER() OVER (ORDER BY date), %[1]s, %[1]s, %[1]s, %[1]s, %[1]s, date, pageviews, visitors, visits::bigint, NULL, NULL,
		bounce_rate, avg_duration, avg_scroll_depth, avg_visible_duration FROM s_out`, T))
	// series_day: a pure period=today request spans exactly one calendar day, so the
	// day-interval series is a single bucket — this card's whole row IS the headline's own
	// numbers (not a second SQL shape), with DailyStat's "no data → NULL, never zero" rule
	// applied the way GetTimeSeriesStats' day branch applies it (visitors > 0 gates every rate
	// AND the nullable Visits field; see spec §3.4 row 3b).
	sel = append(sel, fmt.Sprintf(`SELECT 'series_day', 1::bigint, %[1]s, %[1]s, %[1]s, %[1]s, %[1]s,
		(DATE_TRUNC('day', $2 AT TIME ZONE $4))::timestamp,
		pageviews::bigint, visitors, CASE WHEN visitors > 0 THEN visits END::bigint, NULL, NULL,
		CASE WHEN visitors > 0 THEN bounce_rate END, CASE WHEN visitors > 0 THEN avg_duration END,
		CASE WHEN visitors > 0 THEN avg_scroll_depth END, CASE WHEN visitors > 0 THEN avg_visible_duration END
		FROM h_out`, T))

	for _, d := range todaySinglePassDims {
		if d.special == "language_group" {
			sel = append(sel, `SELECT 'language_group', ROW_NUMBER() OVER (ORDER BY value), value, NULL::text, NULL::text, NULL::text, NULL::text, NULL::timestamp,
				pageviews, visitors, NULL::bigint, NULL::bigint, NULL::bigint, bounce_rate, avg_duration, NULL::float8, NULL::float8
				FROM dim_out WHERE dim = 'language_group'`)
			continue
		}
		hide := ""
		// PULSE-236: collation-exact tie-break keys for the ORDER BY only (never the SELECT list,
		// where `value`/`parent` are read back uncollated) -- COLLATE "C" matches the ClickHouse
		// engine's byte-order String comparison, so a tie group straddling the limit boundary keeps
		// the identical member under both engines.
		keys := `value COLLATE "C"`
		k2 := T
		if d.parentCol != "" {
			keys = `value COLLATE "C", parent COLLATE "C"`
			k2 = "parent"
		}
		if d.hide {
			hide = " AND (NOT $9 OR (value NOT IN ('Unknown', '')"
			if d.parentCol != "" {
				hide += " AND parent NOT IN ('Unknown', '')"
			}
			hide += "))"
		}
		limitClause := ""
		if d.limitParam != "" {
			limitClause = "WHERE rn <= " + d.limitParam
		}
		sel = append(sel, fmt.Sprintf(`SELECT * FROM (SELECT '%s', ROW_NUMBER() OVER (ORDER BY %s, %s) AS rn, value, %s, NULL::text, NULL::text, NULL::text, NULL::timestamp,
			pageviews, visitors, NULL::bigint, NULL::bigint, NULL::bigint, bounce_rate, avg_duration, NULL::float8, NULL::float8
			FROM dim_out WHERE dim = '%s'%s) z %s`,
			d.key, todaySinglePassDimOrderBy, keys, k2, d.key, hide, limitClause))
		if d.key == "language" {
			sel = append(sel, `SELECT 'language_all', ROW_NUMBER() OVER (ORDER BY value), value, NULL::text, NULL::text, NULL::text, NULL::text, NULL::timestamp,
				pageviews, visitors, NULL::bigint, NULL::bigint, NULL::bigint, bounce_rate, avg_duration, NULL::float8, NULL::float8
				FROM dim_out WHERE dim = 'language'`)
		}
	}

	// PULSE-236: `path`/`utm_*`/`event_name` below carry COLLATE "C" in their ORDER BY position
	// only -- the SELECT list's own `path`/`utm_source`/etc. (the actual row data) stay uncollated.
	sel = append(sel, `SELECT * FROM (SELECT 'page', ROW_NUMBER() OVER (ORDER BY pageviews DESC, visitors DESC, path COLLATE "C") AS rn, path, NULL::text, NULL::text, NULL::text, NULL::text, NULL::timestamp,
		pageviews, visitors, NULL::bigint, NULL::bigint, NULL::bigint, bounce_rate, avg_duration, NULL::float8, NULL::float8
		FROM pg_out) z WHERE rn <= $6`)

	for _, name := range []string{"entry", "exit"} {
		sel = append(sel, fmt.Sprintf(`SELECT * FROM (SELECT '%s', ROW_NUMBER() OVER (ORDER BY visits DESC, path COLLATE "C") AS rn, path, NULL::text, NULL::text, NULL::text, NULL::text, NULL::timestamp,
			visits, visitors, NULL::bigint, NULL::bigint, NULL::bigint, NULL::float8, NULL::float8, NULL::float8, NULL::float8
			FROM %s_out) z WHERE rn <= $6`, name, name))
	}

	sel = append(sel, `SELECT * FROM (SELECT 'campaign', ROW_NUMBER() OVER (ORDER BY visitors DESC, utm_source COLLATE "C", utm_medium COLLATE "C", utm_campaign COLLATE "C", utm_term COLLATE "C", utm_content COLLATE "C") AS rn,
		utm_source, utm_medium, utm_campaign, utm_term, utm_content, NULL::timestamp,
		visitors, pageviews, NULL::bigint, NULL::bigint, NULL::bigint, bounce_rate, avg_duration, NULL::float8, NULL::float8
		FROM c_out) z WHERE rn <= $6`)

	sel = append(sel, `SELECT * FROM (SELECT 'goal', ROW_NUMBER() OVER (ORDER BY count DESC, event_name COLLATE "C") AS rn, event_name, display_name, NULL::text, NULL::text, NULL::text, NULL::timestamp,
		count, visitors, NULL::bigint, NULL::bigint, NULL::bigint, NULL::float8, NULL::float8, NULL::float8, NULL::float8
		FROM g_out) z WHERE rn <= $8`)

	sel = append(sel, `SELECT 'scroll', 1::bigint, NULL::text, NULL::text, NULL::text, NULL::text, NULL::text, NULL::timestamp,
		scroll_25::bigint, scroll_50::bigint, scroll_75::bigint, scroll_100::bigint, total_sessions::bigint, NULL::float8, NULL::float8, NULL::float8, NULL::float8
		FROM sc_out`)

	return "WITH " + strings.Join(ctes, ",\n") +
		"\nSELECT * FROM (\n" + strings.Join(sel, "\nUNION ALL\n") + "\n) t(card, ord, k1, k2, k3, k4, k5, ts, n1, n2, n3, n4, n5, f1, f2, f3, f4)\nORDER BY card, ord"
}

// todaySinglePassSQL is the complete statement — a pure function of the bind parameters ($1
// siteID, $2 startDate, $3 endDate, $4 tz, $5 seriesEnd, $6 limit, $7 countryLimit, $8 goalsLimit,
// $9 hideUnknownLocations) and of CERBERUS_HOLDS_VISIBILITY, which NewClient applies after package
// init; so it is rendered per call rather than frozen at init (holds_visibility.go).
func todaySinglePassSQL() string { return buildTodaySinglePassQuery() }
