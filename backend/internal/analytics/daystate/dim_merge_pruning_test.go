package daystate_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-293 — exact-threshold pruning for MergeDimSQL's visitor-ranked merge.
// merge.go's own doc comment on MergeDimSQL carries the correctness proof this file exercises;
// an internal note §4.9a names the technique.
// ══════════════════════════════════════════════════════════════════════════

// mergeDimWithLimit is mergeDim's twin with an explicit {dim_limit:UInt32} instead of this
// file's sibling's fixed dimMergeTestLimit — the knob the production read path actually varies
// per request (daystate_read.go's daystateDimLimit), which the tests below need to turn low
// enough to exercise real pruning against a long-tail fixture.
func mergeDimWithLimit(t *testing.T, db *sql.DB, siteID, dim string, days []time.Time, gens []uint64, limit uint32) []dimRow {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), daystate.MergeDimSQL(dim, false),
		chdriver.Named("site_id", siteID), chdriver.Named("days", utcDays(days)), chdriver.Named("generations", gens),
		chdriver.Named("hide_unknown", uint8(0)), chdriver.Named("dim_limit", limit))
	if err != nil {
		t.Fatalf("mergeDimWithLimit(%s, limit=%d) query: %v", dim, limit, err)
	}
	defer rows.Close()
	var out []dimRow
	for rows.Next() {
		var r dimRow
		if err := rows.Scan(&r.Value, &r.Parent, &r.Pageviews, &r.Visitors, &r.BounceRate, &r.AvgDuration); err != nil {
			t.Fatalf("mergeDimWithLimit(%s) scan: %v", dim, err)
		}
		out = append(out, r)
	}
	return out
}

// sortAndTruncateDimRows reproduces, bit for bit, the Go-side ranking daystate_read.go's own
// mergeDim (the stable sort) and truncateDimRows (the slice) apply to whatever SQL hands back —
// the SAME two steps both the pruned production statement and this file's frozen pre-PULSE-293
// copy of the unpruned one rely on to reach a final, bounded answer. Reproduced here, rather than
// exported from chdash (an unexported pair, by design — daystate_read.go's own doc comment), so
// this file compares what the PRODUCTION code path actually PRODUCES, not merely what its SQL
// returns before that final step.
func sortAndTruncateDimRows(rows []dimRow, limit int) []dimRow {
	out := make([]dimRow, len(rows))
	copy(out, rows)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Visitors != out[j].Visitors {
			return out[i].Visitors > out[j].Visitors
		}
		if out[i].Pageviews != out[j].Pageviews {
			return out[i].Pageviews > out[j].Pageviews
		}
		if out[i].Value != out[j].Value {
			return out[i].Value < out[j].Value
		}
		return out[i].Parent < out[j].Parent
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// oldUnprunedMergeDimSQL is a FROZEN copy of MergeDimSQL exactly as it read before PULSE-293 (one
// GROUP BY, one uniqExactMerge over every value in range, no candidate selection at all) — kept
// here, test-only, so TestMergeDimPruningLongTailMatchesOldAndOracle can prove the pruned
// statement agrees with what the un-pruned one would have returned, independent of any drift
// between daystate's own merge and the raw single-pass engine (dsRawDashboard's oracle) that
// would otherwise be indistinguishable from a pruning bug. Built from EXPORTED pieces only
// (daystate.TableName) — merge.go's own tierUnion/pinnedGenerations/dimCols are unexported, and
// this file is an external test package (daystate_test, like every other file here) specifically
// so it can also import chdash for the oracle, which daystate itself cannot (import cycle).
func oldUnprunedMergeDimSQL(dimKey string) string {
	const dimCols = `site_id, day, generation, dim, value, parent, pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, visitors`
	tierUnion := fmt.Sprintf(`(
		SELECT %[2]s FROM %[1]s WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}
		UNION ALL
		SELECT %[2]s FROM %[3]s WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}
	)`, daystate.TableName("ds_dim", daystate.Settled), dimCols, daystate.TableName("ds_dim", daystate.Settling))
	const pinnedGenerations = `(
		SELECT day, generation FROM (
			SELECT {days:Array(Date)} AS d, {generations:Array(UInt64)} AS g
		) ARRAY JOIN d AS day, g AS generation
	)`
	return fmt.Sprintf(`WITH cur AS (
			SELECT d.* FROM %s d
			INNER JOIN %s m ON m.day = d.day AND m.generation = d.generation
			WHERE d.dim = '%s'
		)
		SELECT value, parent,
			coalesce(sum(pageviews), 0) AS pageviews,
			uniqExactMerge(visitors) AS visitors,
			toFloat64(sum(bounce_visits)) / nullIf(toFloat64(sum(visits)), 0) * 100 AS bounce_rate,
			sum(duration_sum) / nullIf(toFloat64(sum(duration_measured_visits)), 0) AS avg_duration
		FROM cur
		GROUP BY value, parent
		ORDER BY visitors DESC, pageviews DESC`, tierUnion, pinnedGenerations, dimKey)
}

func mergeDimOld(t *testing.T, db *sql.DB, siteID, dim string, days []time.Time, gens []uint64) []dimRow {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), oldUnprunedMergeDimSQL(dim),
		chdriver.Named("site_id", siteID), chdriver.Named("days", utcDays(days)), chdriver.Named("generations", gens))
	if err != nil {
		t.Fatalf("mergeDimOld(%s) query: %v", dim, err)
	}
	defer rows.Close()
	var out []dimRow
	for rows.Next() {
		var r dimRow
		if err := rows.Scan(&r.Value, &r.Parent, &r.Pageviews, &r.Visitors, &r.BounceRate, &r.AvgDuration); err != nil {
			t.Fatalf("mergeDimOld(%s) scan: %v", dim, err)
		}
		out = append(out, r)
	}
	return out
}

