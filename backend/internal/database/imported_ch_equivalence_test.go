package database_test

// Imported history on ClickHouse (PUL-17, Phase 2; design
// an internal note §5): every merged card of a
// ClickHouse build equals the Postgres leaves under the SAME import scope, row for row, in order.
//
// The fixture is written through the real writers (CreateDataImport → StoreDataImportPlan →
// ApplyDataImportStep → CompleteDataImport for the import; plain events rows for the native side),
// the import is copied into ClickHouse by the REAL reconciler (internal/analytics/chimport, as the
// writer identity CLICKHOUSE_TEST_IMPORT_MIRROR_WRITER_USERNAME when set), the native events by
// chLoadSiteFixture, and the ClickHouse build binds the generation the request's own scope names
// (PlanImportMerge + chdash.Client.ImportedGeneration) — the production path end to end, minus the
// HTTP layer. The oracle is each Postgres leaf with the request's scope on its context
// (WithImportScope), on a fixture whose closed days have no rollup rows, so every native number
// is computed from raw events: the forced-raw oracle of design §1.5.
//
// The day series' oracle is per-day GetStatsForDateRange, not GetTimeSeriesStats: the unfiltered
// Postgres day series reads closed days from the per-day rollups, which this fixture never writes
// (the construction TestCHSeriesDayGrainCloseDaysEquivalenceWithAGapDay already uses). Per day it is
// the same merge — the day's imported counts added to its native ones — and it is exactly what
// mergeImportedSeries must produce: visits NULL only on a day with neither instrument.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chimport"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// ihDay is the UTC calendar day n days before today.
func ihDay(n int) string { return time.Now().UTC().AddDate(0, 0, -n).Format("2006-01-02") }

// ihMonth returns the first and last day of the calendar month that starts `back` months before
// this one.
func ihMonth(back int) (string, string) {
	now := time.Now().UTC()
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -back, 0)
	return first.Format("2006-01-02"), first.AddDate(0, 1, -1).Format("2006-01-02")
}

func ihInt(v int) *int { return &v }

// ihImport is one imported day's worth of rows, built by name.
type ihImport struct{ rows database.ImportedRows }

func (b *ihImport) dim(date, dim, parent, value string, visitors int, visits, pageviews *int) *ihImport {
	b.rows.Dimensions = append(b.rows.Dimensions, database.ImportedDimension{Date: date, Dimension: dim, Parent: parent, Value: value,
		Visitors: visitors, Visits: visits, Pageviews: pageviews})
	return b
}

func (b *ihImport) acq(date, referrer string, src, med, camp *string, visitors, visits, pageviews int) *ihImport {
	key := referrer
	if src != nil {
		key += "|" + *src
	}
	if med != nil {
		key += "|" + *med
	}
	b.rows.Acquisition = append(b.rows.Acquisition, database.ImportedAcquisition{Date: date, Referrer: referrer,
		UTMSource: src, UTMMedium: med, UTMCampaign: camp, SrcSource: key, SrcMedium: "m", SrcCampaign: "c",
		SrcChannelGroup: "(test)", Visitors: visitors, Visits: visits, Pageviews: pageviews})
	return b
}

func (b *ihImport) daily(date string, visitors, visits, pageviews int) *ihImport {
	b.rows.Daily = append(b.rows.Daily, database.ImportedDaily{Date: date, Visitors: visitors, Visits: visits, Pageviews: pageviews})
	return b
}

func (b *ihImport) event(date, name, source string, visitors *int, count int) *ihImport {
	b.rows.Events = append(b.rows.Events, database.ImportedEvent{Date: date, Name: name, SourceName: source, Visitors: visitors, Count: count})
	return b
}

func ihStr(s string) *string { return &s }

// ihFixture is one site with both instruments: the import (seeded through the pull writer) and
// native events in the last six days.
type ihFixture struct {
	db   *database.Client
	cc   *chdash.Client
	site *database.Site
	imp  *database.DataImport
}

