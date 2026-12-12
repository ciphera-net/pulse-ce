package daystate_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-260 §6.2/§6.3 — the READ PATH (chdash.GetDashboardDaystate) against the
// Postgres^H^H^H ClickHouse raw-build oracle, bit for bit. These tests seed
// pulse.events directly (this package's own dsSeed), set the watermark fresh
// so every day is "clean" (dsSetWatermark), build no state in advance for
// SOME tests on purpose (to exercise the read path's own on-demand build), and
// compare chdash.GetDashboardDaystate's merged response against
// chdash.GetDashboardCH's raw build over the identical range — the design's
// own §1.5 exactness bar, applied to the engine this task's lane actually
// built rather than only to daystate's build/merge primitives in isolation.
// ══════════════════════════════════════════════════════════════════════════

func assertStatsEqual(t *testing.T, got, want *database.Stats) {
	t.Helper()
	if got == nil || want == nil {
		t.Fatalf("nil Stats: got=%v want=%v", got, want)
	}
	if got.Pageviews != want.Pageviews || got.Visitors != want.Visitors || got.Visits != want.Visits ||
		got.BounceVisits != want.BounceVisits || got.DurationMeasuredVisits != want.DurationMeasuredVisits {
		t.Errorf("Stats mismatch: got=%+v want=%+v", *got, *want)
	}
	assertFloatPtrEq(t, "bounce_rate", got.BounceRate, want.BounceRate)
	assertFloatPtrEq(t, "avg_duration", got.AvgDuration, want.AvgDuration)
}

func countryVisitorsByValue(rows []*database.CountryStat) map[string]int {
	out := map[string]int{}
	for _, r := range rows {
		out[r.Country] = r.Visitors
	}
	return out
}

func pageSetByPath(rows []*database.TopPage) map[string]int {
	out := map[string]int{}
	for _, r := range rows {
		out[r.Path] = r.Pageviews
	}
	return out
}

// buildSinglePassInput mirrors internal/api's buildTodaySinglePassInputForCH shape without
// importing that package (this suite is black-box over chdash/daystate only).
func buildSinglePassInput(siteID string, start, end time.Time, loc *time.Location, hideUnknown bool) database.TodaySinglePassInput {
	return database.TodaySinglePassInput{
		SiteID: siteID, StartDate: start, EndDate: end.Add(-time.Microsecond),
		Timezone: loc.String(), Loc: loc, SeriesEnd: end.Add(-time.Microsecond),
		Interval: "day", Limit: 100, CountryLimit: 250, GoalsLimit: 100, HideUnknownLocations: hideUnknown,
	}
}

