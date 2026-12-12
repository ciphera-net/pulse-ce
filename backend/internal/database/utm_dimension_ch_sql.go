package database

import (
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"

	"database/sql"
	"fmt"
)

// ─── The standalone UTM dimension breakdown on ClickHouse, raw arm (PULSE-236, handover 35 §1.5) ─
//
// GetUTMDimensionStats' own population (one UTM parameter's values, ANY event carrying it,
// stats_utm.go's own doc comment) is NOT the Campaigns card's. Campaigns (today_single_pass_ch_
// sql.go's c_slice/c_out, and ds_campaign's writer, writeCampaignDimension in rollups.go) require
// utm_source to be set on EVERY row, because a campaign is the whole 5-tuple keyed on that one
// column being present — a utm_medium-only breakdown must also count a session tagged
// `?utm_medium=email` with NO utm_source at all, which the campaign population would silently
// drop. This statement therefore reads its OWN population, gated on the single column under
// test (utmDimensionLiveBreakdown and the rollup writer's writeStandaloneUTMDimension both read
// the identical gate), and is its own standalone arm rather than a card of the Campaigns
// statement or of ds_campaign — the same reasoning chread_pages_table.go's own doc comment gives
// for the Pages table: a rare route gets its own statement rather than adding its cost to every
// dashboard build.
//
// Setup reuses the dashboard build's own first three stages, unmodified: ch_marks (events, the
// one stage that reads pulse.events) -> ch_marks_narrow (the UTM columns + is_pv/vid) ->
// ch_visits (per-visit bounce/duration) — PagesTableClickHouseSetupSQL's own doc comment on why a
// narrower route reuses these building blocks rather than re-deriving visit boundaries from
// scratch.

// UTMDimensionClickHouseSetupSQL is the three setup stages a standalone UTM dimension needs:
// ch_marks (with filterWhere spliced in, "" for an unfiltered range), ch_marks_narrow, ch_visits.
// Same named parameters as the dashboard's own first stage.
func UTMDimensionClickHouseSetupSQL(filterWhere string) []string {
	return append(chMarksStages(chevents.Current(), filterWhere), buildCHMarksNarrowSQL(), buildCHVisitsSQL())
}

