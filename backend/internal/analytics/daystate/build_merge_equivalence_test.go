package daystate_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-260 §6.1/§6.2 — per-day and multi-day equivalence.
// ══════════════════════════════════════════════════════════════════════════

func mustLoc(t *testing.T, name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%s): %v", name, err)
	}
	return loc
}

// buildDay runs daystate's builder for a single site-local day and returns the result — the
// thin wrapper every test in this file shares.
func buildDay(t *testing.T, db *sql.DB, siteID string, day time.Time, loc *time.Location) daystate.BuildChunkResult {
	t.Helper()
	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	res, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
		SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{day},
		Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
	})
	if err != nil {
		t.Fatalf("BuildChunk: %v", err)
	}
	return res
}

// mergeHeadline/mergeSeriesDay/mergeDim/... run merge.go's own statements directly (this is the
// day-state package under test, so the test calls its merge SQL exactly the way a future read
// path would) and scan the result into small local structs — no dependency on
// database.TodayDashboard's shape, which is the live engine's OWN response type, not daystate's.

type headlineRow struct {
	Pageviews, Visitors, BounceVisits, Visits, DurationMeasured int64
	BounceRate, AvgDuration, AvgScrollDepth, AvgVisibleDuration sql.NullFloat64
	Scroll25, Scroll50, Scroll75, Scroll100, ScrollSessions     int64
}

func mergeHeadline(t *testing.T, db *sql.DB, siteID string, days []time.Time, gens []uint64) headlineRow {
	t.Helper()
	var r headlineRow
	row := db.QueryRowContext(context.Background(), daystate.MergeHeadlineSQL(),
		chdriver.Named("site_id", siteID), chdriver.Named("days", utcDays(days)), chdriver.Named("generations", gens))
	if err := row.Scan(&r.Pageviews, &r.Visitors, &r.BounceVisits, &r.Visits, &r.BounceRate,
		&r.AvgDuration, &r.DurationMeasured, &r.AvgScrollDepth, &r.AvgVisibleDuration,
		&r.Scroll25, &r.Scroll50, &r.Scroll75, &r.Scroll100, &r.ScrollSessions); err != nil {
		t.Fatalf("mergeHeadline scan: %v", err)
	}
	return r
}

// utcDays is daystate.DateStrings under its old test-local name — kept here so every call
// site below reads unchanged; see that function's doc comment for why {days:Array(Date)} must
// bind ISO date strings, never []time.Time.
func utcDays(days []time.Time) []string { return daystate.DateStrings(days) }

type dimRow struct {
	Value, Parent           string
	Pageviews, Visitors     int64
	BounceRate, AvgDuration sql.NullFloat64
}

// dimMergeTestLimit is the {dim_limit:UInt32} this file's small fixtures bind — comfortably above
// every fixture's own distinct-value count (a handful of countries/cities per test), so
// MergeDimSQL's own threshold (merge.go's doc comment) always resolves to "merge everyone", the
// SAME answer these equivalence tests checked before pruning existed. PULSE-293's own dedicated
// pruning-behaviour tests (dim_merge_pruning_test.go) are what actually exercises a LOW limit
// against a long-tail fixture; this file's job stays "is the merge itself correct", unchanged.
const dimMergeTestLimit = uint32(1000)

func mergeDim(t *testing.T, db *sql.DB, siteID, dim string, days []time.Time, gens []uint64) []dimRow {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), daystate.MergeDimSQL(dim, dim == "country" || dim == "city" || dim == "region"),
		chdriver.Named("site_id", siteID), chdriver.Named("days", utcDays(days)), chdriver.Named("generations", gens),
		chdriver.Named("hide_unknown", uint8(0)), chdriver.Named("dim_limit", dimMergeTestLimit))
	if err != nil {
		t.Fatalf("mergeDim(%s) query: %v", dim, err)
	}
	defer rows.Close()
	var out []dimRow
	for rows.Next() {
		var r dimRow
		if err := rows.Scan(&r.Value, &r.Parent, &r.Pageviews, &r.Visitors, &r.BounceRate, &r.AvgDuration); err != nil {
			t.Fatalf("mergeDim(%s) scan: %v", dim, err)
		}
		out = append(out, r)
	}
	return out
}

type pathRow struct {
	Path                            string
	Pageviews, Visits, BounceVisits int64
	DurationSum                     float64
	DurationMeasured, Visitors      int64
}

