package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestSiteQuietThresholdsDecideStalled: each site's own quiet threshold (migration 269) decides when it is quiet, in
// the fleet query the install-silent notifier and the operator alert read and in install_status alike. Two sites
// silent for 30 hours: the one measured at a day is listed and stalled, the one never measured waits the longest and is
// neither. A threshold is written only when it changes, and the table refuses one outside 24..168 hours. Self-skips
// without TEST_DATABASE_URL; named in ci/selectors/test/integration/internal/database/site-quiet-threshold.txt.
// MUTATION CHECKS: ListStalledSites on one fixed cutoff lists both sites or neither; SetSiteQuietAfter without its
// IS DISTINCT FROM reports the repeat as a change; quiet_after_hours dropped from siteColumns (and its scan) leaves
// the busy site active through GetSiteByID.
func TestSiteQuietThresholdsDecideStalled(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	busy, small := dbtesting.SeedSite(t, c, org), dbtesting.SeedSite(t, c, org)
	now := time.Now().UTC().Truncate(time.Second)
	for _, s := range []*database.Site{busy, small} {
		if _, err := c.DB().Exec(`UPDATE sites SET first_event_at = $2, last_event_at = $3 WHERE id = $1`,
			s.ID, now.AddDate(0, -2, 0), now.Add(-30*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}

	// Both are measured: each has had an event.
	listed, err := c.ListQuietRhythmSites(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, s := range listed {
		seen[s.ID] = true
	}
	if !seen[busy.ID] || !seen[small.ID] {
		t.Fatalf("the measured sites miss a site with events: busy %v, small %v", seen[busy.ID], seen[small.ID])
	}

	if changed, err := c.SetSiteQuietAfter(ctx, map[string]int{busy.ID: 24}); err != nil || changed != 1 {
		t.Fatalf("store a day for the busy site: %d changed, %v", changed, err)
	}
	if changed, err := c.SetSiteQuietAfter(ctx, map[string]int{busy.ID: 24}); err != nil || changed != 0 {
		t.Fatalf("the same threshold again: %d changed (%v), want 0: an unchanged row is not written", changed, err)
	}

	stalled, err := c.ListStalledSites(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, s := range stalled {
		got[s.ID] = s.QuietAfterHours
	}
	if h, ok := got[busy.ID]; !ok || h != 24 {
		t.Errorf("the busy site, 30 hours past a 24-hour threshold: listed %v with %d hours", ok, h)
	}
	if h, ok := got[small.ID]; ok {
		t.Errorf("the unmeasured site was listed after 30 hours with %d hours: it waits %d", h, database.QuietAfterMaxHours)
	}

	// install_status agrees, read through the whole-site columns.
	for _, want := range []struct{ id, status string }{
		{busy.ID, database.InstallStatusStalled},
		{small.ID, database.InstallStatusActive},
	} {
		s, err := c.GetSiteByID(ctx, want.id)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.DeriveInstallStatus(now); got != want.status {
			t.Errorf("install_status of %s = %q, want %q", want.id, got, want.status)
		}
	}

	if _, err := c.SetSiteQuietAfter(ctx, map[string]int{small.ID: 12}); err == nil {
		t.Error("a 12-hour threshold was stored: the table must refuse a value under 24")
	}
}