// UTMDimensionClickHouseSQL builds the final statement for one standalone UTM parameter.
// dimension is resolved through the SAME closed utmColumns map GetUTMDimensionStats' own
// Postgres leaf uses (never string interpolation of caller input beyond that closed, 3-entry
// set) — an unknown dimension is a programming error (chread_utm.go's own eligibility check only
// ever reaches here for utm_source/utm_medium/utm_campaign), reported rather than panicking.
// Named parameter: {limit_n:UInt32}.
//
// Population and attribution mirror the Campaigns card's c_slice/c_out exactly (buildCHMarksSQL's
// neighbouring doc comment on c_slice has the ASOF-join/sentinel-tuple reasoning this reuses
// verbatim), with ONE difference: the gate is the single column under test, never utm_source. A
// pageview row reads ch_marks_narrow.vid directly — already the correct, boundary-exact visit a
// pageview belongs to — while a non-pageview row re-derives vid via the SAME "nearest preceding
// visit start, dropped once past that visit's own t1" ASOF join + sentinel tuple the campaigns
// statement uses. ch_marks_narrow's own plain `vid` column (a bare cumulative boundary count,
// buildCHMarksSQL's `marks` CTE) would otherwise silently fold a custom event sitting in the GAP
// after a visit ended into that visit — campaigns' own derivation (and this one) exists
// specifically to avoid that.
func UTMDimensionClickHouseSQL(dimension string) (string, error) {
	col, ok := utmColumns[dimension]
	if !ok {
		return "", fmt.Errorf("utm dimension clickhouse sql: %q is not a utm dimension", dimension)
	}

	uSlice := utmSliceCTE(col)

	// 🔴 EXACTNESS: `visits`/`bounce_visits` below are match-aware (`v.event_count > 0` /
	// `v.event_count = 1`), never a bare literal — the identical reasoning buildCHMarksSQL's own
	// c_out doc comment gives: this statement carries no `SETTINGS join_use_nulls = 1`, so the
	// LEFT JOIN's unmatched `v.*` reads ClickHouse's per-type DEFAULT (0), not NULL, and a literal
	// `1 AS visits` would wrongly count a sentinel (no-enclosing-visit) row as a real visit.
	const uOut = `u_out AS (
		SELECT value,
			uniqExact(vk) AS visitors, coalesce(sum(pageviews), 0) AS pageviews,
			sum(bounce_visits) AS n_bounce_visits, sum(visits) AS n_visits,
			sum(duration_sum) FILTER (WHERE duration_measured_visits > 0) / nullIf(toFloat64(sum(duration_measured_visits)), 0) AS avg_duration,
			toFloat64(n_bounce_visits) / nullIf(toFloat64(n_visits), 0) * 100 AS bounce_rate
		FROM (
			SELECT sl.value AS value, sl.vkey AS vk,
				sl.slice_pageviews AS pageviews,
				(CASE WHEN v.event_count = 1 THEN 1 ELSE 0 END) AS bounce_visits,
				(CASE WHEN v.event_count > 0 THEN 1 ELSE 0 END) AS visits,
				(CASE WHEN v.has_duration_signal THEN v.duration ELSE 0 END) AS duration_sum,
				(CASE WHEN v.has_duration_signal THEN 1 ELSE 0 END) AS duration_measured_visits
			FROM u_slice sl LEFT JOIN ch_visits v ON v.vid = sl.vid
		) cc
		GROUP BY value
	)`

	// Ordering matches the Postgres leaf's own tie-break (stats_utm.go's utmDimensionLiveBreakdown:
	// "visitors DESC, pageviews DESC, value COLLATE \"C\"") minus the explicit COLLATE — a
	// ClickHouse String already compares as raw bytes, which is what COLLATE "C" asks Postgres
	// for (MergeCampaignsSQL's own doc comment makes the identical point).
	return fmt.Sprintf(`WITH %s,
		%s
		SELECT value, toInt64(visitors) AS visitors, toInt64(pageviews) AS pageviews, bounce_rate, avg_duration
		FROM u_out
		ORDER BY visitors DESC, pageviews DESC, value
		LIMIT {limit_n:UInt32}`, uSlice, uOut), nil
}

// utmSliceCTE is the statement's u_slice: one row per (value, session, visit) of the events carrying the UTM column
// col, a non-pageview event attributed to its enclosing visit (or the sentinel visit), as UTMDimensionClickHouseSQL's
// doc comment explains. Shared by the one-read statement and the read in pieces (UTMDimensionPieceClickHouseSQL).
func utmSliceCTE(col string) string {
	return fmt.Sprintf(`u_slice AS (
		SELECT value, session_id, vid,
			coalesce(min(visitor_id), session_id) AS vkey, count(*) AS slice_pageviews
		FROM (
			SELECT m.%[1]s AS value, m.session_id, m.vid, m.visitor_id
			FROM ch_marks_narrow m WHERE m.is_pv AND m.%[1]s IS NOT NULL AND m.%[1]s != ''
			UNION ALL
			SELECT m.%[1]s AS value, m.session_id,
				if(v.vid IS NOT NULL AND m.timestamp <= v.t1, v.vid, (m.session_id, toUInt64(18446744073709551615))) AS vid,
				m.visitor_id
			FROM ch_marks_narrow m
			LEFT ASOF JOIN ch_visits v ON v.session_id = m.session_id AND m.timestamp >= v.t0
			WHERE NOT m.is_pv AND m.%[1]s IS NOT NULL AND m.%[1]s != ''
		) e
		GROUP BY value, session_id, vid
	)`, col)
}

// UTMDimensionPiecesDropSQL drops the read in pieces' accumulator (UTMDimensionPieceClickHouseSQL), beside the setup
// stages' own tables (TodaySinglePassClickHouseDropSQL).
var UTMDimensionPiecesDropSQL = []string{"DROP TEMPORARY TABLE IF EXISTS utm_acc"}

