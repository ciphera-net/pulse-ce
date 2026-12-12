package daystatebench

import "fmt"

// dimValueExpr/dimParentExpr turn a dim's `<name>_bucket` column (built by
// buildVisitsTempTableSQL) into the string value/parent columns ds_dim actually stores — the
// -1 sentinel (directFraction's fallback draw) maps to fallbackLabel, everything else to a
// synthetic 'V<bucket>' label. Real values obviously look nothing like this; merge cost depends
// on cardinality and group-by shape, never on what the strings spell.
func dimValueExpr(d dimSpec) string {
	col := d.name + "_bucket"
	if d.directFraction > 0 {
		return fmt.Sprintf("if(%s = -1, '%s', concat('V', toString(%s)))", col, d.fallbackLabel, col)
	}
	return fmt.Sprintf("concat('V', toString(%s))", col)
}

func dimParentExpr(d dimSpec) string {
	if d.parentDim == "" {
		return "''"
	}
	return fmt.Sprintf("concat('V', toString(%s_bucket))", d.parentDim)
}

// insertStatementsForDay returns every INSERT ... SELECT that populates db's ds_* tables for one
// day from the already-materialized tmp_visits/tmp_pageviews temporary tables, in the design's
// own write order (§4.1 step 4: "ds_meta row last").
func insertStatementsForDay(db, siteID, day string, generation uint64, p FixtureParams) []string {
	var stmts []string

	// ds_total: one row, the headline card (§2.2's additive fields plus the one mergeable set).
	stmts = append(stmts, fmt.Sprintf(`INSERT INTO %s.ds_total
(site_id, day, generation, pageviews, visits, bounce_visits, duration_sum, duration_n, scroll_sum, scroll_n, visitors)
SELECT
	toUUID('%s'), toDate('%s'), %d,
	(SELECT count() FROM tmp_pageviews),
	count(),
	sum(bounced),
	sum(coalesce(duration, 0)), countIf(duration IS NOT NULL),
	sum(coalesce(scroll_avg, 0)), countIf(scroll_avg IS NOT NULL),
	uniqExactState(vkey)
FROM tmp_visits`, db, siteID, day, generation))

	// ds_dim: one INSERT per standard dimension, GROUP BY that dimension's own value/parent --
	// every visit contributes exactly one row's worth of pageviews/visits to exactly one
	// (value, parent) pair per dimension, which is what makes the design's "sum of per-day set
	// sizes" framing (§3) exact rather than approximate (see fixture.go's package doc).
	for _, dim := range p.Dims {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO %s.ds_dim
(site_id, day, generation, dim, value, parent, pageviews, visits, bounce_visits, duration_sum, duration_n, visitors)
SELECT
	toUUID('%s'), toDate('%s'), %d, '%s',
	%s AS value, %s AS parent,
	sum(pageview_count), count(), sum(bounced),
	sum(coalesce(duration, 0)), countIf(duration IS NOT NULL),
	uniqExactState(vkey)
FROM tmp_visits
GROUP BY value, parent`, db, siteID, day, generation, dim.name, dimValueExpr(dim), dimParentExpr(dim)))
	}

	// ds_path kind='page': pageview-grain, GROUP BY path.
	stmts = append(stmts, fmt.Sprintf(`INSERT INTO %s.ds_path
(site_id, day, generation, kind, path, n, visitors)
SELECT toUUID('%s'), toDate('%s'), %d, 'page', path, count(), uniqExactState(vkey)
FROM tmp_pageviews
GROUP BY path`, db, siteID, day, generation))

	// ds_path kind='entry'/'exit': visit-grain, GROUP BY entry_path/exit_path. The additive
	// column `n` holds VISITS here (§2.2: "ranking by visits (additive)"), not pageviews.
	stmts = append(stmts, fmt.Sprintf(`INSERT INTO %s.ds_path
(site_id, day, generation, kind, path, n, visitors)
SELECT toUUID('%s'), toDate('%s'), %d, 'entry', entry_path, count(), uniqExactState(vkey)
FROM tmp_visits
GROUP BY entry_path`, db, siteID, day, generation))
	stmts = append(stmts, fmt.Sprintf(`INSERT INTO %s.ds_path
(site_id, day, generation, kind, path, n, visitors)
SELECT toUUID('%s'), toDate('%s'), %d, 'exit', exit_path, count(), uniqExactState(vkey)
FROM tmp_visits
GROUP BY exit_path`, db, siteID, day, generation))

	// ds_campaign: GROUP BY the 5-tuple.
	stmts = append(stmts, fmt.Sprintf(`INSERT INTO %s.ds_campaign
(site_id, day, generation, utm_source, utm_medium, utm_campaign, utm_term, utm_content, pageviews, visits, bounce_visits, duration_sum, duration_n, visitors)
SELECT
	toUUID('%s'), toDate('%s'), %d,
	utm_source, utm_medium, utm_campaign, utm_term, utm_content,
	sum(pageview_count), count(), sum(bounced),
	sum(coalesce(duration, 0)), countIf(duration IS NOT NULL),
	uniqExactState(vkey)
FROM tmp_visits
GROUP BY utm_source, utm_medium, utm_campaign, utm_term, utm_content`, db, siteID, day, generation))

	// ds_goal: GROUP BY event_name, visits that fired a goal only.
	stmts = append(stmts, fmt.Sprintf(`INSERT INTO %s.ds_goal
(site_id, day, generation, event_name, cnt, visitors)
SELECT toUUID('%s'), toDate('%s'), %d, concat('goal', toString(goal_bucket)), count(), uniqExactState(vkey)
FROM tmp_visits
WHERE fires_goal
GROUP BY goal_bucket`, db, siteID, day, generation))

	// ds_bucket: 96 15-minute buckets/day (§4.1: "every current IANA offset is a multiple of 15
	// minutes"), additive only -- a bucket lies inside one day, so no visitor set is stored.
	// GROUP BY repeats the bucket expression itself (ClickHouse does not resolve a SELECT alias
	// inside its own statement's GROUP BY).
	bucketExpr := fmt.Sprintf("toDateTime64('%s 00:00:00', 6, 'UTC') + toIntervalMinute(intDiv(rownum %% %d, (%d / 96)) * 15)",
		day, p.VisitsPerDay, p.VisitsPerDay)
	stmts = append(stmts, fmt.Sprintf(`INSERT INTO %s.ds_bucket
(site_id, day, generation, bucket_start, pageviews, visits, bounce_visits, duration_sum, duration_n)
SELECT
	toUUID('%s'), toDate('%s'), %d,
	%s,
	sum(pageview_count), count(), sum(bounced),
	sum(coalesce(duration, 0)), countIf(duration IS NOT NULL)
FROM tmp_visits
GROUP BY %s`, db, siteID, day, generation, bucketExpr, bucketExpr))

	// ds_meta LAST, per §4.1 step 4 ("Readers switch atomically to the new generation").
	stmts = append(stmts, fmt.Sprintf(`INSERT INTO %s.ds_meta
(site_id, day, generation, built_lsn, built_commit_time, tz, def_hash, crossing_prev, crossing_next, row_count, built_at)
SELECT toUUID('%s'), toDate('%s'), %d, %d, now64(6, 'UTC'), '%s', '%s', 0, 0, (SELECT count() FROM tmp_visits), now64(6, 'UTC')`,
		db, siteID, day, generation, generation, p.TZ, p.DefHash))

	return stmts
}
