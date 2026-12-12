// OrgHasGoal is the Getting Started checklist's completion check (WS2.4b).
// DB-backed (TEST_DATABASE_URL): the whole method is one SQL predicate — the
// org-wide reach, the soft-delete filter and the tenant scoping all live in
// the query, which a mocked store cannot pin.
//
// ⚠️ New DB-backed test: TestOrgHasGoal is added to the CI integration
// allowlist in .woodpecker/test.yml in the same change (the allowlist is
// anchored; an unlisted DB-backed test self-skips in `unit` and never runs in
// CI at all — check-ci-test-selection.sh enforces this).
package database

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

func seedGoal(t *testing.T, c *Client, siteID string) {
	t.Helper()
	id := uuid.New().String()
	if _, err := c.getDB().Exec(`
		INSERT INTO goals (id, site_id, name, event_name)
		VALUES ($1, $2, 'Signup', $3)`, id, siteID, "signup_"+id); err != nil {
		t.Fatalf("seedGoal: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.getDB().Exec(`DELETE FROM goals WHERE id = $1`, id)
	})
}

func TestOrgHasGoal_AnyLiveSiteCounts(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	org := seedOrg(t, c)

	// No sites at all → false.
	got, err := c.OrgHasGoal(ctx, org)
	if err != nil {
		t.Fatalf("empty org: %v", err)
	}
	if got {
		t.Error("empty org reports a goal")
	}

	// Two sites, goal only on the SECOND — the exact case the old sites[0]
	// frontend check got wrong.
	seedSite(t, c, org)
	site2 := seedSite(t, c, org)
	got, err = c.OrgHasGoal(ctx, org)
	if err != nil {
		t.Fatalf("sites without goals: %v", err)
	}
	if got {
		t.Error("org without goals reports one")
	}
	seedGoal(t, c, site2.ID)
	got, err = c.OrgHasGoal(ctx, org)
	if err != nil {
		t.Fatalf("goal on second site: %v", err)
	}
	if !got {
		t.Error("a goal on the org's second site must complete the check")
	}

	// Cross-tenant: another org must not see it.
	other := seedOrg(t, c)
	got, err = c.OrgHasGoal(ctx, other)
	if err != nil {
		t.Fatalf("other org: %v", err)
	}
	if got {
		t.Error("a goal leaked across organizations")
	}
}

func TestOrgHasGoal_SoftDeletedSiteDoesNotCount(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	seedGoal(t, c, site.ID)

	if _, err := c.getDB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("soft-delete site: %v", err)
	}
	got, err := c.OrgHasGoal(ctx, org)
	if err != nil {
		t.Fatalf("soft-deleted: %v", err)
	}
	if got {
		t.Error("a goal on a soft-deleted site must not complete the check")
	}
}
