package api

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-282 Track A7 — chCampaignsEligible's own baseline-guard unit tests.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// Mirrors TestChListsEligibleRejectsOffEngine (dashboard_engine_shared_build_test.go) exactly:
// every guard asserted here must reject BEFORE touching db at all (a nil *database.Client would
// panic on the very first real call otherwise), so passing nil doubles as the proof.

// TestChCampaignsEligibleRejectsOffEngine pins chCampaignsEligible's own first two guards (cfg.Mode
// and cfg.Client) the same way chListsEligible's identical guards are pinned.
func TestChCampaignsEligibleRejectsOffEngine(t *testing.T) {
	site := &database.Site{ID: "11111111-1111-1111-1111-111111111111"}
	start, end := time.Now().Add(-time.Hour), time.Now()

	t.Run("mode postgres", func(t *testing.T) {
		cfg := DashboardEngineConfig{Mode: "postgres"}
		if chCampaignsEligible(context.Background(), cfg, nil, site, site.ID, start, end, database.PageFilters{}, 10) {
			t.Fatal("Mode=postgres must never be eligible")
		}
	})
	t.Run("mode unset", func(t *testing.T) {
		cfg := DashboardEngineConfig{}
		if chCampaignsEligible(context.Background(), cfg, nil, site, site.ID, start, end, database.PageFilters{}, 10) {
			t.Fatal("the zero-value config must never be eligible")
		}
	})
	t.Run("mode clickhouse but no client", func(t *testing.T) {
		cfg := DashboardEngineConfig{Mode: "clickhouse", Client: nil}
		if chCampaignsEligible(context.Background(), cfg, nil, site, site.ID, start, end, database.PageFilters{}, 10) {
			t.Fatal("Mode=clickhouse with a nil Client must never be eligible")
		}
	})
}

// TestChCampaignsSurfaceCtxLeavesIneligibleRequestsUntagged proves chCampaignsSurfaceCtx returns
// ctx UNCHANGED (no surface tag) for an ineligible request — analytics.SurfaceFrom must report
// ok=false, the same "invisible to the router by construction" contract chListSurfaceCtx's own doc
// comment states, so routeRead falls straight through to the Postgres leaf with no metric and no
// resolver call at all.
func TestChCampaignsSurfaceCtxLeavesIneligibleRequestsUntagged(t *testing.T) {
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "postgres"})
	defer SetDashboardEngineConfig(DashboardEngineConfig{})

	site := &database.Site{ID: "22222222-2222-2222-2222-222222222222"}
	start, end := time.Now().Add(-time.Hour), time.Now()
	ctx := chCampaignsSurfaceCtx(context.Background(), nil, site, site.ID, start, end, database.PageFilters{}, 10)
	if _, ok := analytics.SurfaceFrom(ctx); ok {
		t.Fatal("an ineligible campaigns request must not be tagged with a surface")
	}
}

// TestChCampaignsGateAdmitsWhatTheListsAdmit (16-11-2026): Campaigns reads a card of the same
// shared build as the A6 lists, so its gate admits exactly what chListsGate admits, ranges over
// DASHBOARD_CH_MAX_RANGE included. Before this, its copied gate kept the bare range check, every
// campaigns read longer than 31 days reached the retired Postgres leaf, and the Campaigns view
// answered 500 on This year and All time. The site never imported (ImportThrough nil), so
// LoadImportScope issues no query and a nil db is enough; sharedDaystateHarness stands in for a
// reachable per-day state.
//
// Mutation: give chCampaignsGate back the bare chDashboardRangeEligible check it had and "forty
// whole days" and "forty days, filtered" fail with campaigns false beside lists true.
func TestChCampaignsGateAdmitsWhatTheListsAdmit(t *testing.T) {
	const siteID = "00000000-0000-0000-0000-00000000ca16"
	forty := fortyClosedDays(t, siteID)
	seven := sevenClosedDays(t, siteID)
	site := &database.Site{ID: siteID, Timezone: forty.Loc.String()}
	country := []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}
	goal := []database.DimensionFilter{{Dimension: "event_name", Operator: "is", Values: []string{"signup"}}}
	prevBudget := dashboardCHFilteredMaxScanRows.Load()
	t.Cleanup(func() { SetDashboardCHFilteredMaxScanRows(prevBudget) })

	for _, tc := range []struct {
		name       string
		daystate   string
		budget     int64
		start, end time.Time
		filters    []database.DimensionFilter
		limit      int
		want       bool
	}{
		{name: "forty whole days", daystate: "on", start: forty.StartDate, end: forty.EndDate, limit: 10, want: true},
		{name: "seven days", daystate: "on", start: seven.StartDate, end: seven.EndDate, limit: 10, want: true},
		{name: "forty days, day-state off", daystate: "off", start: forty.StartDate, end: forty.EndDate, limit: 10, want: false},
		{name: "forty days, filtered", daystate: "on", budget: 1_000_000, start: forty.StartDate, end: forty.EndDate, filters: country, limit: 10, want: true},
		{name: "forty days, filtered, no scan budget", daystate: "on", start: forty.StartDate, end: forty.EndDate, filters: country, limit: 10, want: false},
		{name: "forty days, a goal filter", daystate: "on", budget: 1_000_000, start: forty.StartDate, end: forty.EndDate, filters: goal, limit: 10, want: false},
		{name: "forty whole days, over the row ceiling", daystate: "on", start: forty.StartDate, end: forty.EndDate, limit: 1001, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sharedDaystateHarness(t, tc.daystate, func() (*database.TodayDashboard, error) { return &database.TodayDashboard{}, nil })
			SetDashboardCHFilteredMaxScanRows(tc.budget)
			cfg := DashboardEngineConfig{Mode: "clickhouse", Client: newUnreachableCHClient(t)}
			lists := chListsEligible(context.Background(), cfg, nil, site, siteID, tc.start, tc.end, database.PageFilters{Dimensions: tc.filters}, tc.limit)
			campaigns := chCampaignsEligible(context.Background(), cfg, nil, site, siteID, tc.start, tc.end, database.PageFilters{Dimensions: tc.filters}, tc.limit)
			if lists != tc.want || campaigns != tc.want {
				t.Fatalf("lists = %v, campaigns = %v, want both %v", lists, campaigns, tc.want)
			}
		})
	}
}

// TestChListTruncatePreservesNilness is chdash.truncate's identical fix (PULSE-282 Track A7/A10),
// pinned for chListTruncate specifically: chCampaignsArm (built via chListArm, this file's own
// reuse of the A6 arm for Campaigns) and every one of the 13 A6 full-list routes read a dashboard
// card's field STRAIGHT from *database.TodayDashboard (extract(sb.Dash) in chListArm), which is
// nil on a dashboard build with zero rows for that card — a non-nil `[]T{}` here would be the same
// wire-visible `[]` vs `null` divergence TestSharedBuildAccessorsPreserveNilness pins one package
// over.
func TestChListTruncatePreservesNilness(t *testing.T) {
	var nilRows []*database.CampaignStat
	if got := chListTruncate(nilRows, 10); got != nil {
		t.Errorf("chListTruncate(nil, 10) = %#v, want nil", got)
	}
	if got := chListTruncate(nilRows, 0); got != nil {
		t.Errorf("chListTruncate(nil, 0) = %#v, want nil", got)
	}

	nonNil := []*database.CampaignStat{{Source: "ads"}}
	if got := chListTruncate(nonNil, 0); got == nil {
		t.Error("chListTruncate(non-nil, 0) must stay non-nil (only a nil INPUT propagates nil)")
	}
}
