package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// A site keeps its team's plan's retention (ruling R26, 06-11-2026), resolved with the row:
// whatever sites.data_retention_months holds, the site loaders, the purge's site list, the rollup
// freeze and the import scope all answer the plan's months. DB-backed; selected by
// ci/selectors/test/integration/internal/database/site-retention-plan.txt.
//
// MUTATION CHECK: read the stored column in siteColumns (or in ListSitesWithRetention, or in
// RollupsFrozenBefore) and the 1 stored below comes back instead of the plan's months.
func TestSiteRetentionIsTheTeamsPlans(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	// * A stored value no plan gives, which would cut deepest: nothing may read it.
	if _, err := db.DB().Exec(`UPDATE sites SET data_retention_months = 1 WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	gone := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, gone.ID); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		plan string // "" = no billing row
		want int
	}{
		{"", 6},
		{"free", 6},
		{"solo", 12},
		{"business", 24},
		{"price_legacy_pro", 24}, // * an id this codebase does not know keeps the longest, never the free tier's
	} {
		if tc.plan != "" {
			dbtesting.SetOrgPlan(t, db, org, tc.plan)
		}
		got, err := db.GetSiteByID(ctx, site.ID)
		if err != nil || got == nil {
			t.Fatalf("plan %q: GetSiteByID: %v", tc.plan, err)
		}
		if got.DataRetentionMonths != tc.want {
			t.Errorf("plan %q: GetSiteByID retention %d, want %d", tc.plan, got.DataRetentionMonths, tc.want)
		}
		scope, err := db.LoadImportScope(ctx, got)
		if err != nil {
			t.Fatalf("plan %q: LoadImportScope: %v", tc.plan, err)
		}
		if scope.RetentionMonths != tc.want {
			t.Errorf("plan %q: import scope retention %d, want %d", tc.plan, scope.RetentionMonths, tc.want)
		}

		listed, err := db.ListSitesWithRetention(ctx)
		if err != nil {
			t.Fatalf("plan %q: ListSitesWithRetention: %v", tc.plan, err)
		}
		found := false
		for _, s := range listed {
			switch s.ID {
			case gone.ID:
				t.Errorf("plan %q: the soft-deleted site is in the purge's list", tc.plan)
			case site.ID:
				found = true
				if s.DataRetentionMonths != tc.want {
					t.Errorf("plan %q: the purge's list says %d months, want %d", tc.plan, s.DataRetentionMonths, tc.want)
				}
			}
		}
		if !found {
			t.Errorf("plan %q: the site is missing from the purge's list", tc.plan)
		}

		now := time.Now()
		frozen, err := database.RollupsFrozenBefore(ctx, db.DB(), site.ID, now)
		if err != nil {
			t.Fatalf("plan %q: RollupsFrozenBefore: %v", tc.plan, err)
		}
		if want := database.EventsRetentionCutoff(tc.want, now); !frozen.Equal(want) {
			t.Errorf("plan %q: rollups frozen before %v, want the plan's cutoff %v", tc.plan, frozen, want)
		}
	}

	// * A site with no team has no plan: the free tier.
	orphan := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET organization_id = NULL, data_retention_months = 0 WHERE id = $1`, orphan.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := db.GetSiteByID(ctx, orphan.ID); err != nil || got == nil || got.DataRetentionMonths != 6 {
		t.Errorf("a site with no team: %+v, %v; want the free tier's 6 months", got, err)
	}
}

// SyncSiteRetentionMirror brings sites.data_retention_months to every site's plan retention, for the
// readers outside the server that read the column (pulse-daystate, the retention sweeps), touches only
// the rows that differ, and moves a site when its team's plan changes. DB-backed; selected by
// ci/selectors/test/integration/internal/database/site-retention-plan.txt.
func TestSyncSiteRetentionMirrorWritesThePlansMonths(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	business := dbtesting.SeedOrg(t, db)
	dbtesting.SetOrgPlan(t, db, business, "business")
	free := dbtesting.SeedOrg(t, db)
	a := dbtesting.SeedSite(t, db, business) // * stored: the column's default, 6
	b := dbtesting.SeedSite(t, db, free)
	if _, err := db.DB().Exec(`UPDATE sites SET data_retention_months = 0 WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	stored := func(id string) int {
		t.Helper()
		var n int
		if err := db.DB().QueryRow(`SELECT data_retention_months FROM sites WHERE id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if _, err := db.SyncSiteRetentionMirror(ctx); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := stored(a.ID); got != 24 {
		t.Errorf("the business site's column = %d, want 24", got)
	}
	if got := stored(b.ID); got != 6 {
		t.Errorf("the free site's column = %d, want 6 (it kept everything before)", got)
	}
	if n, err := db.SyncSiteRetentionMirror(ctx); err != nil || n != 0 {
		t.Errorf("a second sync changed %d rows (%v), want 0", n, err)
	}

	dbtesting.SetOrgPlan(t, db, free, "solo")
	if n, err := db.SyncSiteRetentionMirror(ctx); err != nil || n != 1 {
		t.Errorf("the sync after a plan change changed %d rows (%v), want 1", n, err)
	}
	if got := stored(b.ID); got != 12 {
		t.Errorf("after the team moved to solo the column = %d, want 12", got)
	}
}
