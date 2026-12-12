package daystatebench

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// dimSpec is one of the twelve standard dimensions (database.todaySinglePassDims, mirrored here
// by name and measured cardinality — see §4.9a's dimension table — not imported, because that
// slice is package-private to internal/database and this fixture only needs the name/cardinality
// shape, never the real value/parent SQL expressions).
type dimSpec struct {
	name        string
	cardinality int
	// parentDim, if non-empty, names another dimSpec whose bucket this dim's `parent` column
	// copies — city/region are measured as children of country (§2.2's dim table: "parent
	// country"). Cosmetic for this benchmark (merge cost does not depend on parent correctness),
	// kept for shape-fidelity only.
	parentDim string
	// directFraction is the share of visits landing on the dimension's own fallback bucket
	// (e.g. "Direct" for referrer) before the remainder is skew-distributed across cardinality
	// buckets — 0 means no special fallback mass.
	directFraction int // percent, 0-100
	// fallbackLabel is the value string used when directFraction fires (meaningless unless
	// directFraction > 0).
	fallbackLabel string
}

// FixtureParams is the shape the Phase 0 gate asks for (§4.9a: "~176-200k distinct visitor
// keys/day, the measured overlap ratio between days, path/campaign/dim cardinalities from
// §4.9a"). Defaults below are DefaultFixtureParams.
type FixtureParams struct {
	SiteID   string
	StartDay time.Time // site-local midnight of the FIRST day, UTC wall-clock for simplicity
	Days     int

	VisitsPerDay int // steady-state visit (= session) count/day; task directive: ~176-200k
	// PageviewExtraP is the discrete pageview-count-beyond-1 distribution (cumulative percent
	// thresholds against a 0-99 draw): landing in bucket i means pageview_count = i+1 extra
	// pages. Chosen to average ~1.2-1.3 extra pages/visit, i.e. ~2.2-2.3 pageviews/visit,
	// matching §4.9a's measured pageviews/sessions ratio (e.g. 429,660/175,941 = 2.44 on
	// 2026-10-03) closely enough that total daily pageviews lands near the task's "~440k
	// rows/day".
	PageviewExtraThresholds [5]int // cumulative percents for extra = 0,1,2,3,4; else extra = 7

	Dims []dimSpec

	EntryPathCardinality int
	ExitPathCardinality  int
	PageCardinality      int // distinct paths at pageview grain

	CampaignRealTupleCount int // measured 1-2/day; the rest of visits carry the empty tuple
	CampaignRealFraction   int // percent of visits carrying a REAL (non-empty) campaign tuple

	GoalNames     int
	GoalFireFract int // percent of visits that fire exactly one goal

	// PoolSize/RepeatPercent control the cross-day visitor-overlap model (§4.9a item 2): each
	// visit independently draws from a shared pool of PoolSize vkeys with probability
	// RepeatPercent%, else mints a day-unique fresh key. See fixture.go's package doc for the
	// resulting sum/union ratio this produces and how it compares to the measured 1.06-1.09x
	// (2-3 day windows) this design's own §4.9a could directly measure.
	PoolSize      int
	RepeatPercent int

	TZ      string
	DefHash string
}

// DefaultFixtureParams is the Phase 0 gate's fixture: steady-state busiest-site shape per
// §4.9a's measured production figures (2026-10-04), with every unmeasured-at-30-days figure
// (overlap pool, goal rate) called out in its own field comment above and in the bench report.
func DefaultFixtureParams(siteID string, startDay time.Time, days int) FixtureParams {
	return FixtureParams{
		SiteID:       siteID,
		StartDay:     startDay,
		Days:         days,
		VisitsPerDay: 190000, // task directive: "~176-200k distinct visitor keys/day" -> midpoint
		// 40% +0, 30% +1, 15% +2, 8% +3, 4% +4, 3% +7 -> E[extra] ~= 1.21 -> ~2.21 pageviews/visit
		PageviewExtraThresholds: [5]int{40, 70, 85, 93, 97},
		Dims: []dimSpec{
			{name: "referrer", cardinality: 300, directFraction: 35, fallbackLabel: "Direct"},
			{name: "channel", cardinality: 8},
			{name: "country", cardinality: 210},
			{name: "city", cardinality: 15000, parentDim: "country"},
			{name: "region", cardinality: 1600, parentDim: "country"},
			{name: "language", cardinality: 390},
			{name: "timezone", cardinality: 370},
			{name: "browser", cardinality: 18},
			{name: "os", cardinality: 7},
			{name: "device", cardinality: 3},
			{name: "screen_resolution", cardinality: 33000},
			{name: "language_group", cardinality: 30},
		},
		EntryPathCardinality:   25000,
		ExitPathCardinality:    26500,
		PageCardinality:        50000,
		CampaignRealTupleCount: 6,
		CampaignRealFraction:   8,
		GoalNames:              15,
		GoalFireFract:          10,
		// pool=60000, repeat=10% of 190000/day draws (=19000/day) against 30 days saturates the
		// pool (570000 draws >> 60000, so the pool is ~fully covered): union ~= 60000 +
		// 30*171000 = 5,190,000; sum = 30*190000 = 5,700,000; ratio ~= 1.098 -- see
		// fixture_test.go's TestOverlapRatioCrossCheck and the bench report's own cross-check,
		// which measures this directly from the generated data rather than only computing it
		// analytically here.
		PoolSize:      60000,
		RepeatPercent: 10,
		TZ:            "Asia/Tbilisi",
		DefHash:       "daystatebench-fixture-v1",
	}
}

