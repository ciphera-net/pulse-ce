package database

import (
	"context"
	"testing"
)

// TestPerformanceDueLeavesTheBinOut: a site in the bin (deleted, for its seven days before the purge) is not due for a
// scheduled speed check, whatever its config says (R92, 10-12-2026: until then the bin was measured like any site); the
// same site restored is due at once, its config kept. The live site beside it is the control: due as before.
//
// MUTATION CHECK: drop the deleted_at clause from GetEnabledPerformanceSitesDueForCheck and the binned site is due.
func TestPerformanceDueLeavesTheBinOut(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	org := seedOrg(t, c)
	live, binned := seedSite(t, c, org), seedSite(t, c, org)
	for _, s := range []*Site{live, binned} {
		// * Enabling schedules the first check at once (next_check_at = NOW()): due.
		if _, err := c.UpsertPerformanceConfig(ctx, s.ID, true, "weekly"); err != nil {
			t.Fatalf("enable performance: %v", err)
		}
	}
	if err := c.SoftDeleteSite(ctx, binned.ID); err != nil {
		t.Fatalf("put the site in the bin: %v", err)
	}
	due := func() map[string]bool {
		t.Helper()
		configs, err := c.GetEnabledPerformanceSitesDueForCheck(ctx)
		if err != nil {
			t.Fatalf("due configs: %v", err)
		}
		out := map[string]bool{}
		for _, cfg := range configs {
			out[cfg.SiteID] = true
		}
		return out
	}

	got := due()
	if !got[live.ID] {
		t.Error("a live site's due config is not due: leaving the bin out must not cost a live site its check")
	}
	if got[binned.ID] {
		t.Error("a site in the bin is due for a scheduled speed check")
	}

	if err := c.RestoreSite(ctx, binned.ID); err != nil {
		t.Fatalf("restore the site: %v", err)
	}
	if !due()[binned.ID] {
		t.Error("a restored site is not due: its config and its schedule must be kept while it is in the bin")
	}
}