// UTMDimensionPieceClickHouseSQL is one piece of the breakdown read in pieces (chdash.Client.GetUTMDimensionCH, a
// range whose rows are over DASHBOARD_CH_MAX_ROWS in one read): run after the piece's own setup stages
// (UTMDimensionClickHouseSetupSQL over the piece's whole site-local days), it adds the piece's figures to the
// accumulator utm_acc, the first piece creating it from its own SELECT so its column types are always the SELECT's.
// The figures are the one-read statement's (u_out's), kept mergeable: the visitor keys as a uniqExact state, merged
// exactly by the final statement, so a visitor tagged in two pieces counts once; every other figure a sum. The
// accumulator's column names differ from the final statement's aliases on purpose (an alias equal to the column an
// aggregate reads is resolved to the alias in ClickHouse).
func UTMDimensionPieceClickHouseSQL(dimension string, first bool) (string, error) {
	col, ok := utmColumns[dimension]
	if !ok {
		return "", fmt.Errorf("utm dimension pieces clickhouse sql: %q is not a utm dimension", dimension)
	}
	head := "INSERT INTO utm_acc"
	if first {
		head = "CREATE TEMPORARY TABLE utm_acc AS"
	}
	return fmt.Sprintf(`%s
		WITH %s
		SELECT sl.value AS value, uniqExactState(sl.vkey) AS vis_state, sum(sl.slice_pageviews) AS pv,
			sum(CASE WHEN v.event_count = 1 THEN 1 ELSE 0 END) AS bv,
			sum(CASE WHEN v.event_count > 0 THEN 1 ELSE 0 END) AS nv,
			sum(CASE WHEN v.has_duration_signal THEN v.duration ELSE 0 END) AS dur,
			sum(CASE WHEN v.has_duration_signal THEN 1 ELSE 0 END) AS dmv
		FROM u_slice sl LEFT JOIN ch_visits v ON v.vid = sl.vid
		GROUP BY sl.value`, head, utmSliceCTE(col)), nil
}

// UTMDimensionPiecesFinalClickHouseSQL is the read in pieces' final statement: utm_acc merged per value, with the
// one-read statement's columns, figures and order (UTMDimensionClickHouseSQL). Named parameter: {limit_n:UInt32}.
const UTMDimensionPiecesFinalClickHouseSQL = `SELECT value, toInt64(uniqExactMerge(vis_state)) AS visitors, toInt64(sum(pv)) AS pageviews,
		toFloat64(sum(bv)) / nullIf(toFloat64(sum(nv)), 0) * 100 AS bounce_rate,
		sum(dur) / nullIf(toFloat64(sum(dmv)), 0) AS avg_duration
	FROM utm_acc
	GROUP BY value
	ORDER BY visitors DESC, pageviews DESC, value
	LIMIT {limit_n:UInt32}`

// ScanUTMStatRows reads a ClickHouse standalone-UTM-dimension result (UTMDimensionClickHouseSQL):
// column order (value, visitors, pageviews, bounce_rate, avg_duration) matches GetUTMDimensionStats'
// own Postgres scan exactly minus the Sources columns — sourcesDest returns nil for a native,
// non-merged read (imported.go's own doc comment: "the zero value is measured"), so a
// ClickHouse-sourced row is Pulse-measured by construction and needs no Sources columns to scan.
// Returns nil, never an empty slice, when there are no rows — GetUTMDimensionStats' own Postgres
// leaf's contract (the public /breakdown route's JSON null-vs-[] distinction is part of it).
func ScanUTMStatRows(rows *sql.Rows) ([]*UTMStat, error) {
	var out []*UTMStat
	for rows.Next() {
		var s UTMStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(&s.Value, &s.Visitors, &s.Pageviews, &bounce, &dur); err != nil {
			return nil, fmt.Errorf("scan utm stat row: %w", err)
		}
		s.BounceRate = nullFloatPtr(bounce)
		s.AvgDuration = nullFloatPtr(dur)
		out = append(out, &s)
	}
	return out, rows.Err()
}
