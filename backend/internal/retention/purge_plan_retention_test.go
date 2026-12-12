package retention

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/plans"
)

// TestRetentionPurgeCutsEachSiteAtItsPlansRetention: the purge's cutoff for a site is now minus its
// team's plan's retention (ruling R26, 06-11-2026), whatever sites.data_retention_months says.
// Every site's column holds 1 month here, the deepest cut a stored value ever asked for; the purge
// must record (and so delete before) the plan's cutoff instead. A team with no billing row, and a site
// with no team, keep the free tier's 6 months; a plan id the code does not know keeps the longest
// retention, never the free tier's. The soft-deleted site is not listed, as before. The cutoff is the
// one the purge records before it deletes (migration 217), read back per site. DB-backed; selected by
// ci/selectors/test/integration/internal/retention/plan-retention.txt.
//
// MUTATION CHECK: read data_retention_months in ListSitesWithRetention and every site records the
// 1-month cutoff; resolve an unknown plan as the free tier and the "unknown plan" site records 6.
func TestRetentionPurgeCutsEachSiteAtItsPlansRetention(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	type plan struct {
		name   string
		planID string // "" = no billing row
		noTeam bool
		want   int
	}
	cases := []plan{
		{"business", "business", false, 24},
		{"solo", "solo", false, 12},
		{"free", "free", false, 6},
		{"no billing row", "", false, 6},
		{"no team", "", true, 6},
		{"unknown plan", "price_legacy_pro", false, 24},
	}
	bySite := map[string]plan{}
	for _, tc := range cases {
		org := dbtesting.SeedOrg(t, db)
		if tc.planID != "" {
			dbtesting.SetOrgPlan(t, db, org, tc.planID)
		}
		site := dbtesting.SeedSite(t, db, org)
		q := `UPDATE sites SET data_retention_months = 1 WHERE id = $1`
		if tc.noTeam {
			q = `UPDATE sites SET data_retention_months = 1, organization_id = NULL WHERE id = $1`
		}
		if _, err := db.DB().Exec(q, site.ID); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM site_retention_state WHERE site_id = $1`, site.ID) })
		bySite[site.ID] = tc
	}
	gone := dbtesting.SeedSite(t, db, dbtesting.SeedOrg(t, db))
	if _, err := db.DB().Exec(`UPDATE sites SET deleted_at = now(), data_retention_months = 1 WHERE id = $1`, gone.ID); err != nil {
		t.Fatal(err)
	}

	listed, err := db.ListSitesWithRetention(ctx)
	if err != nil {
		t.Fatalf("ListSitesWithRetention: %v", err)
	}
	// * Only this test's sites are purged: other packages' fixtures share the database.
	var ours []*database.SiteRetentionInfo
	for _, s := range listed {
		if s.ID == gone.ID {
			t.Errorf("the soft-deleted site is listed for the purge")
		}
		tc, ok := bySite[s.ID]
		if !ok {
			continue
		}
		if s.DataRetentionMonths != tc.want {
			t.Errorf("%s: listed with %d months, want the plan's %d", tc.name, s.DataRetentionMonths, tc.want)
		}
		ours = append(ours, s)
	}
	if len(ours) != len(cases) {
		t.Fatalf("listed %d of this test's %d sites", len(ours), len(cases))
	}

	before := time.Now()
	NewPurger(db, time.Hour, nil).purgeSitesParallel(ctx, ours)
	after := time.Now()

	for id, tc := range bySite {
		var at time.Time
		if err := db.DB().QueryRow(`SELECT events_purged_before FROM site_retention_state WHERE site_id = $1`, id).Scan(&at); err != nil {
			t.Errorf("%s: no recorded cutoff: %v", tc.name, err)
			continue
		}
		lo, hi := database.EventsRetentionCutoff(tc.want, before), database.EventsRetentionCutoff(tc.want, after)
		if at.Before(lo.Add(-time.Second)) || at.After(hi.Add(time.Second)) {
			t.Errorf("%s: the purge cut at %v, want now minus the plan's %d months (between %v and %v)", tc.name, at, tc.want, lo, hi)
		}
	}
}

// TestPurgeCutoffIsNowMinusThePlansRetention pins the arithmetic the purge applies to a plan's
// retention (database.EventsRetentionCutoff, purgeSitesParallel): exactly months*730 hours before the
// run's clock, the purge's original arithmetic, so the boundary of data already purged does not move.
// No database: the DB-backed TestRetentionPurgeCutsEachSiteAtItsPlansRetention proves the purge reads
// the plan, this one what it computes from it.
func TestPurgeCutoffIsNowMinusThePlansRetention(t *testing.T) {
	now := time.Date(2026, 11, 6, 21, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		plan  string
		hours int
	}{
		{"business", 24 * 730},
		{"team", 24 * 730},
		{"pioneer", 24 * 730},
		{"opensource", 24 * 730},
		{"startups", 24 * 730},
		{"solo", 12 * 730},
		{"free", 6 * 730},
		{"", 6 * 730},
		{"price_legacy_pro", 24 * 730},
	} {
		got := database.EventsRetentionCutoff(plans.SiteRetentionMonths(tc.plan), now)
		if want := now.Add(-time.Duration(tc.hours) * time.Hour); !got.Equal(want) {
			t.Errorf("plan %q: cutoff %v, want %v (%d hours before now)", tc.plan, got, want, tc.hours)
		}
	}
}
