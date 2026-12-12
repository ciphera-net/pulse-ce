package database

import "github.com/ciphera/pulse-backend/internal/analytics/chevents"

// ─── The Pages table on ClickHouse, raw arm (PULSE-236 B1, plan §9.1) ──────────────────────────
//
// The raw ClickHouse answer to GetPagesTable for a range the per-day state cannot serve (today
// before its open-day state exists, a range with an ineligible day, and every FILTERED range).
// It reuses the dashboard build's first stage only — ch_marks, the one stage that reads
// pulse.events (buildCHMarksSQL's own doc comment) — because every Pages-table column is a
// per-pageview or per-visit fact ch_marks already carries:
//
//   - pageviews / visitors: GetPagesTable's `slice` → `vis` exactly: per (path, visit) the
//     visitor key is coalesce(min(visitor_id), session_id), counted distinct per path; `vid` is
//     ch_marks' (session_id, visit number), the Postgres statement's (session_id, visit_no).
//   - entries / exits: `is_first` / `is_last` are the Postgres `seq_in_visit = 1` /
//     `seq_in_visit = visit_len` tests (both are the same > 1800 s gap rule over pageviews only;
//     ch_marks' window partitions by is_pv like the Postgres window sees only pageviews).
//   - entry bounce: `is_first AND is_last` on ONE pageview is a one-pageview visit, the Postgres
//     `seq_in_visit = 1 AND visit_len = 1`.
//   - time on page / scroll: Σ and count of the non-NULL `page_time` (chPageTimeExpr, the twin of
//     PageTimeExpr) and `scroll_depth`, so AVG skips NULLs exactly as Postgres AVG does.
//
// Ratios are NULL, never 0, where their denominator is 0 (PageTableRow's F11 contract). The
// final order adds `path` as the last tie-break (plan §4.2.6). Columns are in scanPageTableRows'
// order, so the Postgres scanner reads this result unchanged.
//
// Filters: filterWhere is spliced into ch_marks' `ev` exactly as the filtered dashboard build
// splices it — a row filter over every event, which for pageview rows is the same predicate the
// Postgres statement applies in `ordered_events`. The Pages table has no entry/exit
// qualification population (no session scope): its entries and exits are cut over the filtered
// rows, as in Postgres.

// PagesTableClickHouseSetupSQL is the one setup stage the Pages table needs: ch_marks with
// filterWhere spliced in ("" for an unfiltered range). Same named parameters as the dashboard's
// own first stage.
func PagesTableClickHouseSetupSQL(filterWhere string) []string {
	return chMarksStages(chevents.Current(), filterWhere)
}

// PagesTableClickHouseDropSQL drops the two temporary tables PagesTableClickHouseSetupSQL creates.
var PagesTableClickHouseDropSQL = []string{"DROP TEMPORARY TABLE IF EXISTS ch_marks", "DROP TEMPORARY TABLE IF EXISTS ch_src"}

// PagesTableClickHouseSQL is the final statement over ch_marks. Named parameter:
// {pages_table_limit:UInt32}.
const PagesTableClickHouseSQL = `WITH slice AS (
		SELECT path, vid, coalesce(min(visitor_id), any(session_id)) AS vk, count() AS cnt
		FROM ch_marks WHERE is_pv
		GROUP BY path, vid
	),
	vis AS (
		SELECT path, sum(cnt) AS pv, uniqExact(vk) AS vis FROM slice GROUP BY path
	),
	pp AS (
		SELECT path,
			countIf(is_first) AS ent, countIf(is_last) AS ext, countIf(is_first AND is_last) AS eb,
			sum(toFloat64(coalesce(page_time, 0))) AS pts, count(page_time) AS ptm,
			sum(toFloat64(coalesce(scroll_depth, 0))) AS ss, count(scroll_depth) AS sm
		FROM ch_marks WHERE is_pv
		GROUP BY path
	)
	SELECT v.path AS path, toInt64(v.pv) AS pageviews, toInt64(v.vis) AS visitors,
		toInt64(p.ent) AS entries, toInt64(p.ext) AS exits,
		if(v.pv = 0, NULL, p.ext / v.pv * 100) AS exit_rate,
		if(p.ptm = 0, NULL, p.pts / p.ptm) AS avg_time_on_page,
		if(p.ent = 0, NULL, p.eb / p.ent * 100) AS entry_bounce_rate,
		if(p.sm = 0, NULL, p.ss / p.sm) AS avg_scroll_depth
	FROM vis v INNER JOIN pp p ON p.path = v.path
	ORDER BY pageviews DESC, visitors DESC, path
	LIMIT {pages_table_limit:UInt32}`

// ScanPagesTableRows reads a ClickHouse Pages-table result (PagesTableClickHouseSQL or
// daystate.MergePagesTableSQL — same column order) with the Postgres scanner, so the three
// sources cannot produce two different row shapes.
var ScanPagesTableRows = scanPageTableRows
