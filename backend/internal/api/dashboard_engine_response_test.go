package api

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// A ClickHouse-served dashboard must carry every base field the Postgres-served one does. The
// dashboard page reads `dashboard.site` and renders "Site not found" without it, on an HTTP 200.
func TestAssembleCHDashboardResponseKeepsBaseFields(t *testing.T) {
	site := &database.Site{ID: "00000000-0000-0000-0000-000000000001", Domain: "example.test", Name: "Example"}
	base := &DashboardResponse{
		Site:          NewPublicSiteResponse(site),
		Imported:      database.ImportedProvenance{Included: true},
		ImportedCards: map[string]database.ImportedProvenance{"pages": {Included: true}},
		ImportedGoals: database.ImportedProvenance{Included: true},
	}
	wantImported := base.Imported
	dash := &database.TodayDashboard{Stats: &database.Stats{Pageviews: 7}}
	sb := &chdash.SharedBuild{Dash: dash, BuiltLimit: 10}

	got := assembleCHDashboardResponse(base, sb, "day", 10, 3, nil)

	if got.Site == nil || got.Site.Domain != "example.test" {
		t.Fatalf("site dropped from the ClickHouse response: %+v", got.Site)
	}
	if got.ImportedCards == nil || !got.ImportedCards["pages"].Included {
		t.Fatalf("imported-card provenance dropped: %+v", got.ImportedCards)
	}
	if got.Imported.Included != wantImported.Included {
		t.Fatalf("imported provenance changed: %+v vs %+v", got.Imported, wantImported)
	}
	if !got.ImportedGoals.Included {
		t.Fatalf("imported-goals provenance dropped: %+v", got.ImportedGoals)
	}
	if got.Stats == nil || got.Stats.Pageviews != 7 {
		t.Fatalf("cards not filled from the ClickHouse result: %+v", got.Stats)
	}
	if got.RealtimeVisitors != 3 {
		t.Fatalf("realtime visitors = %d, want 3", got.RealtimeVisitors)
	}
}

// TestAssembleCHDashboardResponseReadsOwnIntervalNotWhicheverBuiltTheShare is the regression for
// the PULSE-282 Track A F4 cross-reader finding documented on assembleCHDashboardResponse's own
// doc comment: a *chdash.SharedBuild is shared across every reader of the identical (site, range,
// filters, live) key, and chdash.SharedBuildStore.GetOrBuild's own singleflight key is not keyed
// by interval — so Dash.DailyStats, which today_single_pass.go populates from whichever ONE
// caller's Interval actually triggered the build, can belong to a DIFFERENT caller's grain than
// the one THIS response is for. Dash.SeriesHour/SeriesDay, by contrast, are populated
// UNCONDITIONALLY regardless of who built it.
//
// Fixture: a build whose DailyStats was populated as if "hour" had won the race (a single
// mid-afternoon bucket, never a plausible DAY bucket's own midnight timestamp) while SeriesDay
// correctly holds a distinct, checkable day-grain row. A caller asking this response for "day"
// must get SeriesDay's own content, never the stale/wrong-grain DailyStats a DIFFERENT caller's
// build happened to leave behind — proving assembleCHDashboardResponse reads back by the
// CALLER's own interval, not by whatever the shared Dash.DailyStats field already holds.
func TestAssembleCHDashboardResponseReadsOwnIntervalNotWhicheverBuiltTheShare(t *testing.T) {
	wrongGrainHourBucket := &database.DailyStat{Pageviews: 999, Visitors: 999}
	correctDayBucket := &database.DailyStat{Pageviews: 42, Visitors: 7}
	dash := &database.TodayDashboard{
		// Simulates an "hour" caller having won GetOrBuild's singleflight race for this key:
		// DailyStats mirrors SeriesHour's own (wrong-for-this-response) content.
		DailyStats: []*database.DailyStat{wrongGrainHourBucket},
		SeriesHour: []*database.DailyStat{wrongGrainHourBucket},
		SeriesDay:  []*database.DailyStat{correctDayBucket},
	}
	sb := &chdash.SharedBuild{Dash: dash, BuiltLimit: 10}

	got := assembleCHDashboardResponse(&DashboardResponse{}, sb, "day", 10, 0, nil)

	if len(got.DailyStats) != 1 || got.DailyStats[0].Pageviews != correctDayBucket.Pageviews || got.DailyStats[0].Visitors != correctDayBucket.Visitors {
		t.Fatalf("a \"day\" response must read SeriesDay's own content, got %+v — reading the shared Dash.DailyStats field directly would have returned the WRONG grain (%+v) left behind by whichever caller actually triggered this build",
			got.DailyStats, wrongGrainHourBucket)
	}
}

