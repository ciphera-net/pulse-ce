package database_test

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/pagerules"
)

// TestSiteLearnedDynamicParentsRoundTrip pins migration 202's column end to end: a fresh site
// reads an empty list (NOT NULL DEFAULT '[]'), UpdateSiteLearnedDynamicParents writes a real one,
// and GetSiteByID reads back exactly what was written — the siteColumns/scanSiteRow lockstep pair
// this column was added to.
func TestSiteLearnedDynamicParentsRoundTrip(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)

	fresh, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get fresh site: %v", err)
	}
	if got := fresh.ParsedLearnedDynamicParents(); len(got) != 0 {
		t.Fatalf("a fresh site must start with no learned parents, got %v", got)
	}

	learned := []pagerules.LearnedDynamicParent{
		{Template: "/sites/:id/visitors", Children: 169, Share: 1.0},
	}
	if err := c.UpdateSiteLearnedDynamicParents(ctx, site.ID, learned); err != nil {
		t.Fatalf("update: %v", err)
	}

	updated, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get updated site: %v", err)
	}
	got := updated.ParsedLearnedDynamicParents()
	if len(got) != 1 || got[0].Template != "/sites/:id/visitors" || got[0].Children != 169 || got[0].Share != 1.0 {
		t.Fatalf("round trip: got %+v", got)
	}
}

// TestPageRulesReprocessLockIsExclusive pins the per-site advisory lock's mutual exclusion: a
// second caller for the SAME site is refused while the first holds it, a caller for a DIFFERENT
// site is never blocked by it, and releasing frees it for the next caller.
func TestPageRulesReprocessLockIsExclusive(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, c)
	siteA := dbtesting.SeedSite(t, c, orgID)
	siteB := dbtesting.SeedSite(t, c, orgID)

	releaseA, acquiredA, err := c.TryPageRulesReprocessLock(ctx, siteA.ID)
	if err != nil || !acquiredA {
		t.Fatalf("first acquire for site A: acquired=%v err=%v", acquiredA, err)
	}

	_, acquiredA2, err := c.TryPageRulesReprocessLock(ctx, siteA.ID)
	if err != nil {
		t.Fatalf("second acquire for site A: %v", err)
	}
	if acquiredA2 {
		t.Fatal("a second caller for the SAME site must be refused while the first holds the lock")
	}

	releaseB, acquiredB, err := c.TryPageRulesReprocessLock(ctx, siteB.ID)
	if err != nil || !acquiredB {
		t.Fatalf("a DIFFERENT site's lock must not be blocked by site A's: acquired=%v err=%v", acquiredB, err)
	}
	releaseB()

	releaseA()

	releaseAAgain, acquiredAAgain, err := c.TryPageRulesReprocessLock(ctx, siteA.ID)
	if err != nil || !acquiredAAgain {
		t.Fatalf("after release, the same site's lock must be acquirable again: acquired=%v err=%v", acquiredAAgain, err)
	}
	releaseAAgain()
}