// TestReadPathSevenDayMatchesRawBuild: 7 ordinary days (no crossing, no on-demand build needed —
// every day is pre-built and clean), merged response must equal the raw ClickHouse build
// bit-for-bit on every numeric field this test checks.
func TestReadPathSevenDayMatchesRawBuild(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	start := time.Date(2026, 4, 6, 0, 0, 0, 0, loc) // a Monday, ordinary week, no DST edge
	days := make([]time.Time, 7)
	for i := range days {
		days[i] = start.AddDate(0, 0, i)
	}
	end := days[6].AddDate(0, 0, 1)

	var events []rawEvent
	for i, d := range days {
		events = append(events,
			rawEvent{sessionID: "s" + d.Format("20060102") + "-1", visitorID: "v" + d.Format("20060102") + "-1",
				path: "/", country: "BE", city: "Brussels", browser: "Chrome", os: "Windows", ts: d.Add(9 * time.Hour)},
			rawEvent{sessionID: "s" + d.Format("20060102") + "-1", visitorID: "v" + d.Format("20060102") + "-1",
				path: "/pricing", country: "BE", city: "Brussels", browser: "Chrome", os: "Windows", ts: d.Add(9*time.Hour + 2*time.Minute), scrollDepth: ptr(int16(60))},
			rawEvent{sessionID: "s" + d.Format("20060102") + "-2", visitorID: "v" + d.Format("20060102") + "-2",
				path: "/", country: "FR", city: "Paris", browser: "Firefox", os: "macOS",
				utmSource: "google", utmMedium: "cpc", utmCampaign: "launch", ts: d.Add(14 * time.Hour), scrollDepth: ptr(int16(30))},
		)
		// A repeat visitor across days 0 and 6 — proves the merge unions rather than sums.
		if i == 0 || i == 6 {
			events = append(events, rawEvent{sessionID: "repeat-" + d.Format("20060102"), visitorID: "repeat-visitor",
				path: "/blog", country: "BE", city: "Ghent", browser: "Chrome", os: "Linux", ts: d.Add(16 * time.Hour)})
		}
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 9000)

	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	for _, d := range days {
		if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
			SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{d},
			Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
		}); err != nil {
			t.Fatalf("BuildChunk(%s): %v", d, err)
		}
	}

	chClient := dsChClient(t, addr)
	in := buildSinglePassInput(siteID, start, end, loc, false)

	raw, err := chClient.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
	if err != nil {
		t.Fatalf("raw GetDashboardCH: %v", err)
	}

	result, err := chClient.GetDashboardDaystate(context.Background(), in, "off")
	if err != nil {
		t.Fatalf("GetDashboardDaystate: %v", err)
	}
	if len(result.BuiltOnDemand) != 0 {
		t.Fatalf("expected no on-demand build (every day pre-built and clean), got %v", result.BuiltOnDemand)
	}
	got := result.Dash

	assertStatsEqual(t, got.Stats, raw.Stats)
	if raw.Stats.Visitors != 15 { // 2 per day * 7 + the repeat visitor (counted once) = 15
		t.Fatalf("fixture sanity: oracle visitors = %d, want 15", raw.Stats.Visitors)
	}

	if len(got.DailyStats) != len(raw.DailyStats) {
		t.Fatalf("DailyStats length: got %d want %d", len(got.DailyStats), len(raw.DailyStats))
	}
	for i := range raw.DailyStats {
		g, w := got.DailyStats[i], raw.DailyStats[i]
		if !g.Date.Equal(w.Date) || g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("DailyStats[%d]: got %+v want %+v", i, *g, *w)
		}
	}

	gotCountries, wantCountries := countryVisitorsByValue(got.Countries), countryVisitorsByValue(raw.Countries)
	for k, want := range wantCountries {
		if got, ok := gotCountries[k]; !ok || got != want {
			t.Errorf("country %s visitors: got %v want %d", k, gotCountries[k], want)
		}
	}

	gotPages, wantPages := pageSetByPath(got.TopPages), pageSetByPath(raw.TopPages)
	for k, want := range wantPages {
		if got, ok := gotPages[k]; !ok || got != want {
			t.Errorf("page %s pageviews: got %v want %d", k, gotPages[k], want)
		}
	}

	if got.ScrollDepth == nil || raw.ScrollDepth == nil {
		t.Fatal("ScrollDepth must never be nil")
	}
	if got.ScrollDepth.TotalSessions != raw.ScrollDepth.TotalSessions || got.ScrollDepth.Scroll25 != raw.ScrollDepth.Scroll25 {
		t.Errorf("ScrollDepth mismatch: got %+v want %+v", *got.ScrollDepth, *raw.ScrollDepth)
	}

	wantCampaignVisitors := 0
	for _, c := range raw.Campaigns {
		wantCampaignVisitors += c.Visitors
	}
	gotCampaignVisitors := 0
	for _, c := range got.Campaigns {
		gotCampaignVisitors += c.Visitors
	}
	if gotCampaignVisitors != wantCampaignVisitors {
		t.Errorf("campaign visitors total: got %d want %d", gotCampaignVisitors, wantCampaignVisitors)
	}

	if result.SnapshotAt.Before(commitTime.Add(-time.Second)) {
		t.Errorf("SnapshotAt %v should be close to the watermark commit time %v for an all-clean range", result.SnapshotAt, commitTime)
	}
}

// TestReadPathHideUnknownCountryNotWiped is the mutation-checked regression test for the
// cross-lane bug this lane fixed in merge.go's MergeDimSQL: hide_unknown=1 must still return the
// site's real (non-"Unknown") countries, never zero rows, because country's own `parent` is
// stored as the literal empty string (no parent column), not NULL/Unknown.
func TestReadPathHideUnknownCountryNotWiped(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	day := time.Date(2026, 4, 20, 0, 0, 0, 0, loc)
	end := day.AddDate(0, 0, 2) // 2 days, so the read path's multi-day eligibility shape applies

	events := []rawEvent{
		{sessionID: "a", visitorID: "va", path: "/", country: "BE", city: "Brussels", ts: day.Add(9 * time.Hour)},
		{sessionID: "b", visitorID: "vb", path: "/", country: "FR", city: "Paris", ts: day.Add(10 * time.Hour)},
		{sessionID: "c", visitorID: "vc", path: "/", ts: day.AddDate(0, 0, 1).Add(9 * time.Hour)}, // no country at all -> "Unknown"
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 9100)

	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	for _, d := range []time.Time{day, day.AddDate(0, 0, 1)} {
		if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
			SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{d},
			Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
		}); err != nil {
			t.Fatalf("BuildChunk(%s): %v", d, err)
		}
	}

	chClient := dsChClient(t, addr)
	in := buildSinglePassInput(siteID, day, end, loc, true) // HideUnknownLocations = true

	raw, err := chClient.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
	if err != nil {
		t.Fatalf("raw GetDashboardCH: %v", err)
	}
	if len(raw.Countries) == 0 {
		t.Fatal("fixture/oracle sanity: the raw engine must still report BE/FR with hide_unknown=1")
	}

	result, err := chClient.GetDashboardDaystate(context.Background(), in, "off")
	if err != nil {
		t.Fatalf("GetDashboardDaystate: %v", err)
	}
	got := result.Dash

	if len(got.Countries) == 0 {
		t.Fatal("REGRESSION: hide_unknown=1 wiped the entire country card — MergeDimSQL's parent-NOT-IN clause fired on country's own empty-string parent (the bug this lane fixed)")
	}
	gotCountries, wantCountries := countryVisitorsByValue(got.Countries), countryVisitorsByValue(raw.Countries)
	for k, want := range wantCountries {
		if got, ok := gotCountries[k]; !ok || got != want {
			t.Errorf("country %s visitors (hide_unknown=1): got %v want %d", k, gotCountries[k], want)
		}
	}
	for _, c := range got.Countries {
		if c.Country == "Unknown" || c.Country == "" {
			t.Errorf("hide_unknown=1 must exclude the Unknown country row, got one: %+v", c)
		}
	}
}