// ihWriterConn is the writer identity the reconciler copies as.
func ihWriterConn(t *testing.T) chdriver.Conn {
	t.Helper()
	user, pass := os.Getenv("CLICKHOUSE_TEST_IMPORT_MIRROR_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_IMPORT_MIRROR_WRITER_PASSWORD")
	if user == "" {
		user, pass = os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")
	}
	conn, err := chdriver.Open(&chdriver.Options{Addr: []string{chAddr(t)}, Auth: chdriver.Auth{Database: "pulse", Username: user, Password: pass}})
	if err != nil {
		t.Fatalf("writer conn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// ihMirror runs the real reconciler once for the fixture's import and fails unless it produced a
// ready generation.
func ihMirror(t *testing.T, db *database.Client, importID string) {
	t.Helper()
	store := chimport.NewStore(ihWriterConn(t))
	if err := store.ApplySchema(context.Background()); err != nil {
		t.Fatalf("mirror schema: %v", err)
	}
	r := chimport.NewReconciler(db, store, nil, chimport.Config{OnlyImports: []string{importID}})
	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("mirror pass: %v", err)
	}
}

// newIHFixture seeds the site (tz, hideUnknown), the import of [importFrom, importThrough] holding
// rows, native sessions, copies the import and loads the events into ClickHouse.
func newIHFixture(t *testing.T, tz string, hideUnknown bool, importFrom, importThrough string, rows database.ImportedRows, native func(siteID string)) *ihFixture {
	t.Helper()
	ctx := context.Background()
	db := dbtesting.OpenDB(t)
	ensureEventPartitionsBack(t, db, 2)
	site := seamSite(t, db, tz, 24)
	if _, err := db.DB().Exec(`UPDATE sites SET hide_unknown_locations = $2 WHERE id = $1`, site.ID, hideUnknown); err != nil {
		t.Fatal(err)
	}
	imp, err := db.CreateDataImport(ctx, database.NewDataImport{SiteID: site.ID, Source: sourceid.GA4})
	if err != nil {
		t.Fatalf("create import: %v", err)
	}
	if err := db.StoreDataImportPlan(ctx, imp.ID, database.DataImportPlan{
		PropertyID: "properties/1", PropertyName: "Example", SourceTimezone: tz,
		RangeStart: importFrom, RangeEnd: importThrough,
		Steps: []json.RawMessage{step("all", importFrom, importThrough)},
	}); err != nil {
		t.Fatalf("store plan: %v", err)
	}
	if _, err := db.ApplyDataImportStep(ctx, database.DataImportStepResult{
		ImportID: imp.ID, Step: 0, Offset: 0, Returned: 1, Exhausted: true, Report: "all", Rows: rows,
	}); err != nil {
		t.Fatalf("apply rows: %v", err)
	}
	if err := db.CompleteDataImport(ctx, imp.ID); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if native != nil {
		native(site.ID)
	}
	// * The engine reads pulse as production does (per-day state's tables are unqualified); the raw
	// * build qualifies every table, so one client serves both engines.
	f := &ihFixture{db: db, cc: chClientIn(t, "pulse"), site: loadSite(t, db, site.ID), imp: imp}
	chLoadSiteFixture(t, db, chRawConnIn(t, "pulse"), site.ID)
	ihMirror(t, db, imp.ID)
	return f
}

// build runs the ClickHouse dashboard build for [start, end] the way the engine does: the
// request's scope, its merge plan, the plan's ready generation.
func (f *ihFixture) build(t *testing.T, start, end time.Time, interval string, limit int) (*database.TodayDashboard, database.ImportMergePlan) {
	t.Helper()
	ctx := context.Background()
	scope, err := f.db.LoadImportScope(ctx, f.site)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := f.db.PlanImportMerge(ctx, scope, start, end, nil)
	if err != nil {
		t.Fatal(err)
	}
	loc := database.SiteLocation(f.site)
	in := database.TodaySinglePassInput{
		SiteID: f.site.ID, StartDate: start, EndDate: end, Timezone: f.site.Timezone, Loc: loc,
		SeriesEnd: end, Interval: interval, Limit: limit, CountryLimit: 250, GoalsLimit: 100,
		HideUnknownLocations: f.site.HideUnknownLocations,
	}
	if now := time.Now(); now.Before(in.SeriesEnd) {
		in.SeriesEnd = now
	}
	if plan.Merges() {
		gen, ok, err := f.cc.ImportedGeneration(ctx, plan.Key)
		if err != nil || !ok {
			t.Fatalf("no ready generation for %+v: %v", plan.Key, err)
		}
		in.Imported = plan.Merge(gen)
	}
	dash, err := f.cc.GetDashboardCH(ctx, in, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetDashboardCH: %v", err)
	}
	return dash, plan
}

// ihRow is a breakdown row reduced to what both engines must agree on exactly.
type ihRow struct {
	Key           string
	N, Visitors   int
	Bounce, AvgDu *float64
	Instrument    string
}

func (r ihRow) String() string {
	f := func(p *float64) string {
		if p == nil {
			return "NULL"
		}
		return fmt.Sprintf("%.6f", *p)
	}
	return fmt.Sprintf("{%s n=%d v=%d br=%s ad=%s %s}", r.Key, r.N, r.Visitors, f(r.Bounce), f(r.AvgDu), r.Instrument)
}

func ihFloatEq(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if *a == *b {
		return true
	}
	return math.Abs(*a-*b) <= 1e-9*math.Max(math.Abs(*a), math.Abs(*b))
}

// ihCompare asserts two ordered card lists are equal: same keys in the same order, exact counts,
// measured columns NULL-for-NULL (1e-9 relative), same instrument.
func ihCompare(t *testing.T, card string, got, want []ihRow) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d rows, want %d\n got  %v\n want %v", card, len(got), len(want), got, want)
		return
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Key != w.Key || g.N != w.N || g.Visitors != w.Visitors || g.Instrument != w.Instrument ||
			!ihFloatEq(g.Bounce, w.Bounce) || !ihFloatEq(g.AvgDu, w.AvgDu) {
			t.Errorf("%s[%d]: got %v want %v\n got  %v\n want %v", card, i, g, w, got, want)
			return
		}
	}
}