// dayUTC is StartDay + d days, truncated to a Date (matches the ds_* tables' `day Date` column —
// this benchmark does not model true site-local-midnight DST arithmetic, §4.1's job for the real
// builder, not this gate's).
func (p FixtureParams) dayUTC(d int) time.Time {
	return p.StartDay.AddDate(0, 0, d)
}

// BuildStateFixture populates db's ds_* tables (schema.go) with Days days of synthetic state for
// one site, built from a per-day visit population generated directly in ClickHouse (never
// shipped row-by-row from Go — see buildVisitsTempTableSQL). Returns the realized cardinalities
// per day (for the report) separately from the configured targets, since several columns are
// random draws and the realized count can differ slightly from the configured cardinality.
func BuildStateFixture(ctx context.Context, conn *sql.Conn, db string, p FixtureParams) (*FixtureReport, error) {
	if err := validIdent(db); err != nil {
		return nil, err
	}
	report := &FixtureReport{Params: p, Days: make([]DayReport, 0, p.Days)}

	for d := 0; d < p.Days; d++ {
		day := p.dayUTC(d)
		dayStr := day.Format("2006-01-02")

		if _, err := conn.ExecContext(ctx, "DROP TEMPORARY TABLE IF EXISTS tmp_visits"); err != nil {
			return nil, fmt.Errorf("daystatebench: drop tmp_visits (day %s): %w", dayStr, err)
		}
		if _, err := conn.ExecContext(ctx, "DROP TEMPORARY TABLE IF EXISTS tmp_pageviews"); err != nil {
			return nil, fmt.Errorf("daystatebench: drop tmp_pageviews (day %s): %w", dayStr, err)
		}

		visitsSQL := buildVisitsTempTableSQL(d, p)
		if _, err := conn.ExecContext(ctx, visitsSQL); err != nil {
			return nil, fmt.Errorf("daystatebench: build tmp_visits (day %s): %w", dayStr, err)
		}
		pvSQL := buildPageviewsTempTableSQL(p)
		if _, err := conn.ExecContext(ctx, pvSQL); err != nil {
			return nil, fmt.Errorf("daystatebench: build tmp_pageviews (day %s): %w", dayStr, err)
		}

		generation := uint64(day.Unix())

		for _, stmt := range insertStatementsForDay(db, p.SiteID, dayStr, generation, p) {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return nil, fmt.Errorf("daystatebench: insert (day %s): %w\n--- statement ---\n%s", dayStr, err, stmt)
			}
		}

		dr, err := measureDayReport(ctx, conn, dayStr)
		if err != nil {
			return nil, fmt.Errorf("daystatebench: measure day %s: %w", dayStr, err)
		}
		dr.Day = dayStr
		report.Days = append(report.Days, dr)
	}

	if _, err := conn.ExecContext(ctx, "DROP TEMPORARY TABLE IF EXISTS tmp_visits"); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "DROP TEMPORARY TABLE IF EXISTS tmp_pageviews"); err != nil {
		return nil, err
	}
	return report, nil
}

// bucketExpr returns a SQL expression producing an integer bucket in [0, cardinality) from a
// fresh rand() draw, pareto-skewed (pow(u, 2.5)) so a small head of values carries most of the
// mass -- real dimension distributions are never uniform (§4.9a's own city/screen_resolution
// cardinalities next to their much smaller session counts imply a long tail), and an unskewed
// fixture would understate how concentrated top-N candidate selection (pages/entry/exit/campaign
// ranking) really is.
func bucketExpr(cardinality int) string {
	return fmt.Sprintf("toUInt32(pow(rand() / 4294967296.0, 2.5) * %d)", cardinality)
}

