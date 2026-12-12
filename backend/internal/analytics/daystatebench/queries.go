package daystatebench

import "fmt"

// CardGroupQuery names one of the merge statements the Phase 0 gate measures, mirroring the
// design's own table layout (§4.1): ds_dim's single GROUP BY carries all 12 standard dimensions
// at once (see fixture_insert.go's comment on why that is cost-equivalent to running them as 13
// separate per-dimension statements, not a shortcut around the design's own estimate).
type CardGroupQuery struct {
	Name string
	SQL  string
	// NaiveUpperBound is true for a query that merges EVERY group's visitor set unconditionally
	// before ranking, rather than the design's own two-phase "rank by the additive column first,
	// merge visitors only for the surviving candidates" rule (§2.2's "needed only for
	// candidates", §4.7's generic "cheap count decides, then build"). Those queries report a
	// conservative UPPER bound on read cost, not the number the real read path would see.
	NaiveUpperBound bool
}

// AllCardGroupQueries returns every merge statement over db's ds_* tables for one site across
// [start, end] (inclusive Date literals), ranked to limitN per group where §2.2 ranks at all.
func AllCardGroupQueries(db string, limitN int) []CardGroupQuery {
	return []CardGroupQuery{
		{Name: "headline (ds_total)", SQL: headlineMergeSQL(db)},
		{Name: "dimensions, all 12 combined (ds_dim)", SQL: dimMergeSQL(db, limitN)},
		{Name: "pages (ds_path kind=page, naive full-merge)", SQL: pathMergeSQL(db, "page", limitN), NaiveUpperBound: true},
		{Name: "pages (ds_path kind=page, two-phase candidates)", SQL: pathTwoPhaseSQL(db, "page", limitN)},
		{Name: "entry paths (ds_path kind=entry, naive full-merge)", SQL: pathMergeSQL(db, "entry", limitN), NaiveUpperBound: true},
		{Name: "entry paths (ds_path kind=entry, two-phase candidates)", SQL: pathTwoPhaseSQL(db, "entry", limitN)},
		{Name: "exit paths (ds_path kind=exit, naive full-merge)", SQL: pathMergeSQL(db, "exit", limitN), NaiveUpperBound: true},
		{Name: "exit paths (ds_path kind=exit, two-phase candidates)", SQL: pathTwoPhaseSQL(db, "exit", limitN)},
		{Name: "campaigns (ds_campaign, full-merge -- every tuple is ranked by visitors, §2.2)", SQL: campaignMergeSQL(db)},
		{Name: "goals (ds_goal)", SQL: goalMergeSQL(db)},
	}
}

func rangePredicate() string {
	return "site_id = {site_id:UUID} AND day BETWEEN {start:Date} AND {end:Date}"
}

func headlineMergeSQL(db string) string {
	return fmt.Sprintf(`SELECT
	sum(pageviews) AS pageviews,
	sum(visits) AS visits,
	sum(bounce_visits) AS bounce_visits,
	sum(duration_sum) AS duration_sum,
	sum(duration_n) AS duration_n,
	sum(scroll_sum) AS scroll_sum,
	sum(scroll_n) AS scroll_n,
	uniqExactMerge(visitors) AS visitors
FROM %s.ds_total
WHERE %s`, db, rangePredicate())
}

// dimMergeSQL: aggregate once per (dim, value, parent), then rank within each dim via a window
// function and keep the top limitN -- the design's own two-phase rule does not apply here
// (§2.2: "merge all values ... then hide_unknown and limits", i.e. every dim VALUE'S visitor set
// is needed regardless of rank, because the merge result IS the ranking key). So this is not a
// "naive upper bound" the way the path/campaign queries below are.
func dimMergeSQL(db string, limitN int) string {
	return fmt.Sprintf(`SELECT dim, value, parent, pageviews, visits, bounce_visits, duration_sum, duration_n, visitors
FROM (
	SELECT *, row_number() OVER (PARTITION BY dim ORDER BY visitors DESC, pageviews DESC) AS rn
	FROM (
		SELECT dim, value, parent,
			sum(pageviews) AS pageviews, sum(visits) AS visits, sum(bounce_visits) AS bounce_visits,
			sum(duration_sum) AS duration_sum, sum(duration_n) AS duration_n,
			uniqExactMerge(visitors) AS visitors
		FROM %s.ds_dim
		WHERE %s
		GROUP BY dim, value, parent
	)
)
WHERE rn <= %d`, db, rangePredicate(), limitN)
}