// addSpreadReferrer seeds `pageviews` events for one referrer value, each from its OWN distinct
// session/visitor — visitors ends up EQUAL to pageviews for this value (the most "visitor-dense"
// shape a dimension row can have).
func addSpreadReferrer(events *[]rawEvent, day time.Time, value string, pageviews int) {
	for e := 0; e < pageviews; e++ {
		sid := fmt.Sprintf("%s-s%d", value, e)
		*events = append(*events, rawEvent{sessionID: sid, visitorID: sid, path: "/", referrer: value,
			ts: day.Add(time.Duration(9*3600+e) * time.Second)})
	}
}

// addConcentratedReferrer seeds `pageviews` events for one referrer value, all from the SAME
// session/visitor — visitors is always 1 regardless of pageviews, the anti-correlated shape
// (arbitrarily many pageviews, one person) that stresses the pageviews>=visitors bound pruning
// relies on.
func addConcentratedReferrer(events *[]rawEvent, day time.Time, value string, pageviews int) {
	sid := value + "-shared"
	for e := 0; e < pageviews; e++ {
		*events = append(*events, rawEvent{sessionID: sid, visitorID: sid, path: "/", referrer: value,
			ts: day.Add(time.Duration(9*3600+e) * time.Second)})
	}
}

// longTailReferrerFixture seeds ONE site-local day with 310 distinct `referrer` values in four
// groups, deliberately shaped to cover every case PULSE-293's pruning formula must get right:
//
//   - 10 "top" values, visitors=pageviews=3 (spread): the true top-10 by visitors — a CLEAN TIE
//     across exactly all 10, so a correct implementation must include every one of them, never
//     drop one to an off-by-one in the threshold.
//   - 95 "mid" values, visitors=pageviews=2 (spread): together with "top" that is 105 values with
//     visitors>=2, 5 more than limit=100 — a TIE STRADDLING THE CUT: exactly 90 of these 95 belong
//     in a true top-100, and which 90 is decided by the SAME (value, parent) tie-break the live
//     engine's own ORDER BY already applies, not by this file.
//   - 5 "trap" values, pageviews=10, visitors=1 (concentrated): HIGH pageviews, LOW visitors — the
//     anti-correlated case that can dominate `topk` (merge.go's own candidate-selection CTE) by
//     pageviews alone while being nowhere near the true top by visitors. With dim_limit=10, these
//     5 alone fill half of `topk`; with dim_limit=100 they fill 5 of it — in both cases they drag
//     V_N down to 1, the WORST case for the optimisation (it ends up pruning nothing) and exactly
//     the case the correctness proof (merge.go's MergeDimSQL doc comment) has to hold under.
//   - 200 "noise" values, pageviews=1, visitors=1: pure long tail, never close to either cut,
//     bringing the total past the "hundreds" the task's own equivalence test asks for.
func longTailReferrerFixture(t *testing.T, db *sql.DB) (siteID string, loc *time.Location, day time.Time, gens []uint64) {
	t.Helper()
	siteID = uuid.New().String()
	loc = mustLoc(t, "Europe/Brussels")
	day = time.Date(2026, 9, 1, 0, 0, 0, 0, loc)

	var events []rawEvent
	for i := 0; i < 10; i++ {
		addSpreadReferrer(&events, day, fmt.Sprintf("top-%03d", i), 3)
	}
	for i := 0; i < 95; i++ {
		addSpreadReferrer(&events, day, fmt.Sprintf("mid-%03d", i), 2)
	}
	for i := 0; i < 5; i++ {
		addConcentratedReferrer(&events, day, fmt.Sprintf("trap-%03d", i), 10)
	}
	for i := 0; i < 200; i++ {
		addConcentratedReferrer(&events, day, fmt.Sprintf("noise-%03d", i), 1)
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 50000)

	res := buildDay(t, db, siteID, day, loc)
	return siteID, loc, day, []uint64{res.Generation}
}