// dsMetaRowCount reports how many ds_meta rows (either tier) exist for siteID/day — used to prove
// a negative: that a GetDashboardDaystate call that returned ErrDaystateIneligible never wrote
// anything, rather than merely inferring it from the returned error (PULSE-293, 05-10-2026: the
// read path used to attempt exactly this write on an ineligible day — see GetDashboardDaystate's
// own doc comment).
func dsMetaRowCount(t *testing.T, db *sql.DB, siteID string, day time.Time) int {
	t.Helper()
	var n int
	query := fmt.Sprintf(`
		SELECT count() FROM (
			SELECT site_id FROM %s FINAL WHERE site_id = {site_id:UUID} AND day = {day:Date}
			UNION ALL
			SELECT site_id FROM %s FINAL WHERE site_id = {site_id:UUID} AND day = {day:Date}
		)`, daystate.TableName("ds_meta", daystate.Settled), daystate.TableName("ds_meta", daystate.Settling))
	row := db.QueryRowContext(context.Background(), query,
		chdriver.Named("site_id", siteID), chdriver.Named("day", day.Format("2006-01-02")))
	if err := row.Scan(&n); err != nil {
		t.Fatalf("dsMetaRowCount: %v", err)
	}
	return n
}

// TestReadPathOpenDayWithFlagOffFallsThrough: no state exists for the open (today) day at all,
// and DAYSTATE_OPEN_DAY is off. Before PULSE-293 this forced the read path to build today
// on demand; it now falls straight through to ErrDaystateIneligible — see GetDashboardDaystate's
// own doc comment — and, the stronger claim this test exists to prove, never attempts the write
// that on-demand build used to: dsMetaRowCount for today must still read 0 afterwards.
func TestReadPathOpenDayWithFlagOffFallsThrough(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	yesterday := today.AddDate(0, 0, -1)
	end := today.AddDate(0, 0, 1)

	events := []rawEvent{
		{sessionID: "y1", visitorID: "vy1", path: "/", country: "BE", ts: yesterday.Add(9 * time.Hour)},
		{sessionID: "t1", visitorID: "vt1", path: "/", country: "BE", ts: today.Add(1 * time.Hour)},
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 9200)

	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	// Pre-build ONLY yesterday — today is left with no ds_meta row at all, so it is the ONLY
	// ineligible day in range (resolveOpenDayVerdict forces it ineligible anyway, with
	// openDayMode "off", regardless of whether a row existed).
	if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
		SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{yesterday},
		Tier: daystate.Settling, BuiltLSN: lsn, BuiltCommitTime: commitTime,
	}); err != nil {
		t.Fatalf("BuildChunk(yesterday): %v", err)
	}

	chClient := dsChClient(t, addr)
	in := buildSinglePassInput(siteID, yesterday, end, loc, false)

	if dsMetaRowCount(t, db, siteID, today) != 0 {
		t.Fatalf("fixture sanity: today must have no ds_meta row before the call")
	}

	_, err = chClient.GetDashboardDaystate(context.Background(), in, "off")
	if !errors.Is(err, chdash.ErrDaystateIneligible) {
		t.Fatalf("GetDashboardDaystate error = %v, want ErrDaystateIneligible", err)
	}
	if n := dsMetaRowCount(t, db, siteID, today); n != 0 {
		t.Fatalf("GetDashboardDaystate wrote a ds_meta row for the open day (count=%d) — the read path must never build on demand", n)
	}
}

// TestReadPathFallsThroughWhenTwoDaysNeedABuild: two days with no state at all (and no
// pre-existing row even for yesterday) — more than the "at most one on-demand build" rule
// allows — must return ErrDaystateIneligible so the caller falls through to the raw path, never
// silently serve a partial or wrong merge.
func TestReadPathFallsThroughWhenTwoDaysNeedABuild(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	day1 := time.Date(2026, 5, 4, 0, 0, 0, 0, loc)
	day2 := day1.AddDate(0, 0, 1)
	end := day2.AddDate(0, 0, 1)

	dsSeed(t, db, siteID, []rawEvent{
		{sessionID: "a", visitorID: "va", path: "/", ts: day1.Add(9 * time.Hour)},
		{sessionID: "b", visitorID: "vb", path: "/", ts: day2.Add(9 * time.Hour)},
	})
	dsSetWatermark(t, db, 9300)
	// No BuildChunk call at all — neither day has a ds_meta row in either tier.

	chClient := dsChClient(t, addr)
	in := buildSinglePassInput(siteID, day1, end, loc, false)

	_, err := chClient.GetDashboardDaystate(context.Background(), in, "off")
	if !errors.Is(err, chdash.ErrDaystateIneligible) {
		t.Fatalf("GetDashboardDaystate error = %v, want ErrDaystateIneligible", err)
	}
}