// ihAssertPageTie is the fixture's own control for design §5.2 case 5 (ihFullImport with ihNative):
// after the merge, '/B' and '/a' are tied on every ranking key of the pages card (pageviews, then
// visitors) at ranks 3 and 4, so only the path tie-break orders them — byte order, Postgres's
// COLLATE "C", puts '/B' first where a locale or case-insensitive order puts '/a' first — and a
// limit of 3 keeps exactly the byte-order winner. Without it, an order equal between the engines
// would prove nothing about the tie-break (the fixture once had no tie at all).
func ihAssertPageTie(t *testing.T, pages []*database.TopPage, limit int) {
	t.Helper()
	paths := make([]string, 0, len(pages))
	for _, p := range pages {
		paths = append(paths, p.Path)
	}
	want := []string{"/imported-top", "/imported-second", "/B", "/a"}
	if limit < len(want) {
		want = want[:limit]
	}
	if len(paths) < len(want) || fmt.Sprint(paths[:len(want)]) != fmt.Sprint(want) {
		t.Errorf("control (case 5): pages card at limit %d starts %v, want %v", limit, paths, want)
		return
	}
	if limit < 4 {
		return
	}
	b, a := pages[2], pages[3]
	if b.Pageviews != a.Pageviews || b.Visitors != a.Visitors || b.Pageviews != 6 || b.Visitors != 4 {
		t.Errorf("control (case 5): /B (%d pageviews, %d visitors) and /a (%d, %d) are not tied at 6 and 4 after the merge",
			b.Pageviews, b.Visitors, a.Pageviews, a.Visitors)
	}
	if b.Sources.Instrument() != database.InstrumentImported || a.Sources.Instrument() != database.InstrumentMixed {
		t.Errorf("control (case 5): /B is %v and /a %v, want imported and mixed (the tie spans the merge)",
			b.Sources.Instrument(), a.Sources.Instrument())
	}
}

func pagesRows(in []*database.TopPage) []ihRow {
	out := make([]ihRow, 0, len(in))
	for _, r := range in {
		out = append(out, ihRow{r.Path, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()})
	}
	return out
}