// TestMergeDimPruningLongTailMatchesOldAndOracle is the task's own explicit ask: an equivalence
// test with a long tail (hundreds of values, ties at the cut, values with high pageviews but few
// visitors and vice versa) proving the pruned merge equals BOTH the un-pruned merge (mergeDimOld,
// the frozen pre-PULSE-293 statement) AND the raw oracle (the live single-pass ClickHouse engine,
// dsRawDashboard-shaped but with an explicit Limit), at limit 10 and limit 100.
func TestMergeDimPruningLongTailMatchesOldAndOracle(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID, loc, day, gens := longTailReferrerFixture(t, db)
	days := []time.Time{day}
	end := day.AddDate(0, 0, 1)

	chClient := dsChClient(t, addr)

	oldRows := mergeDimOld(t, db, siteID, "referrer", days, gens)
	if len(oldRows) != 310 {
		t.Fatalf("fixture sanity: expected 310 distinct referrer values, oldRows has %d", len(oldRows))
	}

	for _, limit := range []int{10, 100} {
		limit := limit
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			pruned := sortAndTruncateDimRows(mergeDimWithLimit(t, db, siteID, "referrer", days, gens, uint32(limit)), limit)
			oldTruncated := sortAndTruncateDimRows(oldRows, limit)

			rawIn := database.TodaySinglePassInput{
				SiteID: siteID, StartDate: day, EndDate: end.Add(-time.Microsecond),
				Timezone: loc.String(), Loc: loc, SeriesEnd: end.Add(-time.Microsecond),
				Interval: "day", Limit: limit, CountryLimit: 250, GoalsLimit: 100,
			}
			raw, err := chClient.GetDashboardCH(context.Background(), rawIn, time.Now(), 5*time.Second)
			if err != nil {
				t.Fatalf("raw GetDashboardCH: %v", err)
			}

			if len(pruned) != limit {
				t.Fatalf("pruned result length = %d, want exactly %d", len(pruned), limit)
			}
			if len(oldTruncated) != limit {
				t.Fatalf("fixture sanity: old-unpruned truncated length = %d, want %d", len(oldTruncated), limit)
			}
			if len(raw.TopReferrers) != limit {
				t.Fatalf("oracle TopReferrers length = %d, want %d", len(raw.TopReferrers), limit)
			}

			for i := range pruned {
				p, o := pruned[i], oldTruncated[i]
				if p.Value != o.Value || p.Visitors != o.Visitors || p.Pageviews != o.Pageviews {
					t.Errorf("row %d: pruned=%+v old-unpruned=%+v disagree", i, p, o)
				}
				r := raw.TopReferrers[i]
				if p.Value != r.Referrer || p.Visitors != int64(r.Visitors) || p.Pageviews != int64(r.Pageviews) {
					t.Errorf("row %d: pruned={%s pv=%d vis=%d} oracle={%s pv=%d vis=%d} disagree",
						i, p.Value, p.Pageviews, p.Visitors, r.Referrer, r.Pageviews, r.Visitors)
				}
			}
		})
	}
}

// TestMergeDimPruningZeroLimitMergesEveryValue proves daystateDimLimit's "" -> 0 resolution
// (daystate_read.go, bound by channel/language_group — MergeDimSQL's own doc comment) is not a
// special case the SQL needs: dim_limit=0 must merge and return every value, identical to the
// generously-high-limit call every other equivalence test in this package already makes.
func TestMergeDimPruningZeroLimitMergesEveryValue(t *testing.T) {
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID, _, day, gens := longTailReferrerFixture(t, db)
	days := []time.Time{day}

	zero := mergeDimWithLimit(t, db, siteID, "referrer", days, gens, 0)
	everyone := mergeDim(t, db, siteID, "referrer", days, gens) // dimMergeTestLimit (1000) — comfortably above 310

	if len(zero) != 310 || len(everyone) != 310 {
		t.Fatalf("dim_limit=0 returned %d rows, dim_limit=1000 returned %d, want 310 both", len(zero), len(everyone))
	}
	byValue := make(map[string]dimRow, len(zero))
	for _, r := range zero {
		byValue[r.Value] = r
	}
	for _, want := range everyone {
		got, ok := byValue[want.Value]
		if !ok || got.Visitors != want.Visitors || got.Pageviews != want.Pageviews {
			t.Errorf("value %s: dim_limit=0 gave %+v, want %+v", want.Value, got, want)
		}
	}
}