// TestReadPathSingleMissingDayFallsThroughWithNoWrite: exactly ONE day has no state (day1 is
// pre-built and clean) — the "at most one day needs a build" shape that used to be the read
// path's own on-demand-build branch. PULSE-293 (05-10-2026) removed that branch entirely: this
// now falls through to ErrDaystateIneligible exactly like the two-missing-days case above, and —
// the claim this test is actually for — never writes a ds_meta row for the missing day, proving
// the "NO READ-PATH WRITES" rule holds for the single-day shape specifically, not only the
// already-covered two-or-more-days one.
func TestReadPathSingleMissingDayFallsThroughWithNoWrite(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	day1 := time.Date(2026, 5, 10, 0, 0, 0, 0, loc)
	day2 := day1.AddDate(0, 0, 1)
	end := day2.AddDate(0, 0, 1)

	dsSeed(t, db, siteID, []rawEvent{
		{sessionID: "a", visitorID: "va", path: "/", ts: day1.Add(9 * time.Hour)},
		{sessionID: "b", visitorID: "vb", path: "/", ts: day2.Add(9 * time.Hour)},
	})
	dsSetWatermark(t, db, 9500)

	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	// Pre-build ONLY day1 — day2 has no ds_meta row at all.
	if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
		SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{day1},
		Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
	}); err != nil {
		t.Fatalf("BuildChunk(day1): %v", err)
	}

	if dsMetaRowCount(t, db, siteID, day2) != 0 {
		t.Fatalf("fixture sanity: day2 must have no ds_meta row before the call")
	}

	chClient := dsChClient(t, addr)
	in := buildSinglePassInput(siteID, day1, end, loc, false)
	_, err = chClient.GetDashboardDaystate(context.Background(), in, "off")
	if !errors.Is(err, chdash.ErrDaystateIneligible) {
		t.Fatalf("GetDashboardDaystate error = %v, want ErrDaystateIneligible", err)
	}
	if n := dsMetaRowCount(t, db, siteID, day2); n != 0 {
		t.Fatalf("GetDashboardDaystate wrote a ds_meta row for the missing day (count=%d) — the read path must never build on demand", n)
	}
}

// TestReadPathThirtyDayMatchesRawBuild is the task's own explicit exactness bar: "the merged
// response == the Postgres^H^H^H raw-ClickHouse oracle for 7 and 30 days… bit for bit" — the
// 30-day half (TestReadPathSevenDayMatchesRawBuild above is the 7-day half). Every day is
// pre-built and clean (no on-demand build exercised here — that is the other tests' job), one
// repeat visitor spanning the first and last day, and a DST transition inside the range
// (2026-03-29, EU spring-forward) so the Y/M/D day-walk is exercised across it too.
func TestReadPathThirtyDayMatchesRawBuild(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	start := time.Date(2026, 3, 15, 0, 0, 0, 0, loc) // spans the 29-03 DST spring-forward day
	const n = 30
	days := make([]time.Time, n)
	for i := range days {
		days[i] = start.AddDate(0, 0, i)
	}
	end := days[n-1].AddDate(0, 0, 1)

	var events []rawEvent
	for i, d := range days {
		events = append(events,
			rawEvent{sessionID: "s" + d.Format("20060102") + "-1", visitorID: "v" + d.Format("20060102") + "-1",
				path: "/", country: "BE", city: "Brussels", browser: "Chrome", os: "Windows", ts: d.Add(9 * time.Hour)},
			rawEvent{sessionID: "s" + d.Format("20060102") + "-2", visitorID: "v" + d.Format("20060102") + "-2",
				path: "/pricing", country: "FR", city: "Paris", browser: "Firefox", os: "macOS",
				utmSource: "google", utmMedium: "cpc", utmCampaign: "launch", ts: d.Add(14 * time.Hour), scrollDepth: ptr(int16(45))},
		)
		if i == 0 || i == n-1 {
			events = append(events, rawEvent{sessionID: "repeat-" + d.Format("20060102"), visitorID: "repeat-visitor",
				path: "/blog", country: "BE", city: "Ghent", browser: "Chrome", os: "Linux", ts: d.Add(16 * time.Hour)})
		}
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 9400)

	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	for _, d := range days {
		if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
			SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{d},
			Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
		}); err != nil {
			t.Fatalf("BuildChunk(%s): %v", d, err)
		}
	}

	chClient := dsChClient(t, addr)
	in := buildSinglePassInput(siteID, start, end, loc, false)

	raw, err := chClient.GetDashboardCH(context.Background(), in, time.Now(), 5*time.Second)
	if err != nil {
		t.Fatalf("raw GetDashboardCH: %v", err)
	}

	result, err := chClient.GetDashboardDaystate(context.Background(), in, "off")
	if err != nil {
		t.Fatalf("GetDashboardDaystate: %v", err)
	}
	if len(result.BuiltOnDemand) != 0 {
		t.Fatalf("expected no on-demand build (every day pre-built and clean), got %v", result.BuiltOnDemand)
	}
	got := result.Dash

	assertStatsEqual(t, got.Stats, raw.Stats)
	if raw.Stats.Visitors != n*2+1 { // 2/day * 30 + the repeat visitor counted once = 61
		t.Fatalf("fixture sanity: oracle visitors = %d, want %d", raw.Stats.Visitors, n*2+1)
	}

	if len(got.DailyStats) != len(raw.DailyStats) || len(got.DailyStats) != n {
		t.Fatalf("DailyStats length: got %d want %d (n=%d)", len(got.DailyStats), len(raw.DailyStats), n)
	}
	for i := range raw.DailyStats {
		g, w := got.DailyStats[i], raw.DailyStats[i]
		if !g.Date.Equal(w.Date) || g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("DailyStats[%d]: got %+v want %+v", i, *g, *w)
		}
	}

	gotCountries, wantCountries := countryVisitorsByValue(got.Countries), countryVisitorsByValue(raw.Countries)
	for k, want := range wantCountries {
		if got, ok := gotCountries[k]; !ok || got != want {
			t.Errorf("country %s visitors: got %v want %d", k, gotCountries[k], want)
		}
	}
	if len(gotCountries) != len(wantCountries) {
		t.Errorf("country set size: got %d want %d (extra or missing rows)", len(gotCountries), len(wantCountries))
	}

	gotPages, wantPages := pageSetByPath(got.TopPages), pageSetByPath(raw.TopPages)
	for k, want := range wantPages {
		if got, ok := gotPages[k]; !ok || got != want {
			t.Errorf("page %s pageviews: got %v want %d", k, gotPages[k], want)
		}
	}

	if len(got.Campaigns) != len(raw.Campaigns) {
		t.Errorf("campaign row count: got %d want %d", len(got.Campaigns), len(raw.Campaigns))
	}
	wantCampaignVisitors, gotCampaignVisitors := 0, 0
	for _, c := range raw.Campaigns {
		wantCampaignVisitors += c.Visitors
	}
	for _, c := range got.Campaigns {
		gotCampaignVisitors += c.Visitors
	}
	if gotCampaignVisitors != wantCampaignVisitors {
		t.Errorf("campaign visitors total: got %d want %d", gotCampaignVisitors, wantCampaignVisitors)
	}

	if got.ScrollDepth == nil || raw.ScrollDepth == nil || got.ScrollDepth.TotalSessions != raw.ScrollDepth.TotalSessions {
		t.Errorf("ScrollDepth mismatch: got %+v want %+v", got.ScrollDepth, raw.ScrollDepth)
	}
}