// pathMergeSQL is the NAIVE form: uniqExactMerge runs for every distinct path before ranking.
// Real paths/entry/exit cardinality (tens of thousands/day, §4.9a) makes this the pessimistic
// case the design's two-phase rule (§2.2, §4.7) exists to avoid -- see pathTwoPhaseSQL for the
// form the real read path actually uses.
func pathMergeSQL(db, kind string, limitN int) string {
	return fmt.Sprintf(`SELECT path, n, visitors
FROM (
	SELECT *, row_number() OVER (ORDER BY n DESC) AS rn
	FROM (
		SELECT path, sum(n) AS n, uniqExactMerge(visitors) AS visitors
		FROM %s.ds_path
		WHERE %s AND kind = '%s'
		GROUP BY path
	)
)
WHERE rn <= %d`, db, rangePredicate(), kind, limitN)
}

// pathTwoPhaseSQL implements §2.2's actual rule: rank candidates by the ADDITIVE column alone
// (no merge), then merge visitor sets only for the surviving top-limitN paths. Phase 1 reads no
// AggregateFunction column at all; phase 2's uniqExactMerge only ever touches limitN groups
// instead of every distinct path in range.
func pathTwoPhaseSQL(db, kind string, limitN int) string {
	// row_number()'s ORDER BY references the projected alias `n`, never `sum(n)` again --
	// re-calling the aggregate inside the window's ORDER BY is what ClickHouse's planner treats
	// as nesting one aggregate function inside another (code 184), even though the window
	// itself runs logically after the GROUP BY has already produced `n`.
	return fmt.Sprintf(`WITH candidates AS (
	SELECT path, n FROM (
		SELECT path, sum(n) AS n, row_number() OVER (ORDER BY n DESC) AS rn
		FROM %s.ds_path
		WHERE %s AND kind = '%s'
		GROUP BY path
	)
	WHERE rn <= %d
)
SELECT c.path AS path, c.n AS n, uniqExactMerge(p.visitors) AS visitors
FROM candidates c
INNER JOIN %s.ds_path p ON p.path = c.path
WHERE %s AND p.kind = '%s'
GROUP BY c.path, c.n`, db, rangePredicate(), kind, limitN, db, rangePredicate(), kind)
}

// campaignMergeSQL: every tuple is merged (§2.2: "ranked by visitors, so every tuple's set is
// merged"), so there is no two-phase variant -- cardinality is the mitigation (§4.9a measured
// 1-2 real tuples/day at the busiest site), not candidate-pruning.
func campaignMergeSQL(db string) string {
	return fmt.Sprintf(`SELECT utm_source, utm_medium, utm_campaign, utm_term, utm_content,
	pageviews, visits, bounce_visits, duration_sum, duration_n, visitors
FROM (
	SELECT utm_source, utm_medium, utm_campaign, utm_term, utm_content,
		sum(pageviews) AS pageviews, sum(visits) AS visits, sum(bounce_visits) AS bounce_visits,
		sum(duration_sum) AS duration_sum, sum(duration_n) AS duration_n,
		uniqExactMerge(visitors) AS visitors
	FROM %s.ds_campaign
	WHERE %s
	GROUP BY utm_source, utm_medium, utm_campaign, utm_term, utm_content
)
ORDER BY visitors DESC`, db, rangePredicate())
}

func goalMergeSQL(db string) string {
	return fmt.Sprintf(`SELECT event_name, sum(cnt) AS cnt, uniqExactMerge(visitors) AS visitors
FROM %s.ds_goal
WHERE %s
GROUP BY event_name
ORDER BY visitors DESC`, db, rangePredicate())
}