// TestMergeDimPruningMutationWrongThresholdDiverges is the task's own mutation check: a
// deliberately wrong threshold — "the K-th largest PAGEVIEWS value itself", MergePathSQL's own
// single-level formula misapplied to a visitor-ranked card — on a fixture engineered so the two
// formulas disagree, proving this suite would actually catch the mutation merge.go's own doc
// comment warns against, not merely that the real formula happens to look reasonable.
//
// Fixture: 10 "trap" values at pageviews=1000 (concentrated, visitors=1) and 20 "real" values at
// pageviews=50 (spread, visitors=50), limit=10. The CORRECT formula's topk (top 10 by pageviews)
// is exactly the 10 traps, so V_N = min(visitors among them) = 1, the final filter (pageviews>=1)
// keeps everyone, and the true top 10 by visitors — the "real" values, each at 50 — wins. The
// WRONG formula instead takes the 10th-largest PAGEVIEWS value directly as the threshold: with
// exactly 10 traps at pageviews=100 (comfortably above every "real" value's 50), that value IS
// 100, so its filter (pageviews>=100) admits ONLY the 10 traps — the 20 "real" values are dropped
// before their exact visitors are ever merged, and the wrong statement reports the traps
// (visitors=1 each) as the top 10.
func TestMergeDimPruningMutationWrongThresholdDiverges(t *testing.T) {
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	day := time.Date(2026, 9, 2, 0, 0, 0, 0, loc)

	var events []rawEvent
	for i := 0; i < 10; i++ {
		addConcentratedReferrer(&events, day, fmt.Sprintf("trap-%03d", i), 100)
	}
	for i := 0; i < 20; i++ {
		addSpreadReferrer(&events, day, fmt.Sprintf("real-%03d", i), 50)
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 50100)
	res := buildDay(t, db, siteID, day, loc)
	days := []time.Time{day}
	gens := []uint64{res.Generation}

	const limit = 10

	correct := sortAndTruncateDimRows(mergeDimWithLimit(t, db, siteID, "referrer", days, gens, uint32(limit)), limit)
	if len(correct) != limit {
		t.Fatalf("correct formula returned %d rows, want %d", len(correct), limit)
	}
	for _, r := range correct {
		if r.Visitors != 50 {
			t.Fatalf("REGRESSION: correct formula's top row has visitors=%d, want 50 (a 'real' value) — got %+v", r.Visitors, r)
		}
	}

	wrongRows := runWrongThresholdMergeDim(t, db, siteID, "referrer", days, gens, limit)
	wrongTruncated := sortAndTruncateDimRows(wrongRows, limit)
	if len(wrongTruncated) != limit {
		t.Fatalf("mutant formula returned %d rows, want %d", len(wrongTruncated), limit)
	}
	for _, r := range wrongTruncated {
		if r.Visitors != 1 {
			t.Fatalf("mutant-formula fixture sanity: expected every mutant row to be a trap (visitors=1), got %+v — the fixture no longer discriminates", r)
		}
	}

	t.Logf("mutation check: correct formula's top row=%+v, wrong-threshold formula's top row=%+v — they disagree, as they must", correct[0], wrongTruncated[0])
}