// TestReadPathZeroTrafficDayIsZeroFilledNotDropped is the regression test for the review finding
// that a calendar day with genuinely zero qualifying events was silently DROPPED from
// DailyStats instead of zero-filled like the raw oracle: ds_total/ds_bucket rows come from a
// GROUP BY over real events, so a day with none never gets an INSERT at build time, and
// MergeSeriesDaySQL's own `agg` CTE has no calendar grid to backfill it — every fixture in this
// package's OTHER equivalence tests happens to give every day at least one event, so none of
// them could ever have caught this. Mutation check: comment out mergeSeriesDay's zero-fill loop
// (daystate_read.go) and this test fails with DailyStats length 4, not 5.
func TestReadPathZeroTrafficDayIsZeroFilledNotDropped(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, loc)
	days := make([]time.Time, 5)
	for i := range days {
		days[i] = start.AddDate(0, 0, i)
	}
	end := days[4].AddDate(0, 0, 1)
	zeroDay := days[2] // the middle day: deliberately NO events at all.

	var events []rawEvent
	for i, d := range days {
		if d.Equal(zeroDay) {
			continue
		}
		events = append(events, rawEvent{
			sessionID: "s" + d.Format("20060102"), visitorID: "v" + d.Format("20060102"),
			path: "/", country: "BE", ts: d.Add(9 * time.Hour),
		})
		_ = i
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 9500)

	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	for _, d := range days {
		if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
			SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{d},
			Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
		}); err != nil {
			t.Fatalf("BuildChunk(%s): %v", d, err)
		}
	}

	chClient := dsChClient(t, addr)
	in := buildSinglePassInput(siteID, start, end, loc, false)

	raw, err := chClient.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
	if err != nil {
		t.Fatalf("raw GetDashboardCH: %v", err)
	}
	if len(raw.DailyStats) != 5 {
		t.Fatalf("fixture sanity: oracle itself must zero-fill to 5 days, got %d", len(raw.DailyStats))
	}

	result, err := chClient.GetDashboardDaystate(context.Background(), in, "off")
	if err != nil {
		t.Fatalf("GetDashboardDaystate: %v", err)
	}
	got := result.Dash

	if len(got.DailyStats) != 5 {
		t.Fatalf("DailyStats length: got %d want 5 (the zero-traffic day must be ZERO-FILLED, not dropped) — rows: %+v", len(got.DailyStats), got.DailyStats)
	}
	for i := range raw.DailyStats {
		g, w := got.DailyStats[i], raw.DailyStats[i]
		if !g.Date.Equal(w.Date) {
			t.Errorf("DailyStats[%d].Date: got %v want %v", i, g.Date, w.Date)
		}
		if g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("DailyStats[%d]: got pageviews=%d visitors=%d want pageviews=%d visitors=%d", i, g.Pageviews, g.Visitors, w.Pageviews, w.Visitors)
		}
		assertIntPtrEq(t, "Visits", g.Visits, w.Visits)
	}
	// The zero day specifically: pageviews/visitors 0, every ratio nil — never dropped, never a
	// fabricated non-zero value.
	zero := got.DailyStats[2]
	if !zero.Date.Equal(zeroDay) {
		t.Fatalf("DailyStats[2] should be the zero-traffic day %v, got %v", zeroDay, zero.Date)
	}
	if zero.Pageviews != 0 || zero.Visitors != 0 || zero.Visits != nil || zero.BounceRate != nil {
		t.Errorf("zero-traffic day not zero-filled correctly: %+v", *zero)
	}
}

