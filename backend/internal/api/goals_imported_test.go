package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
)

// * The goals card's imported history through the cache (PULSE-120 M12-f): the native split
// * survives the dashboard cache's JSON trip, and a pre-M12 entry reads as measured rows. (The
// * share floor's classification and merged-row tests went with the floor on 21-10-2026, D8.)

// The dashboard cache stores the bundle as JSON, where NativeVisitors (never serialised) does not
// survive: the cache carries it beside the rows, so a cache HIT returns the same rows as a miss. (Only
// the share floor read NativeVisitors; it stays, unread, until the floor-plumbing cleanup.) And an
// entry written before M12 (no instrument, no native_count) reads as the Pulse-measured rows it was,
// not as "0 measured" rows the Outbound card would divide by.
//
// MUTATION CHECK: drop GoalNativeVisitors from cachedFromResponse and the native visitors read 0.
func TestDashboardCacheCarriesTheGoalsNativeSplit(t *testing.T) {
	resp := &DashboardResponse{GoalCounts: []*database.GoalCountStat{
		{EventName: "signup", Count: 60, Visitors: 42, NativeCount: 3, NativeVisitors: 2, Instrument: database.InstrumentMixed},
		{EventName: "native", Count: 7, Visitors: 6, NativeCount: 7, NativeVisitors: 6, Instrument: database.InstrumentMeasured},
	}}
	raw, err := json.Marshal(cachedFromResponse(resp))
	if err != nil {
		t.Fatal(err)
	}
	var hit cache.DashboardCachedData
	if err := json.Unmarshal(raw, &hit); err != nil {
		t.Fatal(err)
	}
	got := responseFromCached(&database.Site{ID: "s"}, &hit)
	if got.GoalCounts[0].NativeVisitors != 2 || got.GoalCounts[1].NativeVisitors != 6 {
		t.Fatalf("native visitors after the cache = %d, %d", got.GoalCounts[0].NativeVisitors, got.GoalCounts[1].NativeVisitors)
	}

	// * A pre-M12 entry: the rows had no instrument and no native_count.
	legacy := `{"goal_counts":[{"event_name":"outbound_link","count":12,"visitors":9}]}`
	var old cache.DashboardCachedData
	if err := json.Unmarshal([]byte(legacy), &old); err != nil {
		t.Fatal(err)
	}
	g := responseFromCached(&database.Site{ID: "s"}, &old).GoalCounts[0]
	if g.Instrument != database.InstrumentMeasured || g.NativeCount != 12 || g.NativeVisitors != 9 {
		t.Fatalf("a pre-M12 cache entry = %+v, want measured with native_count = count", g)
	}
}

// §3.12m12b.6: both new fields are ALWAYS serialised — an imported row's instrument and a zero
// native_count are information, never omitted.
func TestGoalCountStatAlwaysSerialisesItsProvenance(t *testing.T) {
	b, err := json.Marshal(database.GoalCountStat{EventName: "signup"})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"instrument":`, `"native_count":0`} {
		if !strings.Contains(string(b), key) {
			t.Errorf("%s is missing from %s", key, b)
		}
	}
	if strings.Contains(string(b), "native_visitors") || strings.Contains(string(b), "Sources") {
		t.Errorf("an internal field is serialised: %s", b)
	}
}
