package aggregator

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// PUL-97: a funnel created or edited after its site's days were stored used to mark every stored day dirty, and a
// dirty day recomputes every funnel of the site: one new funnel cost (funnels x days) day reads. The rollup writer
// now finds those days itself (buildDueList's source (c), the definition tier) and rewrites each for the changed
// funnels alone. These tests pin the tier's rules without a database; the query and the end-to-end write are
// pinned against Postgres in rollup_writer_internal_test.go and internal/database's funnel_definition_recompute_test.go.

// TestDefinitionTierItemsSkipsTheWindowAndTheDueAndRanksNewestFirst: a stale day inside the site's own 3-day window
// (its rows change with every event, and source (a) rewrites every funnel there) or already due is left out, the
// window is each site's own, every item carries the day's stamp as its scope, and each site's days rank newest first.
// At 05:00 UTC it is the 23rd in Auckland (18:00) and the 22nd in Los Angeles (21:00), so a window taken in UTC
// would let Auckland's 21st and Los Angeles's 20th through: both start before UTC's window does.
//
// Mutations: drop the window check (site A's 21st to 23rd appear), compute the window in UTC (B's 21st and C's 20th
// appear), drop the seen check (A's 18th appears), rank oldest first (A's ranks reverse), or leave the scope unset:
// each fails.
func TestDefinitionTierItemsSkipsTheWindowAndTheDueAndRanksNewestFirst(t *testing.T) {
	now := time.Date(2026, 11, 23, 5, 0, 0, 0, time.UTC)
	stampA := time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC)
	stampB := time.Date(2026, 11, 2, 4, 0, 0, 0, time.UTC)
	stampC := time.Date(2026, 11, 3, 5, 0, 0, 0, time.UTC)
	rows := []funnelStaleRow{
		{siteID: "A", date: "2026-11-23", computedAt: stampA}, // A's today: window
		{siteID: "A", date: "2026-11-22", computedAt: stampA}, // window
		{siteID: "A", date: "2026-11-21", computedAt: stampA}, // window
		{siteID: "A", date: "2026-11-10", computedAt: stampA},
		{siteID: "A", date: "2026-11-20", computedAt: stampA},
		{siteID: "A", date: "2026-11-18", computedAt: stampA}, // already due (seen)
		{siteID: "A", date: "2026-11-19", computedAt: stampA},
		{siteID: "B", date: "2026-11-21", computedAt: stampB}, // Auckland's window is the 21st to the 23rd
		{siteID: "B", date: "2026-11-20", computedAt: stampB},
		{siteID: "C", date: "2026-11-20", computedAt: stampC}, // Los Angeles's window is the 20th to the 22nd
		{siteID: "C", date: "2026-11-19", computedAt: stampC},
	}
	seen := map[siteDateKindKey]bool{{"A", "2026-11-18", RollupKindFunnels}: true}
	tz := map[string]string{"A": "UTC", "B": "Pacific/Auckland", "C": "America/Los_Angeles"}

	items := definitionTierItems(rows, seen, tz, now)

	type want struct {
		date  string
		rank  int
		scope time.Time
	}
	wants := map[string][]want{
		"A": {{"2026-11-20", 0, stampA}, {"2026-11-19", 1, stampA}, {"2026-11-10", 2, stampA}},
		"B": {{"2026-11-20", 0, stampB}},
		"C": {{"2026-11-19", 0, stampC}},
	}
	got := map[string][]rollupDueItem{}
	for _, it := range items {
		got[it.siteID] = append(got[it.siteID], it)
	}
	for site, ws := range wants {
		if len(got[site]) != len(ws) {
			t.Fatalf("site %s: %d items %+v, want %d (%+v)", site, len(got[site]), got[site], len(ws), ws)
		}
		loc := siteLocation(site, tz)
		for i, w := range ws {
			it := got[site][i]
			if it.date != w.date || it.rrRank != w.rank {
				t.Errorf("site %s item %d: %s rank %d, want %s rank %d", site, i, it.date, it.rrRank, w.date, w.rank)
			}
			if !it.funnelsChangedAfter.Equal(w.scope) {
				t.Errorf("site %s %s: scope %v, want the day's stamp %v", site, it.date, it.funnelsChangedAfter, w.scope)
			}
			if it.kind != RollupKindFunnels || it.tier != rollupTierDefinition || it.dayKind != DayKindDefinition {
				t.Errorf("site %s %s: kind %s tier %d day kind %s, want funnels, the definition tier, %s", site, it.date, it.kind, it.tier, it.dayKind, DayKindDefinition)
			}
			wantStart, _ := time.ParseInLocation("2006-01-02", w.date, loc)
			if !it.startDate.Equal(wantStart) || !it.endDate.Equal(wantStart.AddDate(0, 0, 1)) {
				t.Errorf("site %s %s: [%v, %v), want the site-local day [%v, %v)", site, it.date, it.startDate, it.endDate, wantStart, wantStart.AddDate(0, 0, 1))
			}
			if !seen[siteDateKindKey{site, w.date, RollupKindFunnels}] {
				t.Errorf("site %s %s: not marked seen", site, w.date)
			}
		}
	}
}