// chResponseBaseFields are the DashboardResponse fields that come from the build's base response
// (buildDashboardOnce) or from the handler (DateRange, Interval), never from the
// engine's card result. Every other field is a card and must be filled from the ClickHouse result.
var chResponseBaseFields = map[string]bool{
	"Site": true, "DateRange": true, "Interval": true,
	"Imported": true, "ImportedCards": true, "ImportedGoals": true,
}

// fillEveryField sets every field of the struct v points at to a non-zero value, by kind, so a
// field the code under test drops or never writes is visible by name.
func fillEveryField(t *testing.T, v reflect.Value) {
	t.Helper()
	tp := v.Type()
	for i := 0; i < tp.NumField(); i++ {
		f := v.Field(i)
		switch f.Kind() {
		case reflect.Slice:
			f.Set(reflect.Append(reflect.MakeSlice(f.Type(), 0, 1), reflect.New(f.Type().Elem().Elem())))
		case reflect.Ptr:
			f.Set(reflect.New(f.Type().Elem()))
		case reflect.Int:
			f.SetInt(7)
		case reflect.String:
			f.SetString("x")
		case reflect.Struct:
			fillStruct(t, tp.Field(i).Name, f)
		case reflect.Map:
			if f.Type().Key().Kind() != reflect.String || f.Type().Elem().Kind() != reflect.Struct {
				t.Fatalf("field %s is a %s — teach this test how to fill it", tp.Field(i).Name, f.Type())
			}
			m := reflect.MakeMap(f.Type())
			entry := reflect.New(f.Type().Elem()).Elem()
			fillStruct(t, tp.Field(i).Name, entry)
			m.SetMapIndex(reflect.ValueOf("x"), entry)
			f.Set(m)
		default:
			t.Fatalf("field %s has kind %s — teach this test how to fill it", tp.Field(i).Name, f.Kind())
		}
	}
}

// TestAssembleCHDashboardResponseCarriesEveryField pins the ClickHouse response assembly to the
// whole DashboardResponse, in both directions, so a field added later cannot silently ship as its
// zero value on ClickHouse-served dashboards only:
//   - every base field survives assembly unchanged (the "site": null regression), and
//   - every other field is filled from the ClickHouse result (a card the per-card path fills but
//     fillFromTodayDashboard does not).
func TestAssembleCHDashboardResponseCarriesEveryField(t *testing.T) {
	dash := &database.TodayDashboard{}
	fillEveryField(t, reflect.ValueOf(dash).Elem())
	// BuiltLimit/limit just needs to be >= the single element fillEveryField puts in every slice
	// field, so none of them is truncated away by assembleCHDashboardResponse's own per-card
	// truncation — this test is about field COVERAGE, not F4's truncation behaviour (that is
	// TestSharedBuildTruncatesListCardsToOriginalLimit's own job, dashboard_engine_shared_build_test.go).
	sb := &chdash.SharedBuild{Dash: dash, BuiltLimit: 10}

	// Direction 1: a fully populated base keeps every base field byte-for-byte.
	base := &DashboardResponse{}
	fillEveryField(t, reflect.ValueOf(base).Elem())
	want := *base
	want.ImportedCards = map[string]database.ImportedProvenance{}
	for k, v := range base.ImportedCards {
		want.ImportedCards[k] = v
	}
	got := assembleCHDashboardResponse(base, sb, "day", 10, 3, nil)
	gv, wv := reflect.ValueOf(got).Elem(), reflect.ValueOf(&want).Elem()
	for i := 0; i < gv.NumField(); i++ {
		name := gv.Type().Field(i).Name
		if chResponseBaseFields[name] && !reflect.DeepEqual(gv.Field(i).Interface(), wv.Field(i).Interface()) {
			t.Errorf("base field %s changed by the ClickHouse assembly", name)
		}
	}

	// Direction 2: from an empty base, every non-base field is filled from the ClickHouse result.
	got = assembleCHDashboardResponse(&DashboardResponse{}, sb, "day", 10, 3, nil)
	gv = reflect.ValueOf(got).Elem()
	for i := 0; i < gv.NumField(); i++ {
		name := gv.Type().Field(i).Name
		if !chResponseBaseFields[name] && gv.Field(i).IsZero() {
			t.Errorf("card field %s is not filled from the ClickHouse result", name)
		}
	}
}