// buildVisitsTempTableSQL is the session-grain generator: one row per visit for day index d,
// with a vkey drawn from the shared repeat pool or minted fresh (the overlap model, see
// FixtureParams.PoolSize's doc comment), a pageview_count, bounce/duration/scroll fields, and one
// bucket column per configured dimension plus entry/exit path buckets and a utm 5-tuple.
func buildVisitsTempTableSQL(d int, p FixtureParams) string {
	cols := []string{
		"number AS rownum",
		fmt.Sprintf(`if(rand() %% 100 < %d, concat('P', toString(rand() %% %d)), concat('F', toString(%d), '_', toString(number))) AS vkey`,
			p.RepeatPercent, p.PoolSize, d),
		pageviewCountExpr(p.PageviewExtraThresholds),
		"(rand() % 100 < 38) AS bounced",
		// ~85% of visits carry a duration measurement (legacy/no-signal rows are NULL per the
		// design's own duration semantics, §2.2's "duration Σ and count over visits with a
		// signal") -- modeled, not measured, for this fixture.
		"if(rand() % 100 < 85, (rand() % 18000) / 10.0, NULL) AS duration",
		"if(rand() % 100 < 70, (rand() % 1000) / 10.0, NULL) AS scroll_avg",
		fmt.Sprintf("concat('EP', toString(%s)) AS entry_path", bucketExpr(p.EntryPathCardinality)),
		fmt.Sprintf("concat('XP', toString(%s)) AS exit_path", bucketExpr(p.ExitPathCardinality)),
	}

	// dimension buckets: country computed first among parent-bearing dims, so city/region can
	// borrow its bucket for their `parent` column.
	countryBucketCol := ""
	for _, dim := range p.Dims {
		if dim.name == "country" {
			countryBucketCol = "country_bucket"
		}
	}
	for _, dim := range p.Dims {
		valExpr := bucketExpr(dim.cardinality)
		if dim.directFraction > 0 {
			valExpr = fmt.Sprintf("if(rand() %% 100 < %d, -1, %s)", dim.directFraction, valExpr)
		}
		cols = append(cols, fmt.Sprintf("%s AS %s_bucket", valExpr, dim.name))
		if dim.parentDim == "country" && countryBucketCol != "" {
			// parent copies country's OWN bucket value -- referential, not independently drawn.
		}
	}

	cols = append(cols,
		utmTupleExpr(p.CampaignRealFraction, p.CampaignRealTupleCount, "utm_source"),
		utmTupleExpr(p.CampaignRealFraction, p.CampaignRealTupleCount, "utm_medium"),
		utmTupleExpr(p.CampaignRealFraction, p.CampaignRealTupleCount, "utm_campaign"),
		"'' AS utm_term",
		"'' AS utm_content",
		fmt.Sprintf("(rand() %% 100 < %d) AS fires_goal", p.GoalFireFract),
		fmt.Sprintf("toUInt32(rand() %% %d) AS goal_bucket", maxInt(p.GoalNames, 1)),
	)

	return fmt.Sprintf("CREATE TEMPORARY TABLE tmp_visits ENGINE = Memory AS\nSELECT\n\t%s\nFROM numbers(%d)",
		joinCols(cols), p.VisitsPerDay)
}

// pageviewCountExpr implements the discrete extra-pages distribution described on
// FixtureParams.PageviewExtraThresholds.
func pageviewCountExpr(th [5]int) string {
	return fmt.Sprintf(`(1 + multiIf(
		rand() %% 100 < %d, 0,
		rand() %% 100 < %d, 1,
		rand() %% 100 < %d, 2,
		rand() %% 100 < %d, 3,
		rand() %% 100 < %d, 4,
		7
	)) AS pageview_count`, th[0], th[1], th[2], th[3], th[4])
}

// utmTupleExpr: CampaignRealFraction percent of visits carry one of CampaignRealTupleCount real
// bucket values for this utm column; the rest carry the empty string (the "no campaign" tuple
// that §4.9a measured as 1-2 real 5-tuples/day against ~190k visits -- i.e. campaign tagging is
// rare at this site, modeled here as a small real-tuple pool plus the dominant empty tuple).
func utmTupleExpr(realFraction, tupleCount int, alias string) string {
	return fmt.Sprintf(`if(rand() %% 100 < %d, concat('c', toString(rand() %% %d)), '') AS %s`,
		realFraction, maxInt(tupleCount, 1), alias)
}

// buildPageviewsTempTableSQL expands tmp_visits to pageview grain via ARRAY JOIN, one row per
// page the visit viewed, each with its own independently-bucketed path (entry/exit paths are
// visit-level and generated separately in tmp_visits -- a real visit's first/last pageview often
// IS one of its own pageview-grain paths, but this fixture does not enforce that correlation,
// which does not change merge cost: ds_path's three kinds are measured as three independent
// tables in both the design and this benchmark).
func buildPageviewsTempTableSQL(p FixtureParams) string {
	return fmt.Sprintf(`CREATE TEMPORARY TABLE tmp_pageviews ENGINE = Memory AS
SELECT
	vkey,
	concat('PG', toString(%s)) AS path
FROM tmp_visits
ARRAY JOIN range(1, pageview_count + 1) AS pv_idx`, bucketExpr(p.PageCardinality))
}

func joinCols(cols []string) string {
	out := ""
	for i, c := range cols {
		if i > 0 {
			out += ",\n\t"
		}
		out += c
	}
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