func mergePath(t *testing.T, db *sql.DB, siteID, kind string, days []time.Time, gens []uint64, limit uint32) []pathRow {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), daystate.MergePathSQL(kind),
		chdriver.Named("site_id", siteID), chdriver.Named("days", utcDays(days)), chdriver.Named("generations", gens), chdriver.Named("limit_n", limit))
	if err != nil {
		t.Fatalf("mergePath(%s) query: %v", kind, err)
	}
	defer rows.Close()
	var out []pathRow
	for rows.Next() {
		var r pathRow
		if err := rows.Scan(&r.Path, &r.Pageviews, &r.Visits, &r.BounceVisits, &r.DurationSum, &r.DurationMeasured, &r.Visitors); err != nil {
			t.Fatalf("mergePath(%s) scan: %v", kind, err)
		}
		out = append(out, r)
	}
	return out
}

type goalRow struct {
	EventName       string
	Count, Visitors int64
}

func mergeGoals(t *testing.T, db *sql.DB, siteID string, days []time.Time, gens []uint64) []goalRow {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), daystate.MergeGoalsSQL(),
		chdriver.Named("site_id", siteID), chdriver.Named("days", utcDays(days)), chdriver.Named("generations", gens), chdriver.Named("goals_limit", uint32(100)))
	if err != nil {
		t.Fatalf("mergeGoals query: %v", err)
	}
	defer rows.Close()
	var out []goalRow
	for rows.Next() {
		var r goalRow
		if err := rows.Scan(&r.EventName, &r.Count, &r.Visitors); err != nil {
			t.Fatalf("mergeGoals scan: %v", err)
		}
		out = append(out, r)
	}
	return out
}

type scrollRow struct {
	Scroll25, Scroll50, Scroll75, Scroll100, Sessions int64
}

func mergeScroll(t *testing.T, db *sql.DB, siteID string, days []time.Time, gens []uint64) scrollRow {
	t.Helper()
	h := mergeHeadline(t, db, siteID, days, gens)
	return scrollRow{Scroll25: h.Scroll25, Scroll50: h.Scroll50, Scroll75: h.Scroll75, Scroll100: h.Scroll100, Sessions: h.ScrollSessions}
}

