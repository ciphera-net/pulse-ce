//go:build !community

package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/google/uuid"
)

// 🔴 `business_name` IS THE BILLING NAME. IT IS NOT THE ORGANIZATION'S NAME.
//
// Until 30-08-2026 the admin list computed it as
// COALESCE(ob.business_name, ofs.first_site_name, ”), so an organization with
// no billing row was reported under the name of its FIRST SITE. Warden rendered
// that field under the heading "Organization", so one team showed under its
// first site's address and another under a billing name that was not the team's.
//
// 🔁 Corrected 27-09-2026 (PULSE-90): organization names no longer live ONLY
// in ciphera-id, and Warden no longer merges them at read time — Pulse holds
// its own copy since Phase 1 and the admin surface reads a team's real name
// from it since Phase 3 (design §7). This column answers a different question
// regardless: what the customer typed for their invoices. A site name is
// never the answer to that, and a wrong answer here is worse than an empty
// one, because the consumer cannot tell it is wrong.
//
// This is a DB-layer test on purpose: the defect was in SQL, and every layer
// above it faithfully rendered what the query returned.
func TestListOrganizationBillingNeverNamesAnOrgAfterItsSite(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	// An org with a SITE but no billing row — exactly the shape that produced
	// "ap.be". The site is given a distinctive name so a fallback is visible.
	orgID := dbtesting.SeedOrg(t, c)
	siteName := "SiteName-" + uuid.NewString()[:8]
	siteID := uuid.NewString()
	if _, err := c.DB().Exec(`
		INSERT INTO sites (id, user_id, organization_id, domain, name, slug)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		siteID, uuid.NewString(), orgID, siteName+".example", siteName, "bn-"+siteID[:8]); err != nil {
		t.Fatalf("seed site: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM sites WHERE id = $1`, siteID) })

	rows, err := c.ListOrganizationBilling(ctx)
	if err != nil {
		t.Fatalf("ListOrganizationBilling: %v", err)
	}

	var found bool
	for _, r := range rows {
		if r.OrganizationID != orgID {
			continue
		}
		found = true
		if r.BusinessName == siteName {
			t.Fatalf("business_name came back as %q — that is the org's SITE name. "+
				"Rendered as \"Organization\" this is what showed Joan as \"ap.be\"; the "+
				"team's real name lives in Pulse's own organizations table (design §7), "+
				"not in this billing field.", r.BusinessName)
		}
		if r.BusinessName != "" {
			t.Errorf("an org with no billing row reported business_name %q; it should be "+
				"empty, because nobody has typed a billing name for it", r.BusinessName)
		}
	}
	if !found {
		t.Fatalf("the seeded organization %s is missing from the admin list, so nothing "+
			"above was exercised", orgID)
	}
}

// The empty STRING and NULL must answer the same way.
//
// ⚠️ This is the half that made two orgs render as "Unnamed organization":
// their business_name is ” rather than NULL, and COALESCE only skips NULL — so
// the old fallback never fired for them at all. Whatever the field means, it
// must not depend on which flavour of "nothing" is stored.
func TestListOrganizationBillingTreatsEmptyStringAndNullAlike(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	nullOrg := dbtesting.SeedOrg(t, c)
	emptyOrg := dbtesting.SeedOrg(t, c)
	for org, name := range map[string]any{nullOrg: nil, emptyOrg: ""} {
		if _, err := c.DB().Exec(`
			INSERT INTO organization_billing (organization_id, plan_id, business_name)
			VALUES ($1, 'free', $2)`, org, name); err != nil {
			t.Fatalf("seed billing for %s: %v", org, err)
		}
		orgCopy := org
		t.Cleanup(func() {
			_, _ = c.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, orgCopy)
		})
	}

	rows, err := c.ListOrganizationBilling(ctx)
	if err != nil {
		t.Fatalf("ListOrganizationBilling: %v", err)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[r.OrganizationID] = r.BusinessName
	}
	if got[nullOrg] != got[emptyOrg] {
		t.Fatalf("a NULL business_name answered %q and an empty one answered %q — the same "+
			"absence must not have two answers", got[nullOrg], got[emptyOrg])
	}
	if got[nullOrg] != "" {
		t.Errorf("an unset business_name answered %q, want empty", got[nullOrg])
	}
}

// Warden's Organizations page is this list, so it must hold every workspace. Until 06-11-2026 it held only the
// workspaces with a billing row or a site: a free workspace that had not added a site yet (every new sign-up, for a
// while, and every abandoned one) was missing, though the People page showed its owner as a member of it. And with no
// billing row and no site, its dates must be the workspace's own, never the time of the query.
//
// MUTATION CHECK: take `organizations` out of all_org_ids and the site-less workspace is missing; drop o.created_at /
// o.updated_at from the COALESCEs and its dates become NOW().
func TestListOrganizationBillingListsEveryWorkspace(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	bare := dbtesting.SeedOrg(t, c)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	updated := time.Date(2026, 1, 3, 4, 5, 6, 0, time.UTC)
	if _, err := c.DB().Exec(`UPDATE organizations SET created_at = $2, updated_at = $3 WHERE id = $1`, bare, created, updated); err != nil {
		t.Fatalf("date the seeded workspace: %v", err)
	}

	// Control: a workspace with a site, the shape the list always held.
	withSite := dbtesting.SeedOrg(t, c)
	siteID := uuid.NewString()
	if _, err := c.DB().Exec(`
		INSERT INTO sites (id, user_id, organization_id, domain, name, slug)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		siteID, uuid.NewString(), withSite, "ew-"+siteID[:8]+".example", "ew", "ew-"+siteID[:8]); err != nil {
		t.Fatalf("seed site: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM sites WHERE id = $1`, siteID) })

	rows, err := c.ListOrganizationBilling(ctx)
	if err != nil {
		t.Fatalf("ListOrganizationBilling: %v", err)
	}
	byID := map[string]*database.OrganizationBilling{}
	for _, r := range rows {
		byID[r.OrganizationID] = r
	}
	if byID[withSite] == nil {
		t.Fatalf("control: the workspace with a site is missing from the list, so the fixture, not the change, is wrong")
	}
	got := byID[bare]
	if got == nil {
		t.Fatalf("a workspace with no billing row and no site is missing from the admin list: Warden cannot see a new sign-up until it adds a site")
	}
	// The free plan's limit, the number Pulse meters it against; the list said 5000 of its own until 28-11-2026.
	if got.PlanID != "free" || got.PageviewLimit != billingstate.FreeEventLimit {
		t.Errorf("site-less workspace: plan %q limit %d, want the free defaults (free, %d)", got.PlanID, got.PageviewLimit, billingstate.FreeEventLimit)
	}
	if !got.CreatedAt.Equal(created) || !got.UpdatedAt.Equal(updated) {
		t.Errorf("site-less workspace dates: created %v updated %v, want its own %v and %v, never the time of the query",
			got.CreatedAt.UTC(), got.UpdatedAt.UTC(), created, updated)
	}
}