// wrongThresholdMergeDimSQL is the deliberately WRONG statement
// TestMergeDimPruningMutationWrongThresholdDiverges exists to kill: it reuses MergePathSQL's own
// single-level "Kth-largest-of-the-ranking-column-itself" threshold form (merge.go's MergePathSQL,
// `cand`'s nested scalar subquery), valid there because pages/entry/exit rank by the SAME additive
// column they threshold on, but invalid for a dimension card, which ranks by the exact-merged
// `visitors` while thresholding on the additive `pageviews` proxy — exactly the distinction
// MergeDimSQL's own doc comment draws out. This function is NEVER called from production code; it
// exists only so the test above can prove the distinction matters.
func wrongThresholdMergeDimSQL(dimKey string) string {
	const dimCols = `site_id, day, generation, dim, value, parent, pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, visitors`
	tierUnion := fmt.Sprintf(`(
		SELECT %[2]s FROM %[1]s WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}
		UNION ALL
		SELECT %[2]s FROM %[3]s WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}
	)`, daystate.TableName("ds_dim", daystate.Settled), dimCols, daystate.TableName("ds_dim", daystate.Settling))
	const pinnedGenerations = `(
		SELECT day, generation FROM (
			SELECT {days:Array(Date)} AS d, {generations:Array(UInt64)} AS g
		) ARRAY JOIN d AS day, g AS generation
	)`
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
		),
		cand AS (
			SELECT value, parent FROM cheap WHERE pageviews >= (
				SELECT coalesce(min(pageviews), 0) FROM (
					SELECT pageviews FROM cheap ORDER BY pageviews DESC LIMIT {dim_limit:UInt32}
				)
			)
		)
		SELECT c.value AS value, c.parent AS parent, c.pageviews,
			uniqExactMerge(cur.visitors) AS visitors,
			toFloat64(c.bounce_visits) / nullIf(toFloat64(c.visits), 0) * 100 AS bounce_rate,
			c.duration_sum / nullIf(toFloat64(c.duration_measured_visits), 0) AS avg_duration
		FROM cheap c
		INNER JOIN cand ON cand.value = c.value AND cand.parent = c.parent
		LEFT JOIN cur ON cur.value = c.value AND cur.parent = c.parent
		GROUP BY c.value, c.parent, c.pageviews, c.bounce_visits, c.visits, c.duration_sum, c.duration_measured_visits
		ORDER BY visitors DESC, c.pageviews DESC`, tierUnion, pinnedGenerations, dimKey)
}

func runWrongThresholdMergeDim(t *testing.T, db *sql.DB, siteID, dim string, days []time.Time, gens []uint64, limit uint32) []dimRow {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), wrongThresholdMergeDimSQL(dim),
		chdriver.Named("site_id", siteID), chdriver.Named("days", utcDays(days)), chdriver.Named("generations", gens),
		chdriver.Named("dim_limit", limit))
	if err != nil {
		t.Fatalf("runWrongThresholdMergeDim(%s) query: %v", dim, err)
	}
	defer rows.Close()
	var out []dimRow
	for rows.Next() {
		var r dimRow
		if err := rows.Scan(&r.Value, &r.Parent, &r.Pageviews, &r.Visitors, &r.BounceRate, &r.AvgDuration); err != nil {
			t.Fatalf("runWrongThresholdMergeDim(%s) scan: %v", dim, err)
		}
		out = append(out, r)
	}
	return out
}

// ══════════════════════════════════════════════════════════════════════════
// Memory non-regression — the review finding on the first cut of this statement (its own
// MergeDimSQL doc comment, "JOIN DIRECTION, NOT JUST THE FILTER"): the pruned statement passed
// every equivalence/mutation test above while using MORE ClickHouse memory than the un-pruned
// statement it replaced, on a realistic long-tail shape. Correctness tests cannot catch that —
// this one reads the server's own system.query_log.memory_usage for both statements on a
// 300,000-value, Pareto-skewed fixture (sized to the busiest site's own measured 485k
// pageviews/day, merge.go's doc comment carries the full before/after table) and fails if the
// pruned statement is not actually cheaper.
// ══════════════════════════════════════════════════════════════════════════

// skewedLongTailFixture seeds siteID/day with `cardinality` distinct `referrer` values built
// directly against ds_dim (never through the raw-event build — a realistic-shaped fixture this
// large would cost real minutes through Go-side event generation and gains nothing from it: this
// test proves a MEMORY property of MergeDimSQL's own statement text, not a build-correctness
// property, which the long-tail equivalence test above already covers end to end). Each distinct
// value's `visitors` state merges from its own pageview count worth of distinct synthetic keys
// (pageviews == visitors per value), the single WORST case for uniqExact state size and so a
// conservative, not optimistic, memory reading. Values are assigned to a Pareto-skewed bucket
// (exponent 2.2, daystatebench's own bucketExpr shape) via a deterministic hash rather than
// rand(), so the fixture is reproducible across runs.
func skewedLongTailFixture(t *testing.T, db *sql.DB, cardinality, totalEvents int) (siteID, day string, gen uint64, stateRows uint64) {
	t.Helper()
	siteID = uuid.New().String()
	day = "2026-09-20"
	gen = uint64(time.Now().UnixNano())
	q := fmt.Sprintf(`
		INSERT INTO ds_dim (site_id, day, generation, dim, value, parent, pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, visitors)
		SELECT toUUID('%s'), toDate('%s'), %d, 'referrer',
			concat('pref', toString(bucket)) AS value, '' AS parent,
			count() AS pageviews, count() AS visits, 0, 0, 0,
			uniqExactState(toString(n)) AS visitors
		FROM (
			SELECT number AS n,
				toUInt32(pow((cityHash64(n, 17) %% 1000000) / 1000000.0, 2.2) * %d) AS bucket
			FROM numbers(%d)
		)
		GROUP BY bucket`, siteID, day, gen, cardinality, totalEvents)
	if _, err := db.ExecContext(context.Background(), q); err != nil {
		t.Fatalf("skewedLongTailFixture: insert: %v", err)
	}
	if err := db.QueryRowContext(context.Background(),
		`SELECT count() FROM ds_dim WHERE site_id = {s:UUID} AND day = {d:Date} AND generation = {g:UInt64} AND dim = 'referrer'`,
		chdriver.Named("s", siteID), chdriver.Named("d", day), chdriver.Named("g", gen)).Scan(&stateRows); err != nil {
		t.Fatalf("skewedLongTailFixture: count state rows: %v", err)
	}
	return siteID, day, gen, stateRows
}

// dimGroupInsert inserts groupCount distinct dimension VALUES directly into ds_dim, each merging
// to EXACTLY visitorsPerGroup distinct visitors (via a fresh uniqExactState per group) and
// carrying pageviewsPerGroup pageviews — the controlled shape a memory-only test needs, built in
// one ClickHouse-side INSERT ... SELECT rather than one Go round trip per raw event (dsSeed's own
// cost at this scale, see TestMergeDimPruningMemoryMutationCheckDimLimitZero's doc comment).
// saltOffset keeps two calls against the SAME (site, day, generation) from colliding on visitor
// identity across groups.
func dimGroupInsert(t *testing.T, db *sql.DB, siteID, day string, gen uint64, dim, valuePrefix string, groupCount, pageviewsPerGroup, visitorsPerGroup, saltOffset int) {
	t.Helper()
	v := visitorsPerGroup
	if v < 1 {
		v = 1
	}
	q := fmt.Sprintf(`
		INSERT INTO ds_dim (site_id, day, generation, dim, value, parent, pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, visitors)
		SELECT toUUID('%s'), toDate('%s'), %d, '%s',
			concat('%s', toString(g)) AS value, '' AS parent,
			%d AS pageviews, %d AS visits, 0 AS bounce_visits, 0 AS duration_sum, 0 AS duration_measured_visits,
			uniqExactState(toString(cityHash64(%d, g, i))) AS visitors
		FROM (SELECT number AS g FROM numbers(%d))
		ARRAY JOIN range(%d) AS i
		GROUP BY g`,
		siteID, day, gen, dim, valuePrefix, pageviewsPerGroup, pageviewsPerGroup, saltOffset, groupCount, v)
	if _, err := db.ExecContext(context.Background(), q); err != nil {
		t.Fatalf("dimGroupInsert(%s): %v", valuePrefix, err)
	}
}

// chQueryMemoryUsage runs query once under a fresh query id and reads memory_usage back from
// system.query_log (SYSTEM FLUSH LOGS first — the table is buffered, so an immediate read can
// otherwise race an empty result, the same reasoning daystatebench's own flushAndReadQueryLog
// carries).
func chQueryMemoryUsage(t *testing.T, db *sql.DB, label, query string, params map[string]any) uint64 {
	t.Helper()
	ctx := context.Background()
	qid := uuid.New().String()
	args := make([]any, 0, len(params))
	for k, v := range params {
		args = append(args, chdriver.Named(k, v))
	}
	rows, err := db.QueryContext(chdriver.Context(ctx, chdriver.WithQueryID(qid)), query, args...)
	if err != nil {
		t.Fatalf("%s: query: %v", label, err)
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("%s: rows: %v", label, err)
	}
	rows.Close()
	if _, err := db.ExecContext(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("%s: flush logs: %v", label, err)
	}
	var mem uint64
	row := db.QueryRowContext(ctx, `
		SELECT memory_usage FROM system.query_log
		WHERE query_id = {qid:String} AND type = 'QueryFinish'
		ORDER BY event_time_microseconds DESC LIMIT 1`, chdriver.Named("qid", qid))
	if err := row.Scan(&mem); err != nil {
		t.Fatalf("%s: query_log scan (qid=%s): %v", label, qid, err)
	}
	return mem
}

// TestMergeDimPruningMemoryDoesNotRegressOnRealisticLongTail is the task's own gate #5 check,
// made permanent: the pruned statement must use LESS memory than the un-pruned one it replaced on
// a realistic (non-adversarial) long tail, not merely return fewer rows. A generous 1.25x margin
// (not a strict "<") absorbs ordinary run-to-run ClickHouse accounting noise without masking a
// real regression the size of the one this test is named for (the first cut of this statement
// measured 1.12x-2.25x WORSE across every realistic shape tried, merge.go's own doc comment has
// the numbers) — see TestMergeDimPruningMutationWrongThresholdDiverges above for the matching
// CORRECTNESS mutation check; this is its MEMORY twin.
func TestMergeDimPruningMemoryDoesNotRegressOnRealisticLongTail(t *testing.T) {
	// Opt-in: the fixture needs well over 1.35 GiB of ClickHouse server memory, which is all
	// CI's ClickHouse service container has (CI 2378 failed the fixture INSERT with "(total)
	// memory limit exceeded"). Run with TEST_DAYSTATE_MEMORY=1 against a larger server.
	if os.Getenv("TEST_DAYSTATE_MEMORY") != "1" {
		t.Skip("memory-regression fixture needs a ClickHouse server with more than 1.35 GiB; set TEST_DAYSTATE_MEMORY=1")
	}
	db := dsDB(t)
	dsApplySchema(t, db)

	const cardinality = 300000
	const totalEvents = 2400000 // ~485k pageviews/day x 5 days, the busiest site's own measured shape
	siteID, day, gen, stateRows := skewedLongTailFixture(t, db, cardinality, totalEvents)
	if stateRows < 250000 {
		t.Fatalf("fixture sanity: only %d distinct referrer state rows, want comfortably over 250,000", stateRows)
	}

	days := []string{day}
	gens := []uint64{gen}
	params := map[string]any{"site_id": siteID, "days": days, "generations": gens}
	prunedParams := map[string]any{"site_id": siteID, "days": days, "generations": gens, "hide_unknown": uint8(0), "dim_limit": uint32(100)}

	oldMem := chQueryMemoryUsage(t, db, "old unpruned", oldUnprunedMergeDimSQL("referrer"), params)
	newMem := chQueryMemoryUsage(t, db, "pruned (current)", daystate.MergeDimSQL("referrer", false), prunedParams)

	t.Logf("%d-value Pareto-skewed fixture: old unpruned = %d bytes (%.1f MB), pruned = %d bytes (%.1f MB)",
		stateRows, oldMem, float64(oldMem)/1e6, newMem, float64(newMem)/1e6)

	if margin := float64(oldMem) * 1.25; float64(newMem) > margin {
		t.Fatalf("REGRESSION: pruned statement used %d bytes (%.1f MB), old unpruned used %d bytes (%.1f MB) — "+
			"pruning must not cost MORE memory than the statement it replaces (1.25x margin = %.0f bytes)",
			newMem, float64(newMem)/1e6, oldMem, float64(oldMem)/1e6, margin)
	}
}

// TestMergeDimPruningMemoryMutationCheckDimLimitZero is this suite's MEMORY mutation check,
// matching TestMergeDimPruningMutationWrongThresholdDiverges's correctness one: it runs against
// the FROZEN first-cut statement the review actually caught (joinThenFilterMergeDimSQL below,
// textually identical to the version merge.go shipped before the "JOIN DIRECTION" fix) and proves
// IT fails the same 1.25x margin the real statement passes — demonstrating this test would have
// caught the regression, not merely that the current statement happens to look fine. dim_limit=0
// (channel/language_group's own real bind, never adversarial) is the shape that regressed hardest
// in review (2.22x measured) because a LEFT JOIN against the full, unfiltered `cur` relation costs
// the same regardless of how generous the filter ends up being.
func TestMergeDimPruningMemoryMutationCheckDimLimitZero(t *testing.T) {
	// Opt-in: the fixture needs well over 1.35 GiB of ClickHouse server memory, which is all
	// CI's ClickHouse service container has (CI 2378 failed the fixture INSERT with "(total)
	// memory limit exceeded"). Run with TEST_DAYSTATE_MEMORY=1 against a larger server.
	if os.Getenv("TEST_DAYSTATE_MEMORY") != "1" {
		t.Skip("memory-regression fixture needs a ClickHouse server with more than 1.35 GiB; set TEST_DAYSTATE_MEMORY=1")
	}
	db := dsDB(t)
	dsApplySchema(t, db)

	// Built directly against ds_dim (dimGroupInsert below), never through dsSeed's raw-event
	// pipeline: dsSeed is one INSERT round trip per event, fine for the hundreds this package's
	// other fixtures use, far too slow for the hundreds of thousands of pageviews a real
	// memory-mutation check needs — this test proves a property of MergeDimSQL's OWN statement
	// text given a ds_dim shape, not a build-correctness property (the long-tail equivalence test
	// above already builds through the real pipeline end to end).
	siteID := uuid.New().String()
	const day = "2026-09-21"
	gen := uint64(time.Now().UnixNano())
	dimGroupInsert(t, db, siteID, day, gen, "referrer", "hot", 100, 2000, 2000, 21)
	dimGroupInsert(t, db, siteID, day, gen, "referrer", "mid", 2000, 300, 300, 22)
	days := []string{day}
	gens := []uint64{gen}

	params := map[string]any{"site_id": siteID, "days": days, "generations": gens}
	prunedParams := map[string]any{"site_id": siteID, "days": days, "generations": gens, "hide_unknown": uint8(0), "dim_limit": uint32(0)}

	oldMem := chQueryMemoryUsage(t, db, "old unpruned", oldUnprunedMergeDimSQL("referrer"), params)
	realMem := chQueryMemoryUsage(t, db, "pruned (current, real)", daystate.MergeDimSQL("referrer", false), prunedParams)
	mutantMem := chQueryMemoryUsage(t, db, "pruned (mutant, join-then-filter)", joinThenFilterMergeDimSQL("referrer"), prunedParams)

	margin := float64(oldMem) * 1.25
	t.Logf("dim_limit=0: old unpruned = %.1f MB, real (fixed) = %.1f MB, mutant (pre-fix join order) = %.1f MB, margin = %.1f MB",
		float64(oldMem)/1e6, float64(realMem)/1e6, float64(mutantMem)/1e6, margin/1e6)

	if float64(realMem) > margin {
		t.Fatalf("the REAL statement regressed: %.1f MB > %.1f MB margin", float64(realMem)/1e6, margin/1e6)
	}
	if float64(mutantMem) <= margin {
		t.Fatalf("mutation check is not sensitive: the pre-fix join-then-filter statement (%.1f MB) was expected to "+
			"EXCEED the %.1f MB margin (old unpruned %.1f MB) — this test would not have caught the real regression",
			float64(mutantMem)/1e6, margin/1e6, float64(oldMem)/1e6)
	}
}

// joinThenFilterMergeDimSQL is a frozen, test-only copy of the FIRST cut of MergeDimSQL's final
// stage — filtering AFTER a `cheap LEFT JOIN cur`, so the join's build side is the full `cur`
// relation regardless of how few rows the filter keeps (merge.go's own "JOIN DIRECTION, NOT JUST
// THE FILTER" doc comment). Never called from production code; exists only so
// TestMergeDimPruningMemoryMutationCheckDimLimitZero can prove this test suite actually catches
// the shape of regression review found.
func joinThenFilterMergeDimSQL(dimKey string) string {
	const dimCols = `site_id, day, generation, dim, value, parent, pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, visitors`
	tierUnion := fmt.Sprintf(`(
		SELECT %[2]s FROM %[1]s WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}
		UNION ALL
		SELECT %[2]s FROM %[3]s WHERE site_id = {site_id:UUID} AND day IN {days:Array(Date)}
	)`, daystate.TableName("ds_dim", daystate.Settled), dimCols, daystate.TableName("ds_dim", daystate.Settling))
	const pinnedGenerations = `(
		SELECT day, generation FROM (
			SELECT {days:Array(Date)} AS d, {generations:Array(UInt64)} AS g
		) ARRAY JOIN d AS day, g AS generation
	)`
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
		)
		SELECT c.value AS value, c.parent AS parent,
			c.pageviews,
			uniqExactMerge(cur.visitors) AS visitors,
			toFloat64(c.bounce_visits) / nullIf(toFloat64(c.visits), 0) * 100 AS bounce_rate,
			c.duration_sum / nullIf(toFloat64(c.duration_measured_visits), 0) AS avg_duration
		FROM cheap c
		CROSS JOIN thresh t
		LEFT JOIN cur ON cur.value = c.value AND cur.parent = c.parent
		WHERE c.pageviews >= t.v_n
		GROUP BY c.value, c.parent, c.pageviews, c.bounce_visits, c.visits, c.duration_sum, c.duration_measured_visits
		ORDER BY visitors DESC, c.pageviews DESC`, tierUnion, pinnedGenerations, dimKey)
}
