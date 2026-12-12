package api

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-291 part C (pulse-backend#1005 finding 3) — chListLimitEligible, shared by chListsEligible
// (A6) and chCampaignsEligible (A7): a lists/campaigns request above LimitMaxPages (chdash.SharedBuildListLimit before PUL-17)
// (250) is ineligible for ClickHouse, served by Postgres, whether or not cfg.SharedBuilds is
// configured.
// ══════════════════════════════════════════════════════════════════════════════════════════════

// TestChListLimitEligibleBoundary is the mutation-sensitive pin on chListLimitEligible itself —
// chGoalsLimitEligible's identical boundary-test shape (chread_goals_test.go), applied to the
// lists/campaigns ceiling: LimitMaxPages (1,000) since PUL-17, where it was
// chdash.SharedBuildListLimit (250) — a list over 250 rows went to Postgres.
func TestChListLimitEligibleBoundary(t *testing.T) {
	if LimitMaxPages != 1000 {
		t.Fatalf("LimitMaxPages = %d, want 1000", LimitMaxPages)
	}
	cases := []struct {
		limit int
		want  bool
	}{
		{0, true},
		{1, true},
		{10, true}, // every full-list route's own default
		{249, true},
		{250, true},  // the shared build's floor
		{251, true},  // above the floor: GetOrBuild builds at the requested size (PUL-17)
		{1000, true}, // exactly the ceiling (ParseLimit's maximum)
		{1001, false},
	}
	for _, tc := range cases {
		if got := chListLimitEligible(tc.limit); got != tc.want {
			t.Errorf("chListLimitEligible(%d) = %v, want %v", tc.limit, got, tc.want)
		}
	}
}

// TestChListsEligibleRejectsLimitAboveCeiling extends TestChListsEligibleRejectsOffEngine
// (dashboard_engine_shared_build_test.go) with the new limit guard specifically: it must reject
// BEFORE touching db, exactly like the mode/client guards it sits beside, even when cfg.Mode is
// "clickhouse" (so an off-engine guard could not be the one silently doing the rejecting instead).
func TestChListsEligibleRejectsLimitAboveCeiling(t *testing.T) {
	site := &database.Site{ID: "55555555-5555-5555-5555-555555555555"}
	start, end := time.Now().Add(-time.Hour), time.Now()
	cfg := DashboardEngineConfig{Mode: "clickhouse"}
	// cfg.Client is nil, so this would ALSO fail the very next guard — but with limit above the
	// ceiling the function must never reach db.LoadImportScope (a nil db would panic there), which
	// a passing test proves it did not.
	if chListsEligible(context.Background(), cfg, nil, site, site.ID, start, end, database.PageFilters{}, 1001) {
		t.Fatal("a lists request for 1,001 rows must never be eligible")
	}
}

// TestChCampaignsEligibleRejectsLimitAboveCeiling is the identical case for campaigns.
func TestChCampaignsEligibleRejectsLimitAboveCeiling(t *testing.T) {
	site := &database.Site{ID: "66666666-6666-6666-6666-666666666666"}
	start, end := time.Now().Add(-time.Hour), time.Now()
	cfg := DashboardEngineConfig{Mode: "clickhouse"}
	if chCampaignsEligible(context.Background(), cfg, nil, site, site.ID, start, end, database.PageFilters{}, 1001) {
		t.Fatal("a campaigns request for 1,001 rows must never be eligible")
	}
}

// TestChListSurfaceCtxLeavesLimitAboveCeilingUntagged proves the limit guard actually reaches the
// ctx-tagging seam routeRead dispatches on: a request over the ceiling must come back untagged
// (analytics.SurfaceFrom reports ok=false), the same "invisible to the router by construction"
// contract chListSurfaceCtx's own doc comment states — so database.RouteRead runs the Postgres
// leaf, in BOTH "on" and "shadow" mode, exactly as it would for any other ineligible request.
func TestChListSurfaceCtxLeavesLimitAboveCeilingUntagged(t *testing.T) {
	site := &database.Site{ID: "77777777-7777-7777-7777-777777777777"}
	start, end := time.Now().Add(-time.Hour), time.Now()

	ctx := chListSurfaceCtx(context.Background(), nil, site, site.ID, start, end, database.PageFilters{}, 1001)
	if _, ok := analytics.SurfaceFrom(ctx); ok {
		t.Fatal("a lists request for 1,001 rows must not be tagged with a surface")
	}
	if s, ok := analytics.IneligibleFrom(ctx); !ok || s != CHListsSurface {
		t.Fatalf("a lists request over the ceiling must carry the ineligible mark, got %q (%v)", s, ok)
	}
}

// TestChCampaignsSurfaceCtxLeavesLimitAboveCeilingUntagged is the identical case for campaigns.
func TestChCampaignsSurfaceCtxLeavesLimitAboveCeilingUntagged(t *testing.T) {
	site := &database.Site{ID: "88888888-8888-8888-8888-888888888888"}
	start, end := time.Now().Add(-time.Hour), time.Now()

	ctx := chCampaignsSurfaceCtx(context.Background(), nil, site, site.ID, start, end, database.PageFilters{}, 1001)
	if _, ok := analytics.SurfaceFrom(ctx); ok {
		t.Fatal("a campaigns request for 1,001 rows must not be tagged with a surface")
	}
}