// The goal card's display_name comes from the Postgres goals table on every engine: ClickHouse
// holds no goals table, so its rows arrive with DisplayName nil.
func TestWithGoalDisplayNames(t *testing.T) {
	rows := []*database.GoalCountStat{
		{EventName: "signup_completed", Count: 5, Visitors: 4, Instrument: "measured"},
		{EventName: "unnamed_event", Count: 2, Visitors: 2, Instrument: "measured"},
	}
	names := map[string]string{"signup_completed": "Signed up", "not_in_range": "Other"}

	got := withGoalDisplayNames(rows, names)

	if len(got) != 2 {
		t.Fatalf("rows = %d, want 2", len(got))
	}
	if got[0].DisplayName == nil || *got[0].DisplayName != "Signed up" {
		t.Fatalf("configured goal name not applied: %+v", got[0].DisplayName)
	}
	if got[1].DisplayName != nil {
		t.Fatalf("an event with no configured goal must keep display_name null, got %q", *got[1].DisplayName)
	}
	if got[0].Count != 5 || got[0].Visitors != 4 || got[0].Instrument != "measured" {
		t.Fatalf("row values changed: %+v", got[0])
	}
	if rows[0].DisplayName != nil {
		t.Fatal("input rows were modified in place")
	}
	if withGoalDisplayNames(nil, names) != nil {
		t.Fatal("a nil goal slice must stay nil (JSON null, not [])")
	}
	if empty := withGoalDisplayNames([]*database.GoalCountStat{}, names); empty == nil || len(empty) != 0 {
		t.Fatal("an empty goal slice must stay empty and non-nil (JSON [])")
	}

	resp := assembleCHDashboardResponse(&DashboardResponse{}, &chdash.SharedBuild{Dash: &database.TodayDashboard{GoalCounts: rows}, BuiltLimit: 10}, "day", 10, 0, names)
	if resp.GoalCounts[0].DisplayName == nil || *resp.GoalCounts[0].DisplayName != "Signed up" {
		t.Fatalf("assembly did not apply goal display names: %+v", resp.GoalCounts[0])
	}
}

// TestCHAssembleRefusesAWeekMonthChartTheBuildDoesNotCarry (PUL-17): the dashboard's week or month
// chart is read from the shared build's long-range series (SeriesWeek/SeriesMonth), which only a
// per-day-state build of a range past the day grain's cap carries. A build without it — the raw
// build, which has no week or month card — is per-day state that could not answer
// (errSharedBuildOverRange: buildDashboardOnce's counted per-card path), never a dashboard served
// with an empty chart; with it, the response's daily_stats is exactly that series.
//
// MUTATION CHECK: removing the guard in chAssembleBuildResult serves the first build with a nil
// chart and no error.
func TestCHAssembleRefusesAWeekMonthChartTheBuildDoesNotCarry(t *testing.T) {
	snap := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	raw := &chdash.SharedBuild{Dash: &database.TodayDashboard{
		Stats:     &database.Stats{Pageviews: 3},
		SeriesDay: []*database.DailyStat{{Pageviews: 3}},
	}, SnapshotAt: snap, BuiltLimit: 250}
	for _, interval := range []string{"week", "month"} {
		resp, _, err := chAssembleBuildResult(&DashboardResponse{}, raw, interval, 10, 0, nil, nil, nil, nil)
		if !errors.Is(err, errSharedBuildOverRange) || resp != nil {
			t.Fatalf("%s from a build with no %s series: resp=%v err=%v, want errSharedBuildOverRange", interval, interval, resp, err)
		}
	}

	week := []*database.DailyStat{{Pageviews: 1}, {Pageviews: 2}}
	fromState := &chdash.SharedBuild{Dash: &database.TodayDashboard{
		Stats: &database.Stats{Pageviews: 3}, SeriesDay: []*database.DailyStat{{Pageviews: 3}}, SeriesWeek: week,
	}, SnapshotAt: snap, BuiltLimit: 250, FromDaystate: true}
	resp, gotSnap, err := chAssembleBuildResult(&DashboardResponse{}, fromState, "week", 10, 0, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("week from a build carrying it: %v", err)
	}
	if len(resp.DailyStats) != 2 || resp.DailyStats[1].Pageviews != 2 || !gotSnap.Equal(snap) {
		t.Fatalf("daily_stats = %+v (snapshot %s), want the build's SeriesWeek at its snapshot", resp.DailyStats, gotSnap)
	}
	if _, _, err := chAssembleBuildResult(&DashboardResponse{}, fromState, "month", 10, 0, nil, nil, nil, nil); !errors.Is(err, errSharedBuildOverRange) {
		t.Fatalf("month from a build carrying only weeks: err=%v, want errSharedBuildOverRange", err)
	}
}
