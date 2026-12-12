package api

import (
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestChEventNameSplit: a request splits only when it names event_name, and the pageview half is
// the same list with every event_name filter removed (database.StripEventNameFilter, the set the
// per-card Postgres path hands every pageview card).
func TestChEventNameSplit(t *testing.T) {
	country := database.DimensionFilter{Dimension: "country", Operator: "is", Values: []string{"FR"}}
	page := database.DimensionFilter{Dimension: "page", Operator: "is", Values: []string{"/docs"}}
	signup := database.DimensionFilter{Dimension: "event_name", Operator: "is", Values: []string{"signup"}}
	notDownload := database.DimensionFilter{Dimension: "event_name", Operator: "is_not", Values: []string{"download"}}

	cases := []struct {
		name      string
		filters   []database.DimensionFilter
		wantPV    []database.DimensionFilter
		wantSplit bool
	}{
		{"nil", nil, []database.DimensionFilter{}, false},
		{"no event_name", []database.DimensionFilter{country, page}, []database.DimensionFilter{country, page}, false},
		{"event_name only", []database.DimensionFilter{signup}, []database.DimensionFilter{}, true},
		{"mixed", []database.DimensionFilter{country, signup, page}, []database.DimensionFilter{country, page}, true},
		{"two event_name filters", []database.DimensionFilter{signup, country, notDownload}, []database.DimensionFilter{country}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := append([]database.DimensionFilter(nil), tc.filters...)
			pv, split := chEventNameSplit(tc.filters)
			if split != tc.wantSplit {
				t.Fatalf("split = %v, want %v", split, tc.wantSplit)
			}
			if !reflect.DeepEqual(pv, tc.wantPV) {
				t.Fatalf("pageview filters = %+v, want %+v", pv, tc.wantPV)
			}
			if !reflect.DeepEqual(tc.filters, before) {
				t.Fatalf("the request's filters were modified: %+v, was %+v", tc.filters, before)
			}
		})
	}
}

// TestMergeEventNameBuildsTakesOnlyGoalsAndCampaignsFromTheFullBuild: the merge hands back the
// pageview build with the two cards the Postgres path reads under the event_name predicate swapped
// in from the full build, copies rather than mutates (both inputs are shared, read concurrently),
// and is only as fresh and as long as its weaker half.
func TestMergeEventNameBuildsTakesOnlyGoalsAndCampaignsFromTheFullBuild(t *testing.T) {
	older := time.Date(2025, 11, 5, 12, 0, 0, 0, time.UTC)
	newer := older.Add(90 * time.Second)

	pvDash := &database.TodayDashboard{
		Stats:      &database.Stats{Pageviews: 8},
		TopPages:   []*database.TopPage{{Path: "/docs"}},
		Campaigns:  []*database.CampaignStat{{Source: "from-pageview-half"}},
		GoalCounts: []*database.GoalCountStat{{EventName: "from-pageview-half"}},
		SeriesDay:  []*database.DailyStat{{Pageviews: 8}},
	}
	evDash := &database.TodayDashboard{
		Stats:      &database.Stats{Pageviews: 0},
		TopPages:   []*database.TopPage{},
		Campaigns:  []*database.CampaignStat{{Source: "from-full-half"}},
		GoalCounts: []*database.GoalCountStat{{EventName: "from-full-half"}},
		SeriesDay:  []*database.DailyStat{},
	}
	pv := &chdash.SharedBuild{Dash: pvDash, SnapshotAt: newer, BuiltLimit: 250}
	ev := &chdash.SharedBuild{Dash: evDash, SnapshotAt: older, BuiltLimit: 100}

	// Snapshots of both inputs, taken before the merge, to compare after it.
	pvCopy, evCopy := *pvDash, *evDash

	got := mergeEventNameBuilds(pv, ev)

	if got.Dash == pvDash || got.Dash == evDash {
		t.Fatal("the merged build reuses an input's Dash: it must own a copy")
	}
	if !reflect.DeepEqual(*pvDash, pvCopy) || !reflect.DeepEqual(*evDash, evCopy) {
		t.Fatal("an input build was modified by the merge")
	}
	if pvDash.Campaigns[0].Source != "from-pageview-half" || pvDash.GoalCounts[0].EventName != "from-pageview-half" {
		t.Fatal("the pageview build's goal and campaign rows were replaced in place")
	}
	if got.Dash.Stats != pvDash.Stats || got.Dash.TopPages[0].Path != "/docs" || len(got.Dash.SeriesDay) != 1 {
		t.Fatalf("a pageview card did not come from the stripped build: %+v", got.Dash)
	}
	if got.Dash.Campaigns[0].Source != "from-full-half" {
		t.Fatalf("campaigns came from %q, want the full build", got.Dash.Campaigns[0].Source)
	}
	if got.Dash.GoalCounts[0].EventName != "from-full-half" {
		t.Fatalf("goal counts came from %q, want the full build", got.Dash.GoalCounts[0].EventName)
	}
	if !got.SnapshotAt.Equal(older) {
		t.Fatalf("SnapshotAt = %v, want the older %v", got.SnapshotAt, older)
	}
	if got.BuiltLimit != 100 {
		t.Fatalf("BuiltLimit = %d, want the smaller 100", got.BuiltLimit)
	}
	if got.FromDaystate {
		t.Fatal("FromDaystate is set on a merge of two raw builds")
	}

	// The same inputs the other way round: the older instant and the smaller limit still win.
	pv.SnapshotAt, ev.SnapshotAt = older, newer
	pv.BuiltLimit, ev.BuiltLimit = 100, 250
	got = mergeEventNameBuilds(pv, ev)
	if !got.SnapshotAt.Equal(older) || got.BuiltLimit != 100 {
		t.Fatalf("swapped: SnapshotAt %v, BuiltLimit %d, want %v and 100", got.SnapshotAt, got.BuiltLimit, older)
	}
}