func assertIntPtrEq(t *testing.T, name string, got, want *int) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Errorf("%s: got %v want %v (nil-ness differs)", name, got, want)
		return
	}
	if got != nil && *got != *want {
		t.Errorf("%s: got %d want %d", name, *got, *want)
	}
}

// TestReadPathZeroTrafficHourIsZeroFilledNotDropped is TestReadPathZeroTrafficDayIsZeroFilledNotDropped's
// hourly twin (Interval=="hour"): ds_bucket's own InsertBucketSQL is also a bare GROUP BY with no
// hour grid, so an hour with zero events inside an otherwise-busy day was dropped the same way.
// Mutation check: comment out mergeSeriesHour's zero-fill grid and this test fails with fewer
// than 24 rows for the day.
func TestReadPathZeroTrafficHourIsZeroFilledNotDropped(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	day := time.Date(2026, 6, 10, 0, 0, 0, 0, loc) // ordinary day, no DST edge
	end := day.AddDate(0, 0, 1)

	// Events at hours 9 and 14 only — every other hour (including the whole 00:00-08:00 and
	// 15:00-23:00 spans) must still appear in the series, zero-filled.
	events := []rawEvent{
		{sessionID: "s1", visitorID: "v1", path: "/", country: "BE", ts: day.Add(9 * time.Hour)},
		{sessionID: "s2", visitorID: "v2", path: "/pricing", country: "FR", ts: day.Add(14 * time.Hour)},
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 9600)

	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
		SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{day},
		Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
	}); err != nil {
		t.Fatalf("BuildChunk: %v", err)
	}

	chClient := dsChClient(t, addr)
	in := buildSinglePassInput(siteID, day, end, loc, false)
	in.Interval = "hour"

	raw, err := chClient.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
	if err != nil {
		t.Fatalf("raw GetDashboardCH: %v", err)
	}
	if len(raw.DailyStats) != 24 {
		t.Fatalf("fixture sanity: oracle itself must zero-fill to 24 hours, got %d", len(raw.DailyStats))
	}

	result, err := chClient.GetDashboardDaystate(context.Background(), in, "off")
	if err != nil {
		t.Fatalf("GetDashboardDaystate: %v", err)
	}
	got := result.Dash

	if len(got.DailyStats) != 24 {
		t.Fatalf("hourly DailyStats length: got %d want 24 (zero-traffic hours must be ZERO-FILLED, not dropped)", len(got.DailyStats))
	}
	for i := range raw.DailyStats {
		g, w := got.DailyStats[i], raw.DailyStats[i]
		if !g.Date.Equal(w.Date) {
			t.Errorf("DailyStats[%d].Date: got %v want %v", i, g.Date, w.Date)
		}
		if g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("DailyStats[%d]: got pageviews=%d visitors=%d want pageviews=%d visitors=%d", i, g.Pageviews, g.Visitors, w.Pageviews, w.Visitors)
		}
	}
}