// ─── Test 1: one day, every card, against the raw single-day ClickHouse build ────────────────
//
// The fixture deliberately includes rows a correct build must EXCLUDE (an excluded=true row, a
// Cerberus-convicted row, a tombstoned/_deleted row) — this is the guard-sensitive fixture the
// task's mutation-check instruction asks for: dropping any one of those three WHERE-clause
// predicates from buildMarksSQL makes one of these rows count, which moves the compared totals
// and fails this test. (Verified by hand during development: removing `cerberus_verdict_id IS
// NULL` from buildMarksSQL's ev CTE raises this test's pageviews/visitors assertions by exactly
// the convicted session's own contribution, then was reverted — see the task handover for the
// record of that check; it is not left in the tree as a toggle, the same way no other test in
// this codebase ships a "break correctness" switch.)
func TestBuildAndMergeSingleDayEquivalence(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	day := time.Date(2026, 3, 10, 0, 0, 0, 0, loc) // a plain, non-DST day

	events := []rawEvent{
		{sessionID: "s1", visitorID: "v1", path: "/", country: "BE", city: "Brussels", browser: "Chrome", os: "Windows", ts: day.Add(9 * time.Hour)},
		{sessionID: "s1", visitorID: "v1", path: "/pricing", country: "BE", city: "Brussels", browser: "Chrome", os: "Windows", ts: day.Add(9*time.Hour + 2*time.Minute), scrollDepth: ptr(int16(80))},
		{sessionID: "s1", visitorID: "v1", path: "/pricing", eventName: "signup_click", ts: day.Add(9*time.Hour + 2*time.Minute + 30*time.Second)},
		{sessionID: "s2", visitorID: "v2", path: "/", country: "FR", city: "Paris", browser: "Firefox", os: "macOS",
			utmSource: "google", utmMedium: "cpc", utmCampaign: "launch", ts: day.Add(10 * time.Hour), scrollDepth: ptr(int16(30))},
		{sessionID: "s3", visitorID: "v3", path: "/blog/a", country: "BE", city: "Ghent", browser: "Chrome", os: "Linux", ts: day.Add(11 * time.Hour)},
		// Excluded, convicted and deleted rows: must NOT contribute to either the build or the
		// raw oracle (both apply the same three guards) — present so a missing guard shows up as
		// a divergence FROM THE ORACLE TOO, which is the point: this fixture does not merely
		// assert "my count is X", it asserts "my count equals the independently-computed raw
		// count", so a guard bug has to break both derivations identically to hide.
		{sessionID: "s4", visitorID: "v4", path: "/excluded", ts: day.Add(12 * time.Hour), excluded: true},
		{sessionID: "s5", visitorID: "v5", path: "/convicted", ts: day.Add(12 * time.Hour), cerberusConvicted: true},
		{sessionID: "s6", visitorID: "v6", path: "/deleted", ts: day.Add(12 * time.Hour), deleted: true},
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 1000)

	buildRes := buildDay(t, db, siteID, day, loc)
	gens := []uint64{buildRes.Generation}

	chClient := dsChClient(t, addr)
	raw := dsRawDashboard(t, chClient, siteID, day, day.AddDate(0, 0, 1), loc)

	gotH := mergeHeadline(t, db, siteID, []time.Time{day}, gens)
	if int(gotH.Pageviews) != raw.Stats.Pageviews {
		t.Errorf("pageviews: got %d want %d", gotH.Pageviews, raw.Stats.Pageviews)
	}
	if int(gotH.Visitors) != raw.Stats.Visitors {
		t.Errorf("visitors: got %d want %d", gotH.Visitors, raw.Stats.Visitors)
	}
	if int(gotH.Visits) != raw.Stats.Visits {
		t.Errorf("visits: got %d want %d", gotH.Visits, raw.Stats.Visits)
	}
	if int(gotH.BounceVisits) != raw.Stats.BounceVisits {
		t.Errorf("bounce_visits: got %d want %d", gotH.BounceVisits, raw.Stats.BounceVisits)
	}
	assertFloatPtrEq(t, "bounce_rate", nullFloatToPtr(gotH.BounceRate), raw.Stats.BounceRate)
	assertFloatPtrEq(t, "avg_duration", nullFloatToPtr(gotH.AvgDuration), raw.Stats.AvgDuration)

	gotScroll := mergeScroll(t, db, siteID, []time.Time{day}, gens)
	if raw.ScrollDepth == nil {
		t.Fatal("oracle ScrollDepth is nil")
	}
	if int(gotScroll.Scroll25) != raw.ScrollDepth.Scroll25 || int(gotScroll.Sessions) != raw.ScrollDepth.TotalSessions {
		t.Errorf("scroll: got %+v want scroll25=%d sessions=%d", gotScroll, raw.ScrollDepth.Scroll25, raw.ScrollDepth.TotalSessions)
	}

	gotCountries := mergeDim(t, db, siteID, "country", []time.Time{day}, gens)
	wantByCountry := map[string]int{}
	for _, c := range raw.Countries {
		wantByCountry[c.Country] = c.Visitors
	}
	gotByCountry := map[string]int64{}
	for _, c := range gotCountries {
		gotByCountry[c.Value] = c.Visitors
	}
	for k, want := range wantByCountry {
		if got, ok := gotByCountry[k]; !ok || int(got) != want {
			t.Errorf("country %s: got %v want visitors=%d", k, gotByCountry[k], want)
		}
	}

	gotPages := mergePath(t, db, siteID, "page", []time.Time{day}, gens, 100)
	wantPageviews := map[string]int{}
	for _, p := range raw.TopPages {
		wantPageviews[p.Path] = p.Pageviews
	}
	for _, p := range gotPages {
		if want, ok := wantPageviews[p.Path]; ok && int(p.Pageviews) != want {
			t.Errorf("page %s pageviews: got %d want %d", p.Path, p.Pageviews, want)
		}
	}

	gotGoals := mergeGoals(t, db, siteID, []time.Time{day}, gens)
	wantGoals := map[string]struct{ count, visitors int }{}
	for _, g := range raw.GoalCounts {
		wantGoals[g.EventName] = struct{ count, visitors int }{g.Count, g.Visitors}
	}
	for _, g := range gotGoals {
		if want, ok := wantGoals[g.EventName]; ok {
			if int(g.Count) != want.count || int(g.Visitors) != want.visitors {
				t.Errorf("goal %s: got count=%d visitors=%d want count=%d visitors=%d", g.EventName, g.Count, g.Visitors, want.count, want.visitors)
			}
		}
	}

	// Series-day (one day, read alone): must equal the headline card for THIS day, since the
	// range IS this one day — a strong structural check that MergeSeriesDaySQL's own "visitors=0
	// implies NULL" rule did not accidentally zero out a day that has real data.
	seriesDay := mergeSeriesDayOne(t, db, siteID, day, buildRes.Generation)
	if seriesDay.Pageviews != gotH.Pageviews || seriesDay.Visitors != gotH.Visitors {
		t.Errorf("series_day disagrees with headline for the same single day: series=%+v headline=%+v", seriesDay, gotH)
	}
}