// TestSortRollupDueItemsPutsTheDefinitionTierLastRoundRobin: the definition tier sorts after every other tier, and
// within it every site's rank-0 day goes before any site's rank-1 day, so one site's long history cannot hold the
// writer's slots while another site's new funnel waits.
//
// Mutation: leave the definition tier out of the round-robin rule (within alone decides: A's rank-1 day, the newest,
// sorts first) and this fails.
func TestSortRollupDueItemsPutsTheDefinitionTierLastRoundRobin(t *testing.T) {
	items := []rollupDueItem{
		{siteID: "def-A", date: "d9", tier: rollupTierDefinition, within: -900, rrRank: 1},
		{siteID: "def-B", date: "d1", tier: rollupTierDefinition, within: -100, rrRank: 0},
		{siteID: "closed", tier: rollupTierClosed},
		{siteID: "def-A", date: "d8", tier: rollupTierDefinition, within: -800, rrRank: 0},
		{siteID: "dirty", tier: rollupTierDirty},
	}
	sortRollupDueItems(items)
	want := []string{"dirty/", "closed/", "def-A/d8", "def-B/d1", "def-A/d9"}
	for i, w := range want {
		if got := items[i].siteID + "/" + items[i].date; got != w {
			t.Fatalf("position %d: %s, want %s (order %+v)", i, got, w, items)
		}
	}
}

// TestFunnelRewriteScope: no scope recomputes every funnel; a scope recomputes a funnel only if its steps changed
// after the day's stamp (the instant its stored rows were computed at), not at it.
//
// Mutation: compare with !Before (at counts as changed) or invert it, and this fails.
func TestFunnelRewriteScope(t *testing.T) {
	stamp := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	if _, scoped := funnelRewriteScope(context.Background()); scoped {
		t.Fatal("a context with no scope reads as scoped")
	}
	since, scoped := funnelRewriteScope(withFunnelRewriteScope(context.Background(), stamp))
	if !scoped || !since.Equal(stamp) {
		t.Fatalf("scope = %v, %v; want %v, true", since, scoped, stamp)
	}
	for _, tc := range []struct {
		name    string
		changed time.Time
		want    bool
	}{
		{"changed after the stamp", stamp.Add(time.Second), true},
		{"changed at the stamp", stamp, false},
		{"changed before the stamp", stamp.Add(-time.Hour), false},
	} {
		if got := funnelInRewriteScope(&database.Funnel{DefinitionChangedAt: tc.changed}, stamp); got != tc.want {
			t.Errorf("%s: in scope = %v, want %v", tc.name, got, tc.want)
		}
	}
}