// TestReadPathHourSeriesDSTFallBack is TestReadPathZeroTrafficHourIsZeroFilledNotDropped's
// fall-back twin — every other DST test in this package (TestBuildAndMergeMultiDayEquivalence,
// the 30-day read-path test) only exercises spring-forward, at DAY granularity, which cannot see
// this: the fall-back direction is wrong at HOUR granularity, not merely incomplete. 2026-10-25 is
// the EU fall-back day for Europe/Brussels (25 real hours; the local clock reads 02:00-02:59
// TWICE, once at UTC+2 (CEST) and once at UTC+1 (CET), exactly one real hour apart). One pageview
// lands in each real occurrence of that ambiguous local hour, on two different sessions, so the
// oracle (chdash.GetDashboardCH, computed straight off `pulse.events` with no day-state build in
// the way) must report 25 hourly rows with pv=1/visitors=1 in EACH of the two "02:00" slots —
// never a single slot summing both. build_sql.go's `hour` column and mergeSeriesHour's Go-side
// grid must agree with that bit for bit.
func TestReadPathHourSeriesDSTFallBack(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	day := time.Date(2026, 10, 25, 0, 0, 0, 0, loc) // EU fall-back day: 25 real hours
	end := day.AddDate(0, 0, 1)

	// .UTC() on each timestamp below is load-bearing, not cosmetic: clickhouse-go's stdlib
	// parameter binder mis-encodes a *time.Time* tagged with a NAMED, variable-offset Location
	// (e.g. "Europe/Brussels") on the fall-back calendar date itself — measured directly against
	// this server, binding `time.Date(2026,10,25,2,30,0,0,brusselsLoc).Add(1*time.Hour)` (a real
	// 03:30 CET, UTC 02:30) still stores as UTC 01:30, the OTHER occurrence's instant, and even a
	// bare ambiguous `time.Date(2026,10,25,2,30,0,0,brusselsLoc)` constructed directly (no Add)
	// hits the same corruption. A `time.Time` already tagged UTC round-trips correctly (also
	// measured). This is a test-fixture/driver-binding concern ONLY: real ingestion never
	// constructs a zoned time.Time this way (Postgres/CDC carry already-resolved instants), so it
	// says nothing about the production bug this test exists to catch — compute each instant via
	// zoned arithmetic for clarity, then send it over the wire as UTC.
	events := []rawEvent{
		// local 02:30 CEST (UTC+2, before the 01:00 UTC transition) — the FIRST real occurrence
		// of the ambiguous local hour.
		{sessionID: "s-cest", visitorID: "v-cest", path: "/", country: "BE", ts: day.Add(2*time.Hour + 30*time.Minute).UTC()},
		// local 02:30 CET (UTC+1, after the transition) — the SECOND real occurrence, exactly one
		// real hour later, same local wall-clock digits.
		{sessionID: "s-cet", visitorID: "v-cet", path: "/pricing", country: "FR", ts: day.Add(3*time.Hour + 30*time.Minute).UTC()},
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 9700)

	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
		SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{day},
		Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
	}); err != nil {
		t.Fatalf("BuildChunk: %v", err)
	}

	chClient := dsChClient(t, addr)
	in := buildSinglePassInput(siteID, day, end, loc, false)
	in.Interval = "hour"

	raw, err := chClient.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
	if err != nil {
		t.Fatalf("raw GetDashboardCH: %v", err)
	}
	if len(raw.DailyStats) != 25 {
		t.Fatalf("fixture sanity: the oracle itself must report 25 hourly rows for a fall-back day, got %d", len(raw.DailyStats))
	}
	rawTotal := 0
	for _, s := range raw.DailyStats {
		rawTotal += s.Pageviews
	}
	if rawTotal != 2 {
		t.Fatalf("fixture sanity: oracle pageviews summed across the series = %d, want 2 (one per real occurrence)", rawTotal)
	}

	result, err := chClient.GetDashboardDaystate(context.Background(), in, "off")
	if err != nil {
		t.Fatalf("GetDashboardDaystate: %v", err)
	}
	got := result.Dash

	if len(got.DailyStats) != 25 {
		t.Fatalf("hourly DailyStats length: got %d want 25 — the fall-back day's repeated local hour must be TWO rows, not merged into one", len(got.DailyStats))
	}
	// Compared on WALL-CLOCK digits only ("2006-01-02 15:04"), not time.Time.Equal: the oracle's
	// own final-output stage (today_single_pass_ch_sql.go's `s_out`) re-labels its `date` column
	// via the same toString/toDateTime64-as-UTC trick this fix just removed from build_sql.go's
	// upstream `hour`, and Go's own ambiguous-local-time resolution then picks ONE fixed offset
	// (measured: CET) for BOTH fall-back occurrences once their digits round-trip through that
	// relabelling — so the oracle's own two "02:00" rows can display the same offset even though
	// their underlying real instants (and therefore their independently-aggregated pageviews/
	// visitors, checked below) are correctly one real hour apart. Wall-clock digits are exactly
	// what a dashboard renders, and still catch a genuinely wrong hour or a dropped/merged slot.
	for i := range raw.DailyStats {
		g, w := got.DailyStats[i], raw.DailyStats[i]
		const layout = "2006-01-02 15:04"
		if g.Date.Format(layout) != w.Date.Format(layout) {
			t.Errorf("DailyStats[%d].Date: got %v want %v", i, g.Date, w.Date)
		}
		if g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("DailyStats[%d]: got pageviews=%d visitors=%d want pageviews=%d visitors=%d", i, g.Pageviews, g.Visitors, w.Pageviews, w.Visitors)
		}
	}
}