type seriesDayRow struct {
	Pageviews, Visitors int64
	Visits              sql.NullInt64
}

func mergeSeriesDayOne(t *testing.T, db *sql.DB, siteID string, day time.Time, generation uint64) seriesDayRow {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), daystate.MergeSeriesDaySQL(),
		chdriver.Named("site_id", siteID), chdriver.Named("days", utcDays([]time.Time{day})), chdriver.Named("generations", []uint64{generation}))
	if err != nil {
		t.Fatalf("mergeSeriesDayOne query: %v", err)
	}
	defer rows.Close()
	var out []seriesDayRow
	for rows.Next() {
		var d time.Time
		var r seriesDayRow
		var bounceRate, avgDuration, avgScroll, avgVisible sql.NullFloat64
		if err := rows.Scan(&d, &r.Pageviews, &r.Visitors, &r.Visits, &bounceRate, &avgDuration, &avgScroll, &avgVisible); err != nil {
			t.Fatalf("mergeSeriesDayOne scan: %v", err)
		}
		out = append(out, r)
	}
	if len(out) != 1 {
		t.Fatalf("mergeSeriesDayOne: expected exactly 1 row, got %d", len(out))
	}
	return out[0]
}

func nullFloatToPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	return &v.Float64
}

func assertFloatPtrEq(t *testing.T, name string, got, want *float64) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Errorf("%s: got %v want %v (nil-ness differs)", name, got, want)
		return
	}
	if got == nil {
		return
	}
	diff := *got - *want
	if diff < 0 {
		diff = -diff
	}
	if diff > 1e-6 {
		t.Errorf("%s: got %v want %v", name, *got, *want)
	}
}

// ─── Test 2: two ordinary days (no crossing session) — the multi-day merge must equal the raw
// unclipped 2-day build exactly, proving uniqExactMerge unions visitor sets correctly rather
// than double-counting a visitor who returns on day 2.
func TestBuildAndMergeMultiDayEquivalence(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	day1 := time.Date(2026, 3, 11, 0, 0, 0, 0, loc)
	day2 := day1.AddDate(0, 0, 1)

	// v1 returns on day 2 — the repeat-visitor case that makes sum-of-per-day-sets ≠ union, the
	// exact thing uniqExactMerge must get right (design §2.1).
	events := []rawEvent{
		{sessionID: "d1-a", visitorID: "v1", path: "/", country: "BE", ts: day1.Add(9 * time.Hour)},
		{sessionID: "d1-b", visitorID: "v2", path: "/pricing", country: "FR", ts: day1.Add(10 * time.Hour)},
		{sessionID: "d2-a", visitorID: "v1", path: "/", country: "BE", ts: day2.Add(9 * time.Hour)},
		{sessionID: "d2-b", visitorID: "v3", path: "/blog", country: "BE", ts: day2.Add(11 * time.Hour)},
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 2000)

	res1 := buildDay(t, db, siteID, day1, loc)
	res2 := buildDay(t, db, siteID, day2, loc)
	gens := []uint64{res1.Generation, res2.Generation}

	chClient := dsChClient(t, addr)
	raw := dsRawDashboard(t, chClient, siteID, day1, day2.AddDate(0, 0, 1), loc)

	gotH := mergeHeadline(t, db, siteID, []time.Time{day1, day2}, gens)
	if int(gotH.Pageviews) != raw.Stats.Pageviews {
		t.Errorf("pageviews: got %d want %d", gotH.Pageviews, raw.Stats.Pageviews)
	}
	if int(gotH.Visitors) != raw.Stats.Visitors {
		t.Errorf("visitors (merge must union v1's two days, not double-count): got %d want %d", gotH.Visitors, raw.Stats.Visitors)
	}
	if raw.Stats.Visitors != 3 {
		t.Fatalf("fixture sanity: expected exactly 3 distinct visitors (v1,v2,v3), oracle says %d", raw.Stats.Visitors)
	}

	gotCountries := mergeDim(t, db, siteID, "country", []time.Time{day1, day2}, gens)
	var beVisitors int64
	for _, c := range gotCountries {
		if c.Value == "BE" {
			beVisitors = c.Visitors
		}
	}
	var wantBE int
	for _, c := range raw.Countries {
		if c.Country == "BE" {
			wantBE = c.Visitors
		}
	}
	if beVisitors != int64(wantBE) {
		t.Errorf("country BE visitors (v1 appears both days): got %d want %d", beVisitors, wantBE)
	}
}

