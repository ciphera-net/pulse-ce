package daystate

import (
	"fmt"
	"strings"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── Imported history merged into per-day state reads (PUL-17, Phase 2) ────────────────────────
//
// Design: an internal note §4.4 ("the state read's
// final stage merges the same imported aggregates before ranking") and its as-built section. Each
// statement here is its native twin in merge.go with the request's imported rows — read from its
// ready generation by database.ImportedCHFamilySQL, the SAME imported side the raw build's ch_imp
// uses — added by UNION ALL + GROUP BY before any ranking or limit (rule 5). Imported rows never
// enter ds_*, emit no ds_dirty marker and need no builder change.
//
// 🔴 NONE OF THESE IS REGISTERED IN DefHash, on purpose (merge.go's MergeAllDimsSQL and
// MergeSeriesWeekSQL precedent, TestReadOnlyMergeTemplatesStayOutOfDefHash): they are read-only
// over columns the schema (hashed in full) already defines, and registering a template changes
// DefHash, which makes every built day of every site ineligible until the builder has rebuilt them
// all — the coordination point the design's §4.4 warned about. TestImportedMergeTemplatesStayOutOfDefHash
// pins it. The native statements are untouched: a request whose card merges nothing runs exactly
// the text it ran before.
//
// Named parameters beyond merge.go's contract: database.ImportedCHParams' {imp_id:UUID},
// {imp_gen:UUID}, {imp_from:Date32}, {imp_through:Date32}, {imp_families:Array(String)}, with
// {site_id:UUID} and {hide_unknown:UInt8} shared.

// importedDimFamilies are the standard dimensions an import can supply (the raw build's
// ch_dim_merged list); timezone and language_group never merge.
var importedDimFamilies = []string{"referrer", "channel", "country", "city", "region", "language", "browser", "os", "device", "screen_resolution"}

// IsImportedDimFamily reports whether a standard dimension can merge imported rows.
func IsImportedDimFamily(dim string) bool {
	for _, d := range importedDimFamilies {
		if d == dim {
			return true
		}
	}
	return false
}

// MergeDimImportedSQL is MergeDimSQL with dimKey's imported rows merged: the same exact
// three-phase pruning, generalised to merged visitors. Its cheap ranking bound is
// native pageviews + imported visitors: a key's merged visitors (native exact visitors + imported
// visitors) never exceeds it, because ds_dim's native visitors never exceed its native pageviews
// (MergeDimSQL's own invariant). The proof MergeDimSQL gives then holds unchanged: V_N, the least
// merged visitors among the K keys with the largest bound, is at most the true K-th largest merged
// visitors, and every key with a bound below V_N has merged visitors below it too, so `winners` is
// an exact superset of the merged top-K, ties included. The imported side's own pageviews are not
// the bound: a source that does not measure a dimension's pageviews stores NULL, which adds 0, while
// its visitors still count. The measured columns (bounce rate, duration) stay native: an
// imported-only key reads NULL (D2). The last two columns are the row's presence flags.
func MergeDimImportedSQL(dimKey string, hideUnknown bool) string {
	hide := ""
	if hideUnknown {
		parentClause := ""
		if dimKey == "city" || dimKey == "region" {
			parentClause = " AND parent NOT IN ('Unknown', '')"
		}
		hide = fmt.Sprintf(" AND ({hide_unknown:UInt8} = 0 OR (value NOT IN ('Unknown', '')%s))", parentClause)
	}
	return fmt.Sprintf(`WITH cur AS (
			SELECT d.* FROM %[1]s d
			INNER JOIN %[2]s m ON m.day = d.day AND m.generation = d.generation
			WHERE d.dim = '%[3]s'
		),
		cheap AS (
			SELECT value, parent,
				coalesce(sum(pageviews), 0) AS pageviews,
				sum(bounce_visits) AS bounce_visits, sum(visits) AS visits,
				sum(duration_sum) AS duration_sum, sum(duration_measured_visits) AS duration_measured_visits
			FROM cur
			GROUP BY value, parent
			HAVING true%[4]s
		),
		imp AS (
			SELECT k1 AS value, k2 AS parent, pageviews AS ipv, visitors AS ivis FROM (%[5]s)
		),
		keys AS (
			SELECT value, parent, sum(npv) AS npv, sum(ipv) AS ipv, sum(ivis) AS ivis,
				sum(bv) AS bv, sum(vs) AS vs, sum(ds) AS ds, sum(dm) AS dm,
				max(is_n) AS is_n, max(is_i) AS is_i
			FROM (
				SELECT value, parent, toInt64(pageviews) AS npv, toInt64(0) AS ipv, toInt64(0) AS ivis,
					toInt64(bounce_visits) AS bv, toInt64(visits) AS vs, toFloat64(duration_sum) AS ds,
					toInt64(duration_measured_visits) AS dm, toUInt8(1) AS is_n, toUInt8(0) AS is_i
				FROM cheap
				UNION ALL
				SELECT value, parent, toInt64(0), ipv, ivis, toInt64(0), toInt64(0), toFloat64(0), toInt64(0), toUInt8(0), toUInt8(1)
				FROM imp
			) u
			GROUP BY value, parent
		),
		topk AS (
			SELECT value, parent FROM keys ORDER BY npv + ivis DESC LIMIT {dim_limit:UInt32}
		),
		topn AS (
			SELECT cur.value AS value, cur.parent AS parent, uniqExactMerge(cur.visitors) AS visitors
			FROM cur INNER JOIN topk ON topk.value = cur.value AND topk.parent = cur.parent
			GROUP BY cur.value, cur.parent
		),
		thresh AS (
			SELECT coalesce(min(k.ivis + toInt64(n.visitors)), 0) AS v_n
			FROM topk t
			INNER JOIN keys k ON k.value = t.value AND k.parent = t.parent
			LEFT JOIN topn n ON n.value = t.value AND n.parent = t.parent
		),
		winners AS (
			SELECT k.value AS value, k.parent AS parent, k.npv AS npv, k.ipv AS ipv, k.ivis AS ivis,
				k.bv AS bv, k.vs AS vs, k.ds AS ds, k.dm AS dm, k.is_n AS is_n, k.is_i AS is_i
			FROM keys k CROSS JOIN thresh t
			WHERE k.npv + k.ivis >= t.v_n
		),
		nvis AS (
			SELECT cur.value AS value, cur.parent AS parent, uniqExactMerge(cur.visitors) AS visitors
			FROM cur INNER JOIN winners w ON w.value = cur.value AND w.parent = cur.parent
			GROUP BY cur.value, cur.parent
		)
		SELECT w.value AS value, w.parent AS parent,
			w.npv + w.ipv AS pageviews,
			toInt64(n.visitors) + w.ivis AS visitors,
			toFloat64(w.bv) / nullIf(toFloat64(w.vs), 0) * 100 AS bounce_rate,
			w.ds / nullIf(toFloat64(w.dm), 0) AS avg_duration,
			toUInt8(w.is_n = 0) AS no_native, w.is_i AS has_imported
		FROM winners w
		LEFT JOIN nvis n ON n.value = w.value AND n.parent = w.parent
		ORDER BY visitors DESC, pageviews DESC`,
		tierUnion("ds_dim", dimCols), pinnedGenerations(), dimKey, hide, database.ImportedCHFamilySQL(dimKey))
}

// MergeAllDimsImportedSQL is MergeAllDimsSQL with every merging dimension's imported rows added
// before the per-dimension ranking. A dimension not in {imp_families:Array(String)} gets no imported
// row, so its numbers are MergeAllDimsSQL's. Same parameters as MergeAllDimsSQL, plus the merge's.
func MergeAllDimsImportedSQL() string {
	var imp []string
	for _, f := range importedDimFamilies {
		imp = append(imp, fmt.Sprintf(`SELECT '%[1]s' AS dim, k1 AS value, k2 AS parent, pageviews AS ipv, visitors AS ivis
				FROM (%[2]s) WHERE has({imp_families:Array(String)}, '%[1]s')`, f, database.ImportedCHFamilySQL(f)))
	}
	return fmt.Sprintf(`WITH cur AS (
			SELECT d.* FROM %s d
			INNER JOIN %s m ON m.day = d.day AND m.generation = d.generation
		),
		nat AS (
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
		imp AS (
			%s
		),
		agg AS (
			SELECT dim, value, parent, sum(pv) AS pageviews, sum(vis) AS visitors,
				sum(bv) AS bounce_visits, sum(vs) AS visits, sum(ds) AS duration_sum, sum(dm) AS duration_measured_visits,
				toUInt8(max(is_n) = 0) AS no_native, max(is_i) AS has_imported
			FROM (
				SELECT dim, value, parent, toInt64(pageviews) AS pv, toInt64(visitors) AS vis, toInt64(bounce_visits) AS bv,
					toInt64(visits) AS vs, toFloat64(duration_sum) AS ds, toInt64(duration_measured_visits) AS dm,
					toUInt8(1) AS is_n, toUInt8(0) AS is_i
				FROM nat
				UNION ALL
				SELECT dim, value, parent, ipv, ivis, toInt64(0), toInt64(0), toFloat64(0), toInt64(0), toUInt8(0), toUInt8(1) FROM imp
			) u
			GROUP BY dim, value, parent
		),
		ranked AS (
			SELECT dim, value, parent, pageviews, visitors,
				toFloat64(bounce_visits) / nullIf(toFloat64(visits), 0) * 100 AS bounce_rate,
				duration_sum / nullIf(toFloat64(duration_measured_visits), 0) AS avg_duration,
				no_native, has_imported,
				row_number() OVER (PARTITION BY dim ORDER BY visitors DESC, pageviews DESC, value ASC, parent ASC) AS rn
			FROM agg
		)
		SELECT dim, value, parent, pageviews, visitors, bounce_rate, avg_duration, no_native, has_imported
		FROM ranked
		WHERE rn <= multiIf(dim IN {limit_dims:Array(String)} AND {dim_limit:UInt32} > 0, toUInt64({dim_limit:UInt32}),
			dim IN {country_dims:Array(String)} AND {country_limit:UInt32} > 0, toUInt64({country_limit:UInt32}),
			toUInt64(18446744073709551615))
		ORDER BY dim, rn`, tierUnion("ds_dim", dimCols), pinnedGenerations(), strings.Join(imp, "\n\t\t\tUNION ALL\n\t\t\t"))
}

// importedPathFamily is the seam family of a path kind.
func importedPathFamily(kind string) string {
	switch kind {
	case "entry":
		return "entry_page"
	case "exit":
		return "exit_page"
	}
	return "page"
}

// ImportedPathFamily is importedPathFamily, for the read path's Has check.
func ImportedPathFamily(kind string) string { return importedPathFamily(kind) }

// MergePathImportedSQL is MergePathSQL with kind's imported rows merged into BOTH phases: the
// cheap ranking column (pageviews for "page", visits for "entry"/"exit") adds the imported count,
// so an imported-only path the import ranks into the top N is a candidate, and the candidates'
// visitors add the imported visitors. Columns: MergePathSQL's, with native_visits (the native
// visit count a page's bounce rate divides by — imported visits never enter a rate, D2) before
// visitors, and the presence flags last.
func MergePathImportedSQL(kind string) string {
	rank, qrank := "npv + ipv", "k.npv + k.ipv"
	if kind != "page" {
		rank, qrank = "nvs + ivs", "k.nvs + k.ivs"
	}
	return fmt.Sprintf(`WITH cur AS (
			SELECT d.* FROM %[1]s d
			INNER JOIN %[2]s m ON m.day = d.day AND m.generation = d.generation
			WHERE d.kind = '%[3]s'
		),
		cheap AS (
			SELECT path, sum(pageviews) AS pageviews, sum(visits) AS visits,
				sum(bounce_visits) AS bounce_visits, sum(duration_sum) AS duration_sum,
				sum(duration_measured_visits) AS duration_measured_visits
			FROM cur GROUP BY path
		),
		imp AS (
			SELECT k1 AS path, pageviews AS ipv, visits AS ivs, visitors AS ivis FROM (%[4]s)
		),
		keys AS (
			SELECT path, sum(npv) AS npv, sum(nvs) AS nvs, sum(ipv) AS ipv, sum(ivs) AS ivs, sum(ivis) AS ivis,
				sum(bv) AS bv, sum(ds) AS ds, sum(dm) AS dm, max(is_n) AS is_n, max(is_i) AS is_i
			FROM (
				SELECT path, toInt64(pageviews) AS npv, toInt64(visits) AS nvs, toInt64(0) AS ipv, toInt64(0) AS ivs, toInt64(0) AS ivis,
					toInt64(bounce_visits) AS bv, toFloat64(duration_sum) AS ds, toInt64(duration_measured_visits) AS dm,
					toUInt8(1) AS is_n, toUInt8(0) AS is_i
				FROM cheap
				UNION ALL
				SELECT path, toInt64(0), toInt64(0), ipv, ivs, ivis, toInt64(0), toFloat64(0), toInt64(0), toUInt8(0), toUInt8(1) FROM imp
			) u
			GROUP BY path
		),
		cand AS (
			SELECT path FROM keys WHERE %[5]s >= (
				SELECT coalesce(min(r), 0) FROM (
					SELECT %[5]s AS r FROM keys ORDER BY r DESC LIMIT greatest({limit_n:UInt32}, 1)
				)
			)
		),
		nvis AS (
			SELECT v.path AS path, uniqExactMerge(v.visitors) AS visitors
			FROM cur v WHERE v.path IN (SELECT path FROM cand)
			GROUP BY v.path
		)
		SELECT k.path AS path, k.npv + k.ipv AS pageviews, k.nvs + k.ivs AS visits, k.bv AS bounce_visits,
			k.ds AS duration_sum, k.dm AS duration_measured_visits, k.nvs AS native_visits,
			toInt64(n.visitors) + k.ivis AS visitors, toUInt8(k.is_n = 0) AS no_native, k.is_i AS has_imported
		FROM keys k
		INNER JOIN cand c ON c.path = k.path
		LEFT JOIN nvis n ON n.path = k.path
		ORDER BY %[6]s DESC, k.path`,
		tierUnion("ds_path", pathCols), pinnedGenerations(), kind, database.ImportedCHFamilySQL(importedPathFamily(kind)), rank, qrank)
}

// MergeCampaignsImportedSQL is MergeCampaignsSQL with the import's tagged acquisition rows merged
// (database.ImportedCHFamilySQL("campaign"): utm_source, medium, campaign, an empty term and content).
// The rates stay native. Columns: MergeCampaignsSQL's plus the presence flags.
func MergeCampaignsImportedSQL() string {
	return fmt.Sprintf(`WITH cur AS (
			SELECT c.* FROM %s c
			INNER JOIN %s m ON m.day = c.day AND m.generation = c.generation
		),
		nat AS (
			SELECT utm_source, utm_medium, utm_campaign, utm_term, utm_content,
				uniqExactMerge(visitors) AS visitors, coalesce(sum(pageviews), 0) AS pageviews,
				sum(bounce_visits) AS bv, sum(visits) AS vs, sum(duration_sum) AS ds, sum(duration_measured_visits) AS dm
			FROM cur
			GROUP BY utm_source, utm_medium, utm_campaign, utm_term, utm_content
		),
		u AS (
			SELECT utm_source, utm_medium, utm_campaign, utm_term, utm_content, toInt64(visitors) AS vis, toInt64(pageviews) AS pv,
				toInt64(bv) AS bv, toInt64(vs) AS vs, toFloat64(ds) AS ds, toInt64(dm) AS dm, toUInt8(1) AS is_n, toUInt8(0) AS is_i
			FROM nat
			UNION ALL
			SELECT k1, k2, k3, k4, k5, visitors, pageviews, toInt64(0), toInt64(0), toFloat64(0), toInt64(0), toUInt8(0), toUInt8(1)
			FROM (%s) WHERE has({imp_families:Array(String)}, 'campaign')
		)
		SELECT utm_source, utm_medium, utm_campaign, utm_term, utm_content,
			sum(vis) AS visitors, sum(pv) AS pageviews,
			toFloat64(sum(bv)) / nullIf(toFloat64(sum(vs)), 0) * 100 AS bounce_rate,
			sum(ds) / nullIf(toFloat64(sum(dm)), 0) AS avg_duration,
			toUInt8(max(is_n) = 0) AS no_native, max(is_i) AS has_imported
		FROM u
		GROUP BY utm_source, utm_medium, utm_campaign, utm_term, utm_content
		ORDER BY visitors DESC, utm_source, utm_medium, utm_campaign, utm_term, utm_content
		LIMIT {limit_n:UInt32}`, tierUnion("ds_campaign", campaignCols), pinnedGenerations(), database.ImportedCHFamilySQL("campaign"))
}

// MergeGoalsImportedSQL is MergeGoalsSQL with the import's events merged by name (GetGoalCounts'
// rule): count and visitors add, the native parts are kept apart, an imported-only name ranks
// before the limit. Columns: event_name, count, visitors, native_count, native_visitors, then the
// presence flags.
func MergeGoalsImportedSQL() string {
	return fmt.Sprintf(`WITH cur AS (
			SELECT g.* FROM %s g
			INNER JOIN %s m ON m.day = g.day AND m.generation = g.generation
		),
		nat AS (
			SELECT event_name, toInt64(sum(count)) AS count, toInt64(uniqExactMerge(visitors)) AS visitors
			FROM cur GROUP BY event_name
		),
		u AS (
			SELECT event_name, count AS c, visitors AS v, count AS nc, visitors AS nv, toUInt8(1) AS is_n, toUInt8(0) AS is_i FROM nat
			UNION ALL
			SELECT k1, pageviews, visitors, toInt64(0), toInt64(0), toUInt8(0), toUInt8(1)
			FROM (%s) WHERE has({imp_families:Array(String)}, '%s')
		)
		SELECT event_name, sum(c) AS count, sum(v) AS visitors, sum(nc) AS native_count, sum(nv) AS native_visitors,
			toUInt8(max(is_n) = 0) AS no_native, max(is_i) AS has_imported
		FROM u
		GROUP BY event_name
		ORDER BY count DESC, event_name
		LIMIT {goals_limit:UInt32}`, tierUnion("ds_goal", goalCols), pinnedGenerations(),
		database.ImportedCHFamilySQL(database.ImportedEventsFamily), database.ImportedEventsFamily)
}