// TestReadPathDaysWithoutDataAreEmpty (17-11-2026, an internal note):
// a range reaching days with no state used to be refused whole. Days before the site's first event, and days past
// its retention (DataFloor), hold no data, so they are served as empty and the result equals the raw build. A day
// with no state on or after the first event, inside retention, is a gap and still refuses.
func TestReadPathDaysWithoutDataAreEmpty(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)
	chClient := dsChClient(t, addr)
	loc := mustLoc(t, "Europe/Brussels")
	start := time.Date(2026, 6, 8, 0, 0, 0, 0, loc)
	days := make([]time.Time, 5)
	for i := range days {
		days[i] = start.AddDate(0, 0, i)
	}
	end := days[4].AddDate(0, 0, 1)

	build := func(siteID string, eventDays, stateDays []time.Time) {
		var events []rawEvent
		for _, d := range eventDays {
			events = append(events, rawEvent{
				sessionID: "s" + d.Format("20060102"), visitorID: "v" + d.Format("20060102"),
				path: "/", country: "BE", ts: d.Add(9 * time.Hour),
			})
		}
		dsSeed(t, db, siteID, events)
		dsSetWatermark(t, db, 9600)
		b := daystate.NewBuilder(db)
		lsn, commitTime, err := precut.Watermark(context.Background(), db)
		if err != nil {
			t.Fatalf("Watermark: %v", err)
		}
		for _, d := range stateDays {
			if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
				SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{d},
				Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
			}); err != nil {
				t.Fatalf("BuildChunk(%s): %v", d, err)
			}
		}
	}

	// 1. Before the first event: days[0], days[1] have no events and no state; served as zeros.
	young := uuid.New().String()
	build(young, days[2:], days[2:])
	in := buildSinglePassInput(young, start, end, loc, false)
	raw, err := chClient.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
	if err != nil {
		t.Fatalf("raw GetDashboardCH: %v", err)
	}
	result, err := chClient.GetDashboardDaystate(context.Background(), in, "off")
	if err != nil {
		t.Fatalf("days before the first event: GetDashboardDaystate: %v", err)
	}
	assertStatsEqual(t, result.Dash.Stats, raw.Stats)
	if raw.Stats.Visitors != 3 {
		t.Fatalf("fixture sanity: oracle visitors = %d, want 3", raw.Stats.Visitors)
	}
	if len(result.Dash.DailyStats) != 5 || len(raw.DailyStats) != 5 {
		t.Fatalf("DailyStats length: got %d, oracle %d, want 5", len(result.Dash.DailyStats), len(raw.DailyStats))
	}
	for i := range raw.DailyStats {
		g, w := result.Dash.DailyStats[i], raw.DailyStats[i]
		if !g.Date.Equal(w.Date) || g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("DailyStats[%d]: got %+v want %+v", i, *g, *w)
		}
	}

	// 2. A gap: events on every day, no state for days[1] (after the first event). Still refused.
	gap := uuid.New().String()
	build(gap, days, append([]time.Time{days[0]}, days[2:]...))
	if _, err := chClient.GetDashboardDaystate(context.Background(), buildSinglePassInput(gap, start, end, loc, false), "off"); !errors.Is(err, chdash.ErrDaystateIneligible) {
		t.Fatalf("a missing day after the first event: error = %v, want ErrDaystateIneligible", err)
	}

	// 2b. State that cannot serve (built under another timezone, as a definition change does) is treated like no
	// state: before the first event it reads as empty, after it it is a gap and refuses.
	utc := time.UTC
	buildUTC := func(siteID string, d time.Time) {
		b := daystate.NewBuilder(db)
		lsn, commitTime, err := precut.Watermark(context.Background(), db)
		if err != nil {
			t.Fatalf("Watermark: %v", err)
		}
		dUTC := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, utc)
		if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
			SiteID: siteID, TZ: "UTC", Loc: utc, Days: []time.Time{dUTC},
			Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
		}); err != nil {
			t.Fatalf("BuildChunk UTC(%s): %v", d, err)
		}
	}
	stale := uuid.New().String()
	build(stale, days[2:], days[2:])
	buildUTC(stale, days[0]) // before the first event, unservable (tz_mismatch)
	if _, err := chClient.GetDashboardDaystate(context.Background(), buildSinglePassInput(stale, start, end, loc, false), "off"); err != nil {
		t.Fatalf("unservable state before the first event: GetDashboardDaystate: %v", err)
	}
	staleGap := uuid.New().String()
	build(staleGap, days, append([]time.Time{days[0]}, days[2:]...))
	buildUTC(staleGap, days[1]) // after the first event, unservable: a gap
	if _, err := chClient.GetDashboardDaystate(context.Background(), buildSinglePassInput(staleGap, start, end, loc, false), "off"); !errors.Is(err, chdash.ErrDaystateIneligible) {
		t.Fatalf("unservable state after the first event: error = %v, want ErrDaystateIneligible", err)
	}

	// 3. Past retention: events on every day, state only from days[2]; with the retention floor at days[2] the two
	// earlier days are purged by policy and read as zeros (the events there are past what the site keeps).
	kept := uuid.New().String()
	build(kept, days, days[2:])
	inKept := buildSinglePassInput(kept, start, end, loc, false)
	if _, err := chClient.GetDashboardDaystate(context.Background(), inKept, "off"); !errors.Is(err, chdash.ErrDaystateIneligible) {
		t.Fatalf("no retention floor: error = %v, want ErrDaystateIneligible", err)
	}
	inKept.DataFloor = days[2]
	res, err := chClient.GetDashboardDaystate(context.Background(), inKept, "off")
	if err != nil {
		t.Fatalf("with the retention floor: GetDashboardDaystate: %v", err)
	}
	if res.Dash.Stats.Visitors != 3 {
		t.Errorf("with the retention floor: visitors = %d, want 3 (days[2..4] only)", res.Dash.Stats.Visitors)
	}
}