// ─── Test 3: a session crossing the site-local midnight. The per-day builder MUST split it —
// the oracle here is explicitly the MERGE OF PER-DAY RAW BUILDS (04-10-2026-clickhouse-
// everywhere-plan.md §4.3), not the unclipped 2-day raw build, and this test asserts the two
// oracles actually disagree (so the test is not vacuous) before checking daystate matches the
// per-day one.
func TestQ2MidnightSplitUsesPerDayMergeOracle(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	day1 := time.Date(2026, 3, 12, 0, 0, 0, 0, loc)
	day2 := day1.AddDate(0, 0, 1)

	// One session ("crossing") straddles the boundary: a pageview at 23:58 day1, then a pageview
	// at 00:05 day2 — under the OLD (un-split) semantics this is a single visit with a ~7-minute
	// page_time on the first page; under Q2 it is two visits, each with no `next_ts` to measure
	// against, so the first page's duration falls back to its own legacy/engaged measurement
	// (here: NULL, no duration signal on either row) rather than being gap-capped across midnight.
	events := []rawEvent{
		{sessionID: "crossing", visitorID: "vx", path: "/late", ts: day1.Add(23*time.Hour + 58*time.Minute)},
		{sessionID: "crossing", visitorID: "vx", path: "/early", ts: day2.Add(5 * time.Minute)},
		{sessionID: "plain-d1", visitorID: "v1", path: "/", ts: day1.Add(10 * time.Hour)},
		{sessionID: "plain-d2", visitorID: "v2", path: "/", ts: day2.Add(10 * time.Hour)},
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 3000)

	chClient := dsChClient(t, addr)
	unclipped := dsRawDashboard(t, chClient, siteID, day1, day2.AddDate(0, 0, 1), loc)
	day1Raw := dsRawDashboard(t, chClient, siteID, day1, day2, loc)
	day2Raw := dsRawDashboard(t, chClient, siteID, day2, day2.AddDate(0, 0, 1), loc)

	// Sanity: the crossing session makes the unclipped build see ONE visit (2 pageviews) where
	// the per-day merge sees TWO (1 pageview each) — same total pageviews, different visit count.
	perDayVisits := day1Raw.Stats.Visits + day2Raw.Stats.Visits
	if unclipped.Stats.Visits == perDayVisits {
		t.Fatalf("fixture does not exercise the divergence: unclipped visits=%d, per-day sum=%d (expected them to differ)", unclipped.Stats.Visits, perDayVisits)
	}
	if unclipped.Stats.Pageviews != day1Raw.Stats.Pageviews+day2Raw.Stats.Pageviews {
		t.Fatalf("fixture sanity: pageviews should still sum identically (%d vs %d+%d)", unclipped.Stats.Pageviews, day1Raw.Stats.Pageviews, day2Raw.Stats.Pageviews)
	}

	res1 := buildDay(t, db, siteID, day1, loc)
	res2 := buildDay(t, db, siteID, day2, loc)
	if res1.Days[0].CrossingNext == 0 {
		t.Errorf("crossing_next for day1 should be > 0 (session_id %q appears on both days)", "crossing")
	}
	if res2.Days[0].CrossingPrev == 0 {
		t.Errorf("crossing_prev for day2 should be > 0")
	}

	gotH := mergeHeadline(t, db, siteID, []time.Time{day1, day2}, []uint64{res1.Generation, res2.Generation})
	wantVisits := day1Raw.Stats.Visits + day2Raw.Stats.Visits
	if int(gotH.Visits) != wantVisits {
		t.Errorf("visits: got %d want (per-day merge oracle) %d — daystate must match the per-day split, not the unclipped build (%d)",
			gotH.Visits, wantVisits, unclipped.Stats.Visits)
	}
	wantPageviews := day1Raw.Stats.Pageviews + day2Raw.Stats.Pageviews
	if int(gotH.Pageviews) != wantPageviews {
		t.Errorf("pageviews: got %d want %d", gotH.Pageviews, wantPageviews)
	}
	// visitors: vx appears on both days (one visitor, same as the repeat-visitor case) — the
	// union, not the sum, so 3 distinct visitors (vx, v1, v2) either way this is counted.
	if int(gotH.Visitors) != 3 {
		t.Errorf("visitors: got %d want 3 (vx, v1, v2)", gotH.Visitors)
	}
}

