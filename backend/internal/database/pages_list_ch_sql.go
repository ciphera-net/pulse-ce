package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
)

// ─── The Pages list's two extra reads on ClickHouse: hours and scroll depth ────────────────────
//
// The Pages page draws, for a one-day range, each row's pageviews by site-local hour, and for an
// opened page its scroll-depth distribution, for every visit and per device, referrer or country.
// Both are ONE read each, over the same staged source the Pages table and the dashboard build read
// (ch_src: buildCHSrcSQL, the first stage of chMarksStages), so their filters and exclusions are
// the table's and the dashboard's by construction:
//
//   - ch_marks is `SELECT * FROM marks`, `marks` reads `ev`, `ev` reads ch_src, none with a WHERE:
//     ch_marks holds exactly ch_src's rows, with window columns added. Neither read needs a window
//     column of ch_marks (hours count pageview rows; scroll builds its own visit marks, as the
//     dashboard's sc_pre does), so both stop at ch_src and skip ch_marks' sort.
//   - The table's `pageviews` is count() of ch_marks' is_pv rows per path, is_pv being
//     `event_name = 'pageview'`. PageHoursClickHouseSQL counts the same rows per (path, local hour),
//     so a path's hours sum to its pageviews.
//   - The dashboard's scroll_depth (sc_pre / sc_marked / sc_out in today_single_pass_ch_sql.go)
//     reads ch_marks_narrow (ch_marks' rows) WHERE scroll_depth IS NOT NULL, cuts visits per
//     session with the 1800 s gap rule, and counts each visit's deepest scroll.
//     PageScrollClickHouseSQL repeats that over the same rows for `all`, and once more with the
//     visit-building windows partitioned by (session, the dimension's raw column) for the rows: a
//     dashboard filter `<by> is <value>` is a row predicate `<column> = value` applied before the
//     visits are cut, so the visits it sees are exactly the rows of that partition.

// PagesListClickHouseSetupSQL is the one setup stage both reads need: ch_src with filterWhere
// spliced in, the same text the Pages table's and the dashboard's first stage carry.
func PagesListClickHouseSetupSQL(filterWhere string) []string {
	return chMarksStages(chevents.Current(), filterWhere)[:1]
}

// PageHoursClickHouseSQL counts pageviews per (path, site-local hour of day) for the given paths.
// The hour is toHour of the instant in the site's zone, the zone the hour series' buckets use
// (toStartOfHour(toTimeZone(timestamp, {tz}))), so on a fall-back day the repeated local hour adds
// into one index and on a spring-forward day the missing one stays 0. Named parameters: {tz:String},
// {paths:Array(String)}.
const PageHoursClickHouseSQL = `SELECT path, toUInt8(toHour(toTimeZone(timestamp, {tz:String}))) AS hour, toInt64(count()) AS pageviews
	FROM ch_src
	WHERE event_name = 'pageview' AND path IN {paths:Array(String)}
	GROUP BY path, hour
	ORDER BY path, hour`

// pageScrollColumns maps a scroll breakdown's `by` to the RAW filter column of the dimension
// (chfilter's dimensionColumn: device → device_type, referrer → referrer, country → country), the
// column a `<by> is <value>` filter compares. Never the dashboard lists' coalesce fallbacks: the
// filter does not see them either.
var pageScrollColumns = map[string]string{
	"device":   "device_type",
	"referrer": "referrer",
	"country":  "country",
}

// PageScrollDimensions lists the `by` values the scroll read accepts, the default first.
var PageScrollDimensions = []string{"device", "referrer", "country"}

// PageScrollColumn returns the raw column a scroll breakdown by `by` partitions on.
func PageScrollColumn(by string) (string, bool) {
	col, ok := pageScrollColumns[by]
	return col, ok
}

// PageScrollRowLimit is the most dimension values the scroll read returns.
const PageScrollRowLimit = 20

// pageScrollVisitsCTEs renders the dashboard's sc_pre / sc_marked visit marking over sc_src for
// one partitioning (partition is the window's PARTITION BY list, also the visit key's prefix), and
// a <name>_visits CTE of one row per visit: its dimension value and its deepest scroll.
func pageScrollVisitsCTEs(name, partition string) string {
	return fmt.Sprintf(`%[1]s_pre AS (
		SELECT session_id, dim, timestamp, id, scroll_depth,
			lagInFrame(toNullable(timestamp)) OVER (PARTITION BY %[2]s ORDER BY timestamp, toString(id)
				ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) AS prev_ts
		FROM sc_src
	),
	%[1]s_marked AS (
		SELECT dim, scroll_depth,
			(%[2]s, sum(CASE WHEN %[3]s THEN 1 ELSE 0 END)
				OVER (PARTITION BY %[2]s ORDER BY timestamp, toString(id) ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)) AS svid
		FROM %[1]s_pre
	),
	%[1]s_visits AS (
		SELECT svid, any(dim) AS vdim, max(scroll_depth) AS max_depth FROM %[1]s_marked GROUP BY svid
	)`, name, partition, chVisitBoundaryPredicate())
}