// ihCompareDashboard compares every merging card of dash with the Postgres leaves, under scope.
func (f *ihFixture) compareDashboard(t *testing.T, dash *database.TodayDashboard, start, end time.Time, limit int) {
	t.Helper()
	ctx := context.Background()
	scope, err := f.db.LoadImportScope(ctx, f.site)
	if err != nil {
		t.Fatal(err)
	}
	ctx = database.WithImportScope(ctx, scope)
	db, site := f.db, f.site
	hide := site.HideUnknownLocations
	must := func(err error, what string) {
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}

	// ─── headline ───
	ws, err := db.GetStatsForDateRange(ctx, site.ID, start, end, site.Timezone)
	must(err, "GetStatsForDateRange")
	gs := dash.Stats
	if gs.Pageviews != ws.Pageviews || gs.Visitors != ws.Visitors || gs.Visits != ws.Visits || gs.MeasuredVisits != ws.MeasuredVisits ||
		gs.BounceVisits != ws.BounceVisits || gs.DurationMeasuredVisits != ws.DurationMeasuredVisits ||
		!ihFloatEq(gs.BounceRate, ws.BounceRate) || !ihFloatEq(gs.AvgDuration, ws.AvgDuration) {
		t.Errorf("headline:\n got  %+v\n want %+v", *gs, *ws)
	}

	// ─── breakdowns ───
	tp, err := db.GetTopPages(ctx, site.ID, start, end, limit, nil)
	must(err, "GetTopPages")
	ihCompare(t, "pages", pagesRows(dash.TopPages), pagesRows(tp))
	en, err := db.GetEntryPages(ctx, site.ID, start, end, limit, nil)
	must(err, "GetEntryPages")
	ihCompare(t, "entry", pagesRows(dash.EntryPages), pagesRows(en))
	ex, err := db.GetExitPages(ctx, site.ID, start, end, limit, nil)
	must(err, "GetExitPages")
	ihCompare(t, "exit", pagesRows(dash.ExitPages), pagesRows(ex))

	ref, err := db.GetTopReferrers(ctx, site.ID, start, end, limit, nil)
	must(err, "GetTopReferrers")
	conv := func(n int, f func(i int) ihRow) []ihRow {
		out := make([]ihRow, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, f(i))
		}
		return out
	}
	ihCompare(t, "referrer",
		conv(len(dash.TopReferrers), func(i int) ihRow {
			r := dash.TopReferrers[i]
			return ihRow{r.Referrer, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}),
		conv(len(ref), func(i int) ihRow {
			r := ref[i]
			return ihRow{r.Referrer, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}))
	ch, err := db.GetChannelStats(ctx, site.ID, start, end, nil)
	must(err, "GetChannelStats")
	ihCompare(t, "channel",
		conv(len(dash.Channels), func(i int) ihRow {
			r := dash.Channels[i]
			return ihRow{r.Channel, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}),
		conv(len(ch), func(i int) ihRow {
			r := ch[i]
			return ihRow{r.Channel, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}))
	co, err := db.GetCountryStats(ctx, site.ID, start, end, 250, nil, hide)
	must(err, "GetCountryStats")
	ihCompare(t, "country",
		conv(len(dash.Countries), func(i int) ihRow {
			r := dash.Countries[i]
			return ihRow{r.Country, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}),
		conv(len(co), func(i int) ihRow {
			r := co[i]
			return ihRow{r.Country, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}))
	ci, err := db.GetCityStats(ctx, site.ID, start, end, limit, nil, hide)
	must(err, "GetCityStats")
	ihCompare(t, "city",
		conv(len(dash.Cities), func(i int) ihRow {
			r := dash.Cities[i]
			return ihRow{r.City + "|" + r.Country, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}),
		conv(len(ci), func(i int) ihRow {
			r := ci[i]
			return ihRow{r.City + "|" + r.Country, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}))
	re, err := db.GetRegionStats(ctx, site.ID, start, end, limit, nil, hide)
	must(err, "GetRegionStats")
	ihCompare(t, "region",
		conv(len(dash.Regions), func(i int) ihRow {
			r := dash.Regions[i]
			return ihRow{r.Region + "|" + r.Country, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}),
		conv(len(re), func(i int) ihRow {
			r := re[i]
			return ihRow{r.Region + "|" + r.Country, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}))
	la, err := db.GetLanguageStats(ctx, site.ID, start, end, limit, nil)
	must(err, "GetLanguageStats")
	ihCompare(t, "language",
		conv(len(dash.Languages), func(i int) ihRow {
			r := dash.Languages[i]
			return ihRow{r.Language, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}),
		conv(len(la), func(i int) ihRow {
			r := la[i]
			return ihRow{r.Language, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}))
	br, err := db.GetBrowserStats(ctx, site.ID, start, end, limit, nil)
	must(err, "GetBrowserStats")
	ihCompare(t, "browser",
		conv(len(dash.Browsers), func(i int) ihRow {
			r := dash.Browsers[i]
			return ihRow{r.Browser, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}),
		conv(len(br), func(i int) ihRow {
			r := br[i]
			return ihRow{r.Browser, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}))
	osr, err := db.GetOSStats(ctx, site.ID, start, end, limit, nil)
	must(err, "GetOSStats")
	ihCompare(t, "os",
		conv(len(dash.OS), func(i int) ihRow {
			r := dash.OS[i]
			return ihRow{r.OS, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}),
		conv(len(osr), func(i int) ihRow {
			r := osr[i]
			return ihRow{r.OS, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}))
	de, err := db.GetDeviceStats(ctx, site.ID, start, end, limit, nil)
	must(err, "GetDeviceStats")
	ihCompare(t, "device",
		conv(len(dash.Devices), func(i int) ihRow {
			r := dash.Devices[i]
			return ihRow{r.Device, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}),
		conv(len(de), func(i int) ihRow {
			r := de[i]
			return ihRow{r.Device, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}))
	sr, err := db.GetScreenResolutionStats(ctx, site.ID, start, end, limit, nil)
	must(err, "GetScreenResolutionStats")
	ihCompare(t, "screen_resolution",
		conv(len(dash.ScreenResolutions), func(i int) ihRow {
			r := dash.ScreenResolutions[i]
			return ihRow{r.ScreenResolution, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}),
		conv(len(sr), func(i int) ihRow {
			r := sr[i]
			return ihRow{r.ScreenResolution, r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}))
	ca, err := db.GetCampaigns(ctx, site.ID, start, end, limit, nil)
	must(err, "GetCampaigns")
	ihCompare(t, "campaign",
		conv(len(dash.Campaigns), func(i int) ihRow {
			r := dash.Campaigns[i]
			return ihRow{strings.Join([]string{r.Source, r.Medium, r.Campaign, r.Term, r.Content}, "|"), r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}),
		conv(len(ca), func(i int) ihRow {
			r := ca[i]
			return ihRow{strings.Join([]string{r.Source, r.Medium, r.Campaign, r.Term, r.Content}, "|"), r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration, r.Sources.Instrument()}
		}))
	go1, err := db.GetGoalCounts(ctx, site.ID, start, end, 100, nil)
	must(err, "GetGoalCounts")
	goalRows := func(in []*database.GoalCountStat) []string {
		out := make([]string, 0, len(in))
		for _, g := range in {
			out = append(out, fmt.Sprintf("%s c=%d v=%d nc=%d nv=%d %s", g.EventName, g.Count, g.Visitors, g.NativeCount, g.NativeVisitors, g.Instrument))
		}
		return out
	}
	if g, w := goalRows(dash.GoalCounts), goalRows(go1); fmt.Sprint(g) != fmt.Sprint(w) {
		t.Errorf("goals:\n got  %v\n want %v", g, w)
	}
	lg, err := db.GetLanguageGroupStats(ctx, site.ID, start, end, limit, nil)
	must(err, "GetLanguageGroupStats")
	if (lg == nil) != (dash.LanguageGroups == nil) {
		t.Errorf("language groups: ClickHouse nil=%v, Postgres nil=%v (nil exactly when the language card merges)", dash.LanguageGroups == nil, lg == nil)
	}

	// ─── day series: per-day merged headline ───
	loc := database.SiteLocation(site)
	if len(dash.SeriesDay) == 0 {
		t.Fatal("the build carries no day series")
	}
	for _, b := range dash.SeriesDay {
		d0 := b.Date.In(loc)
		ds := time.Date(d0.Year(), d0.Month(), d0.Day(), 0, 0, 0, 0, loc)
		de := ds.AddDate(0, 0, 1).Add(-time.Microsecond)
		w, err := db.GetStatsForDateRange(ctx, site.ID, ds, de, site.Timezone)
		must(err, "per-day GetStatsForDateRange")
		var wantVisits *int
		if w.Visitors > 0 || w.Visits > 0 {
			v := w.Visits
			wantVisits = &v
		}
		if b.Pageviews != w.Pageviews || b.Visitors != w.Visitors || fmt.Sprint(derefOr(b.Visits)) != fmt.Sprint(derefOr(wantVisits)) {
			t.Errorf("series day %s: got pv=%d v=%d visits=%v, want pv=%d v=%d visits=%v", ds.Format("2006-01-02"),
				b.Pageviews, b.Visitors, derefOr(b.Visits), w.Pageviews, w.Visitors, derefOr(wantVisits))
		}
	}
}

func derefOr(p *int) any {
	if p == nil {
		return "NULL"
	}
	return *p
}

// ihNative seeds the native side every merged case shares: four sessions on days 6..3 before
// today, at noon UTC, one of them two pageviews long (a measured bounce rate and duration), one
// with a NULL referrer (it reads 'Direct', the imported spelling of a direct visit, so the two
// instruments' keys meet), and a native custom event.
func ihNative(t *testing.T, db *database.Client) func(siteID string) {
	return func(siteID string) {
		day := func(n int) time.Time {
			return time.Now().UTC().AddDate(0, 0, -n).Truncate(24 * time.Hour).Add(12 * time.Hour)
		}
		rrSeedEvent(t, db, siteID, rrEvent{sessionID: "n1", visitorID: "nv1", path: "/b", referrer: "google.com", country: "BE", region: "Flanders",
			city: "Ghent", browser: "Firefox", os: "Linux", screen: "1920x1080", language: "nl", ts: day(6), engagedDuration: rrF64(30)})
		rrSeedEvent(t, db, siteID, rrEvent{sessionID: "n1", visitorID: "nv1", path: "/native-only", referrer: "google.com", country: "BE", region: "Flanders",
			city: "Ghent", browser: "Firefox", os: "Linux", screen: "1920x1080", language: "nl", ts: day(6).Add(time.Minute), engagedDuration: rrF64(12)})
		rrSeedEvent(t, db, siteID, rrEvent{sessionID: "n2", visitorID: "nv2", path: "/b", country: "NL", region: "Utrecht", city: "Utrecht",
			browser: "Safari", os: "iOS", deviceType: "mobile", language: "fr", utmSource: "news", utmMedium: "email", utmCampaign: "launch", ts: day(5)})
		rrSeedEvent(t, db, siteID, rrEvent{sessionID: "n3", visitorID: "nv3", path: "/a", referrer: "chatgpt.com", browser: "Chrome", os: "Windows",
			language: "de", ts: day(4)})
		rrSeedEvent(t, db, siteID, rrEvent{sessionID: "n4", visitorID: "nv4", path: "/a", country: "BE", browser: "Chrome", os: "Windows", ts: day(3)})
		rrSeedEvent(t, db, siteID, rrEvent{sessionID: "n4", visitorID: "nv4", eventName: "signup", path: "/a", ts: day(3).Add(time.Second)})
	}
}

// ihFullImport is the import every merged case shares, on days imp(14)..imp(70) before today plus
// one whole calendar month: an imported-only page that outranks every native one, a second
// imported-only page, then two pages tied on every ranking key AFTER the merge with ihNative —
// '/B' imported only (pageviews 6, visitors 4) and '/a' imported (4, 2) plus its two native
// pageviews from two visitors (2, 2) — whose byte order ('/B' < '/a') and locale order disagree, at
// ranks 3 and 4, so a limit of 3 cuts exactly between them (design §5.2 case 5; ihAssertPageTie
// proves the tie is real), imported 'Direct' and
// Google.com acquisition rows (NULL utm_medium), Chatgpt.com and 'Shared Link' (channel
// classification), a tagged campaign, an imported region with no country (an empty parent → 'Unknown') and an
// 'Unknown' city, imported-only and shared goals including '(other)' and a NULL visitor count, and
// the whole month with a monthly unique count below the sum of its days.
func ihFullImport(wholeFrom, wholeThrough string) database.ImportedRows {
	b := &ihImport{}
	for _, d := range []string{ihDay(30), ihDay(20)} {
		b.daily(d, 40, 50, 120)
		b.dim(d, "page", "", "/imported-top", 30, ihInt(35), ihInt(100))
		b.dim(d, "page", "", "/imported-second", 6, ihInt(6), ihInt(8))
		b.dim(d, "page", "", "/B", 2, ihInt(2), ihInt(3))
		b.dim(d, "page", "", "/a", 1, ihInt(1), ihInt(2)) // + ihNative's two /a pageviews: tied with /B
		b.dim(d, "page", "", "/b", 3, ihInt(3), nil)      // pageviews unmeasured: contributes 0
		b.dim(d, "entry_page", "", "/imported-top", 25, ihInt(30), nil)
		b.dim(d, "entry_page", "", "/b", 4, ihInt(4), nil)
		b.dim(d, "exit_page", "", "/imported-top", 20, ihInt(22), nil)
		b.dim(d, "country", "", "BE", 10, ihInt(12), ihInt(30))
		b.dim(d, "country", "", "DE", 9, ihInt(9), ihInt(20))
		b.dim(d, "country", "", "Unknown", 4, ihInt(4), ihInt(4))
		b.dim(d, "region", "BE", "Flanders", 6, ihInt(7), ihInt(15))
		b.dim(d, "region", "", "Unknown", 3, ihInt(3), ihInt(3))
		b.dim(d, "city", "BE", "Ghent", 5, ihInt(5), ihInt(9))
		b.dim(d, "city", "DE", "Unknown", 2, ihInt(2), ihInt(2))
		b.dim(d, "browser", "", "Firefox", 8, ihInt(9), ihInt(25))
		b.dim(d, "browser", "", "Edge", 7, ihInt(7), ihInt(10))
		b.dim(d, "os", "", "Linux", 6, ihInt(6), ihInt(14))
		b.dim(d, "device", "", "desktop", 12, ihInt(14), ihInt(40))
		b.dim(d, "device", "", "tablet", 3, ihInt(3), ihInt(5))
		b.dim(d, "language", "", "nl", 5, ihInt(5), ihInt(11))
		b.dim(d, "language", "", "en", 9, ihInt(9), ihInt(19))
		b.dim(d, "screen_resolution", "", "1920x1080", 4, ihInt(4), ihInt(8))
		b.acq(d, "Direct", nil, nil, nil, 11, 12, 25)
		b.acq(d, "Google.com", nil, nil, nil, 8, 9, 20)
		b.acq(d, "google.com", nil, nil, nil, 3, 3, 6)
		b.acq(d, "Chatgpt.com", nil, nil, nil, 2, 2, 3)
		b.acq(d, "Shared Link", nil, nil, nil, 1, 1, 1)
		b.acq(d, "newsletter.example", ihStr("news"), ihStr("email"), ihStr("launch"), 4, 4, 8)
		b.acq(d, "ads.example", ihStr("ads"), nil, nil, 5, 5, 7)
		b.event(d, "purchase", "purchase", ihInt(6), 9)
		b.event(d, "signup", "sign_up", nil, 2)
		b.event(d, "(other)", "misc", ihInt(1), 1)
	}
	// * The whole month: three days whose unique counts sum above the month's own count.
	first, _ := time.Parse("2006-01-02", wholeFrom)
	for i := 0; i < 3; i++ {
		b.daily(first.AddDate(0, 0, i*7).Format("2006-01-02"), 10, 11, 12)
	}
	b.rows.Monthly = append(b.rows.Monthly, database.ImportedMonthly{Month: wholeFrom, Visitors: 18, FullMonth: true})
	_ = wholeThrough
	return b.rows
}

// TestCHImportedDashboardEqualsPostgres is the main merged case (design §5.2 cases 1, 4, 5, 11, 14,
// 16, 17, 22): one site, both instruments, a range covering the import and the native days, every
// merging card compared in order at a limit small enough that the imported-only page must rank in
// and the cut falls between the two tied pages (limit 3) and at one that holds every row (100),
// with hide_unknown off and on (case 15).
//
// Mutation checks (each run, each failing the named card; see the as-built section):
//   - pages' cheap phase without the imported pageviews (pg_cheap's UNION branch) → pages
//   - ch_dim_merged without the imported rows → every standard dimension
//   - the dimension cards reading ch_dim_out instead of ch_dim_merged → every standard dimension
//   - importedCHBase without `date <= {imp_through:Date32}` → the headline and every card
//   - the geo key's empty-parent → 'Unknown' mapping → region
//   - the channel key's coalesce of utm_medium → channel
//   - goals' native_count from the merged count → goals
//   - the language groups kept when language merges → language groups
//   - the merged pages card ordered by lower(path) instead of path (locale-like tie-break) → pages
func TestCHImportedDashboardEqualsPostgres(t *testing.T) {
	for _, hide := range []bool{false, true} {
		t.Run(fmt.Sprintf("hide_unknown=%v", hide), func(t *testing.T) {
			db := dbtesting.OpenDB(t)
			wholeFrom, wholeThrough := ihMonth(2)
			from := wholeFrom
			if d := ihDay(30); d < from {
				from = d
			}
			f := newIHFixture(t, "Europe/Brussels", hide, from, ihDay(14), ihFullImport(wholeFrom, wholeThrough), ihNative(t, db))
			start, end := dayRange(t, from, ihDay(1), database.SiteLocation(f.site))
			for _, limit := range []int{3, 100} {
				dash, plan := f.build(t, start, end, "day", limit)
				if !plan.Merges() || !plan.Has("page") || !plan.Has("language") || !plan.Has(database.ImportedEventsFamily) {
					t.Fatalf("control: the plan does not merge the fixture's families: %+v", plan)
				}
				f.compareDashboard(t, dash, start, end, limit)
				if limit == 3 && (len(dash.TopPages) == 0 || dash.TopPages[0].Path != "/imported-top" || dash.TopPages[0].Sources.Instrument() != database.InstrumentImported) {
					t.Fatalf("control: the imported-only page does not lead the pages card: %v", pagesRows(dash.TopPages))
				}
				ihAssertPageTie(t, dash.TopPages, limit)
			}
		})
	}
}

// ihSmallImport is one row per family per day for days, enough to make every card merge.
func ihSmallImport(days ...string) database.ImportedRows {
	b := &ihImport{}
	for i, d := range days {
		n := 3 + i
		b.daily(d, n, n+1, 2*n)
		b.dim(d, "page", "", "/imp", n, ihInt(n), ihInt(2*n))
		b.dim(d, "entry_page", "", "/imp", n, ihInt(n), nil)
		b.dim(d, "exit_page", "", "/imp", n, ihInt(n), nil)
		b.dim(d, "country", "", "BE", n, ihInt(n), ihInt(2*n))
		b.dim(d, "browser", "", "Firefox", n, ihInt(n), ihInt(2*n))
		b.dim(d, "language", "", "nl", n, ihInt(n), ihInt(2*n))
		b.acq(d, "Direct", nil, nil, nil, n, n, 2*n)
		b.event(d, "signup", "sign_up", ihInt(1), n)
	}
	return b.rows
}

// ihLocalDay is the site-local calendar day n days before today in loc, as YYYY-MM-DD.
func ihLocalDay(loc *time.Location, n int) string {
	now := time.Now().In(loc)
	return time.Date(now.Year(), now.Month(), now.Day()-n, 0, 0, 0, 0, loc).Format("2006-01-02")
}

// TestCHImportedMergeClipsAtTheNativeBoundary is design §5.2 cases 1–3, 19 and 23: the clip is Go's,
// and the ClickHouse merge reads exactly the days it names.
//   - native_boundary: the first native pageview at 00:30 local on day N, the import covering
//     N−5…N+2 (copied through N+2): the span stops at N−1, so the copied rows on N…N+2 must never
//     be read — the `date <= {imp_through}` predicate (mutation M9) is what keeps them out; ranges
//     ending before, on and after the boundary, and one starting inside the import (the
//     `date >= {imp_from}` predicate).
//   - timezone_change: the same site moved to a zone where 00:30 is the previous day: the span is
//     recomputed in the new zone (the generation is the same: the key did not move).
//   - retention_floor: a 12-month history window (the solo plan's) raises the span's first day; the
//     copied rows before it stay out.
//   - date_2005: an import of 2005 (Date32 holds it; Date would not hold days before 1970, and a
//     cast would wrap them).
func TestCHImportedMergeClipsAtTheNativeBoundary(t *testing.T) {
	t.Run("native_boundary_and_timezone_change", func(t *testing.T) {
		const tz = "Pacific/Auckland"
		loc, _ := time.LoadLocation(tz)
		db := dbtesting.OpenDB(t)
		dN := ihLocalDay(loc, 5)
		nDay, _ := time.ParseInLocation("2006-01-02", dN, loc)
		day := func(k int) string { return nDay.AddDate(0, 0, k).Format("2006-01-02") }
		rows := ihSmallImport(day(-5), day(-4), day(-3), day(-1), day(0), day(1), day(2))
		f := newIHFixture(t, tz, false, day(-5), day(2), rows, func(siteID string) {
			rrSeedEvent(t, db, siteID, rrEvent{sessionID: "nb1", visitorID: "nbv1", path: "/imp", country: "BE", browser: "Firefox",
				language: "nl", ts: nDay.Add(30 * time.Minute)})
			rrSeedEvent(t, db, siteID, rrEvent{sessionID: "nb2", visitorID: "nbv2", path: "/n", ts: nDay.AddDate(0, 0, 2).Add(10 * time.Hour)})
		})
		ranges := [][2]string{{day(-10), day(-1)}, {day(-4), day(3)}, {day(-2), day(4)}, {day(0), day(4)}}
		check := func(t *testing.T) {
			sloc := database.SiteLocation(f.site)
			for _, r := range ranges {
				start, end := dayRange(t, r[0], r[1], sloc)
				dash, plan := f.build(t, start, end, "day", 10)
				f.compareDashboard(t, dash, start, end, 10)
				if r[0] == day(0) && plan.Merges() {
					t.Errorf("a range starting on the first native day merged %+v", plan.Span)
				}
			}
		}
		check(t)
		// * Move the site to UTC: 00:30 in Auckland is the previous day's 11:30 UTC, so the native
		// * first day — and the span's last day — move one day earlier, from the same instant.
		if _, err := f.db.DB().Exec(`UPDATE sites SET timezone = 'UTC' WHERE id = $1`, f.site.ID); err != nil {
			t.Fatal(err)
		}
		f.site = loadSite(t, f.db, f.site.ID)
		check(t)
	})

	t.Run("retention_floor", func(t *testing.T) {
		db := dbtesting.OpenDB(t)
		old := []string{ihDay(500), ihDay(420), ihDay(200), ihDay(40)}
		f := newIHFixture(t, "UTC", false, ihDay(520), ihDay(30), ihSmallImport(old...), ihNative(t, db))
		dbtesting.SetSiteRetention(t, f.db, f.site.ID, 12)
		f.site = loadSite(t, f.db, f.site.ID)
		start, end := dayRange(t, ihDay(520), ihDay(1), time.UTC)
		dash, plan := f.build(t, start, end, "day", 10)
		if plan.Span == nil || plan.Span.From <= ihDay(420) {
			t.Fatalf("control: the history window does not raise the span: %+v", plan.Span)
		}
		f.compareDashboard(t, dash, start, end, 10)
	})

	t.Run("date_2005", func(t *testing.T) {
		f := newIHFixture(t, "UTC", false, "2005-03-01", "2005-03-31", ihSmallImport("2005-03-01", "2005-03-15", "2005-03-31"), nil)
		// * No site keeps 2005 since 06-11-2026 (its plan's window clips it), so the window is lifted on this
		// * in-memory row, which both engines' scope is loaded from: what this case guards is Date32.
		f.site.DataRetentionMonths = 0
		start, end := dayRange(t, "2005-02-20", "2005-04-05", time.UTC)
		dash, plan := f.build(t, start, end, "day", 10)
		if !plan.Merges() || dash.Stats.Visitors == 0 {
			t.Fatalf("control: the 2005 import is not merged: plan %+v, visitors %d", plan.Span, dash.Stats.Visitors)
		}
		f.compareDashboard(t, dash, start, end, 10)
	})
}

// buildDaystate builds per-day state for every site-local day of [start, end] with the real
// builder, as the background builder does.
func (f *ihFixture) buildDaystate(t *testing.T, start, end time.Time) {
	t.Helper()
	ctx := context.Background()
	ch := chRawConnIn(t, "pulse")
	if err := daystate.ApplySchema(ctx, ch); err != nil {
		t.Fatalf("daystate.ApplySchema: %v", err)
	}
	lsn, commitTime, err := precut.Watermark(ctx, ch)
	if err != nil || commitTime.IsZero() {
		t.Fatalf("precut.Watermark: %v %v", commitTime, err)
	}
	loc := database.SiteLocation(f.site)
	var days []time.Time
	for d := start.In(loc); !d.After(end); d = d.AddDate(0, 0, 1) {
		days = append(days, time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc))
	}
	if _, err := daystate.NewBuilder(ch).BuildChunk(ctx, daystate.BuildChunkInput{
		SiteID: f.site.ID, TZ: f.site.Timezone, Loc: loc, Days: days,
		Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
	}); err != nil {
		t.Fatalf("BuildChunk: %v", err)
	}
}

// daystateInput is the day-state read's input for [start, end] with the plan's merge.
func (f *ihFixture) daystateInput(t *testing.T, start, end time.Time, interval string, limit int) (database.TodaySinglePassInput, database.ImportMergePlan) {
	t.Helper()
	ctx := context.Background()
	scope, err := f.db.LoadImportScope(ctx, f.site)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := f.db.PlanImportMerge(ctx, scope, start, end, nil)
	if err != nil {
		t.Fatal(err)
	}
	in := database.TodaySinglePassInput{
		SiteID: f.site.ID, StartDate: start, EndDate: end, Timezone: f.site.Timezone, Loc: database.SiteLocation(f.site),
		SeriesEnd: end, Interval: interval, Limit: limit, CountryLimit: 250, GoalsLimit: 100,
		HideUnknownLocations: f.site.HideUnknownLocations,
	}
	if plan.Merges() {
		gen, ok, err := f.cc.ImportedGeneration(ctx, plan.Key)
		if err != nil || !ok {
			t.Fatalf("no ready generation for %+v: %v", plan.Key, err)
		}
		in.Imported = plan.Merge(gen)
	}
	return in, plan
}

// TestCHImportedDaystateEqualsPostgres is the same comparison through per-day state — the engine
// that answers every range past the raw build's cap, where imported history is mostly viewed:
// GetDashboardDaystate with both dimension paths (the one-pass statement and the per-dimension
// pruned one, whose bound is native pageviews + imported visitors), the shared build
// (GetSharedBuildDaystateResult, which carries the day series beside the cards) and the week and
// month series against GetTimeSeriesStats' own week/month branch (the monthly rule).
//
// Mutation checks: MergeDimImportedSQL's bound without the imported visitors (topk on npv alone) →
// the pruned path drops an imported-only value that outranks the cut; MergePathImportedSQL's cheap
// rank without the imported count → pages; the page bounce rate over merged visits (ratioPtr on
// Visits) → pages' bounce rate.
func TestCHImportedDaystateEqualsPostgres(t *testing.T) {
	db := dbtesting.OpenDB(t)
	wholeFrom, wholeThrough := ihMonth(2)
	from := wholeFrom
	if d := ihDay(30); d < from {
		from = d
	}
	f := newIHFixture(t, "Europe/Brussels", true, from, ihDay(14), ihFullImport(wholeFrom, wholeThrough), ihNative(t, db))
	loc := database.SiteLocation(f.site)
	start, end := dayRange(t, from, ihDay(1), loc)
	f.buildDaystate(t, start, end)
	ctx := context.Background()

	for _, onePass := range []bool{true, false} {
		for _, limit := range []int{3, 100} {
			t.Run(fmt.Sprintf("one_pass=%v/limit=%d", onePass, limit), func(t *testing.T) {
				max := uint64(1 << 40)
				if !onePass {
					max = 0
				}
				restore := chdash.SetDaystateOnePassMaxRows(max)
				defer restore()
				in, plan := f.daystateInput(t, start, end, "day", limit)
				if !plan.Merges() {
					t.Fatal("control: nothing merges")
				}
				res, err := f.cc.GetDashboardDaystate(ctx, in, "off")
				if err != nil {
					t.Fatalf("GetDashboardDaystate: %v", err)
				}
				res.Dash.SeriesDay = res.Dash.DailyStats
				f.compareDashboard(t, res.Dash, start, end, limit)
				ihAssertPageTie(t, res.Dash.TopPages, limit)
				shared, err := f.cc.GetSharedBuildDaystateResult(ctx, in, "off")
				if err != nil {
					t.Fatalf("GetSharedBuildDaystateResult: %v", err)
				}
				f.compareDashboard(t, shared.Dash, start, end, limit)
				ihAssertPageTie(t, shared.Dash.TopPages, limit)
			})
		}
	}

	t.Run("week_month_series", func(t *testing.T) {
		scope, err := f.db.LoadImportScope(ctx, f.site)
		if err != nil {
			t.Fatal(err)
		}
		pctx := database.WithImportScope(ctx, scope)
		for _, iv := range []string{"week", "month"} {
			in, _ := f.daystateInput(t, start, end, iv, 10)
			got, err := f.cc.GetSeriesWeekMonthDaystate(ctx, in, iv, "off")
			if err != nil {
				t.Fatalf("%s: GetSeriesWeekMonthDaystate: %v", iv, err)
			}
			want, err := f.db.GetTimeSeriesStats(pctx, f.site.ID, start, end, iv, nil, f.site.Timezone)
			if err != nil {
				t.Fatalf("%s: GetTimeSeriesStats: %v", iv, err)
			}
			assertDailyStatsEqual(t, iv, want, got)
		}
	})
	_ = sort.Strings
}