// ─── Test 4: generation atomicity — a merge statement must honour the CALLER-PINNED generation,
// never silently read whatever ds_meta FINAL currently says is "live" for that day. This is the
// mechanism the generation-atomicity review finding named: chdash.GetDashboardDaystate pins one
// (day, generation) set before its first merge round trip; if any merge statement instead
// re-resolved "current" on its own (the old metaUnion() shape), a rebuild landing between two of
// those round trips would make later card groups silently read a newer generation than earlier
// ones — numbers from the SAME response disagreeing with each other. Proving the pin is honoured
// deterministically (rebuild the SAME day with different data, then re-query the OLD generation
// by number) is the precise, non-flaky version of "assert a response is never mixed": if every
// statement in one request is bound to the identical generation array, as
// chdash.mergeDaystateDashboard does, none of them can ever disagree.
//
// Mutation check: reverting merge.go's `cur` CTEs to join against metaUnion() (FINAL) instead of
// pinnedGenerations() makes mergeHeadline(day, [oldGeneration]) return the NEWER build's totals
// instead of the pinned one's, failing this test.
func TestMergeHonoursPinnedGenerationNotWhateverIsCurrent(t *testing.T) {
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	day := time.Date(2026, 7, 1, 0, 0, 0, 0, loc)

	// Build A: two events (two distinct visitors).
	dsSeed(t, db, siteID, []rawEvent{
		{sessionID: "a1", visitorID: "va1", path: "/", country: "BE", ts: day.Add(9 * time.Hour)},
		{sessionID: "a2", visitorID: "va2", path: "/pricing", country: "FR", ts: day.Add(10 * time.Hour)},
	})
	dsSetWatermark(t, db, 20000)
	resA := buildDay(t, db, siteID, day, loc)

	// Build B: the SAME day, rebuilt after a THIRD event lands — a different, larger answer under
	// a NEW generation. The old generation's own rows are not deleted by this (tables.go's own doc
	// comment: "a rebuild can legitimately change which keys exist for a day" — GC, not this
	// build, is what later reclaims a superseded generation's rows), so generation A stays
	// queryable by number even though ds_meta FINAL now points at B.
	dsSeed(t, db, siteID, []rawEvent{
		{sessionID: "b1", visitorID: "vb1", path: "/blog", country: "BE", ts: day.Add(11 * time.Hour)},
	})
	dsSetWatermark(t, db, 20001)
	resB := buildDay(t, db, siteID, day, loc)

	if resA.Generation == resB.Generation {
		t.Fatalf("fixture sanity: two separate builds must produce two distinct generations, got %d twice", resA.Generation)
	}

	gotA := mergeHeadline(t, db, siteID, []time.Time{day}, []uint64{resA.Generation})
	gotB := mergeHeadline(t, db, siteID, []time.Time{day}, []uint64{resB.Generation})

	if gotA.Visitors != 2 {
		t.Errorf("pinned to generation A: got %d visitors, want 2 (va1, va2) — merge read a different generation than the one pinned", gotA.Visitors)
	}
	if gotB.Visitors != 3 {
		t.Errorf("pinned to generation B: got %d visitors, want 3 (va1, va2, vb1)", gotB.Visitors)
	}
	if gotA.Visitors == gotB.Visitors {
		t.Fatalf("fixture sanity: generation A and B must disagree (%d == %d) for this test to prove anything", gotA.Visitors, gotB.Visitors)
	}

	// The SAME check for a dimension card (country), which goes through a different `cur` CTE
	// (ds_dim, not ds_total) — the fix touches every Merge*SQL statement, not just the headline's.
	gotDimA := mergeDim(t, db, siteID, "country", []time.Time{day}, []uint64{resA.Generation})
	var beA int64
	for _, r := range gotDimA {
		if r.Value == "BE" {
			beA = r.Visitors
		}
	}
	if beA != 1 {
		t.Errorf("pinned to generation A, country BE visitors: got %d want 1 (va1 only — vb1 belongs to generation B)", beA)
	}
}