// pageScrollBucketsSQL is sc_out's five counts over a <name>_visits CTE's max_depth.
const pageScrollBucketsSQL = `toInt64(coalesce(sum(CASE WHEN max_depth >= 25 THEN 1 ELSE 0 END), 0)) AS scroll_25,
			toInt64(coalesce(sum(CASE WHEN max_depth >= 50 THEN 1 ELSE 0 END), 0)) AS scroll_50,
			toInt64(coalesce(sum(CASE WHEN max_depth >= 75 THEN 1 ELSE 0 END), 0)) AS scroll_75,
			toInt64(coalesce(sum(CASE WHEN max_depth >= 100 THEN 1 ELSE 0 END), 0)) AS scroll_100,
			toInt64(coalesce(count(*), 0)) AS total_sessions`

// PageScrollClickHouseSQL is the scroll breakdown over ch_src (PagesListClickHouseSetupSQL, its
// filter carrying `page is <path>`): first one row with is_all = 1 and a NULL value (every visit,
// the dashboard's scroll_depth under the same filter), then at most {scroll_limit:UInt32} rows, one
// per non-empty value of the dimension's raw column (the dashboard's scroll_depth under the filter
// plus `<by> is <value>`), ordered total_sessions DESC, value. A visit with a NULL or empty value
// counts in the first row only. by must be one of PageScrollDimensions.
func PageScrollClickHouseSQL(by string) (string, error) {
	col, ok := PageScrollColumn(by)
	if !ok {
		return "", fmt.Errorf("page scroll: unknown dimension %q", by)
	}
	return fmt.Sprintf(`WITH sc_src AS (
		SELECT session_id, timestamp, id, scroll_depth, CAST(%[1]s AS Nullable(String)) AS dim
		FROM ch_src WHERE scroll_depth IS NOT NULL
	),
	%[2]s,
	%[3]s
	SELECT is_all, value, scroll_25, scroll_50, scroll_75, scroll_100, total_sessions
	FROM (
		SELECT toUInt8(1) AS is_all, CAST(NULL AS Nullable(String)) AS value,
			%[4]s
		FROM sc_all_visits
		UNION ALL
		SELECT * FROM (
			SELECT toUInt8(0) AS is_all, vdim AS value,
				%[4]s
			FROM sc_dim_visits
			WHERE vdim IS NOT NULL AND vdim != ''
			GROUP BY vdim
			ORDER BY total_sessions DESC, value
			LIMIT {scroll_limit:UInt32}
		)
	)
	ORDER BY is_all DESC, total_sessions DESC, value`, col, pageScrollVisitsCTEs("sc_all", "session_id"), pageScrollVisitsCTEs("sc_dim", "session_id, dim"), pageScrollBucketsSQL), nil
}

// PageHourPoint is one (path, site-local hour of day) count of PageHoursClickHouseSQL.
type PageHourPoint struct {
	Path      string
	Hour      int
	Pageviews int64
}

// AttachPageHours sets every row's Hours to its 24 site-local hourly pageview counts (index 0 is
// 00:00–01:00), zero where no point names the hour. Rows no point names get 24 zeros: the read
// covered them and found none. A point outside 0–23 is an error, never dropped silently, and then
// no row is changed.
func AttachPageHours(rows []*PageTableRow, points []PageHourPoint) error {
	byPath := make(map[string][]int64, len(rows))
	for _, r := range rows {
		byPath[r.Path] = make([]int64, 24)
	}
	for _, p := range points {
		if p.Hour < 0 || p.Hour > 23 {
			return fmt.Errorf("attach page hours: hour %d out of range for %q", p.Hour, p.Path)
		}
		if h, ok := byPath[p.Path]; ok {
			h[p.Hour] += p.Pageviews
		}
	}
	for _, r := range rows {
		r.Hours = byPath[r.Path]
	}
	return nil
}

// IsOneLocalDay reports whether start and end fall on the same calendar day in loc: the ranges
// (Today, Yesterday, one chosen day) the Pages list draws hours for.
func IsOneLocalDay(start, end time.Time, loc *time.Location) bool {
	if loc == nil {
		loc = time.UTC
	}
	sy, sm, sd := start.In(loc).Date()
	ey, em, ed := end.In(loc).Date()
	return sy == ey && sm == em && sd == ed
}

// PageScrollRow is one dimension value's scroll-depth distribution on a page.
type PageScrollRow struct {
	Value string                  `json:"value"`
	Depth ScrollDepthDistribution `json:"depth"`
}

// PageScrollBreakdown is the scroll read's answer: every visit to the page (All) and, per value of
// the By dimension, the visits that value's rows make (Rows).
type PageScrollBreakdown struct {
	By   string                  `json:"by"`
	All  ScrollDepthDistribution `json:"all"`
	Rows []PageScrollRow         `json:"rows"`
}

// ErrPagesListNotOnPostgres is a Pages-list hours or scroll read the router sent to its Postgres
// leaf: CH_READ_PAGES_TABLE is not on, or the request is not eligible for ClickHouse. Both reads
// exist on ClickHouse only; an empty answer would read as "no traffic".
var ErrPagesListNotOnPostgres = errors.New("the pages list's hours and scroll reads are ClickHouse reads only: CH_READ_PAGES_TABLE must be on with the ClickHouse engine configured")

// PagesListNotOnPostgres is the Postgres leaf of both reads: ErrPagesListNotOnPostgres.
func PagesListNotOnPostgres[T any](context.Context) (T, error) {
	var zero T
	return zero, ErrPagesListNotOnPostgres
}
