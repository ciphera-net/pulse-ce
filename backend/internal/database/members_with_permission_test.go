package database_test

import (
	"context"
	"reflect"
	"sort"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestListOrgMembersWithPermission is the audience of the payment method email: the organization's live members whose
// role grants billing.manage. The owner role holds every permission, a custom role holds it by listing it (site-scoped
// or not: billing belongs to the workspace), and neither the default admin, a member, a role with only billing.view,
// an erased person nor another workspace's owner-role member is named.
//
// MUST FAIL ON: another permission read (billing.view names the member and the viewer), the owner role left out, an
// erased person named, another workspace's people named.
func TestListOrgMembersWithPermission(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	dbtesting.SeedBuiltinRoles(t, db, org)

	role := func(slug, permissions string, siteScoped bool) {
		t.Helper()
		id := uuid.NewString()
		if _, err := db.DB().Exec(`INSERT INTO organization_roles (id, organization_id, name, slug, permissions, site_scoped)
			VALUES ($1, $2, $3, $3, `+permissions+`, $4)`, id, org, slug, siteScoped); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE id = $1`, id) })
	}
	role("billing-manager", `ARRAY['billing.view','billing.manage']`, false)
	role("scoped-billing-manager", `ARRAY['billing.manage']`, true)
	role("billing-viewer", `ARRAY['billing.view']`, false)

	owner := dbtesting.SeedOrgMember(t, db, org, "owner")
	manager := dbtesting.SeedOrgMember(t, db, org, "billing-manager")
	scoped := dbtesting.SeedOrgMember(t, db, org, "scoped-billing-manager")
	_ = dbtesting.SeedOrgMember(t, db, org, "admin")
	_ = dbtesting.SeedOrgMember(t, db, org, "member")
	viewer := dbtesting.SeedOrgMember(t, db, org, "billing-viewer")
	gone := dbtesting.SeedOrgMember(t, db, org, "billing-manager")
	if _, err := db.DB().Exec(`INSERT INTO deleted_users (user_id) VALUES ($1)`, gone); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, gone) })

	otherOrg := dbtesting.SeedOrg(t, db)
	dbtesting.SeedBuiltinRoles(t, db, otherOrg)
	_ = dbtesting.SeedOrgMember(t, db, otherOrg, "owner")

	want := []string{owner, manager, scoped}
	sort.Strings(want)
	got, err := db.ListOrgMembersWithPermission(ctx, org, "billing.manage")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("billing managers = %v, %v; want the owner-role member and the two custom roles' members %v "+
			"(no admin, member or viewer, no erased person, nobody of another workspace)", got, err, want)
	}

	// The permission asked for is the permission read: the viewer and the first custom role list billing.view, the
	// scoped role (billing.manage only) and the erased person do not count.
	got, err = db.ListOrgMembersWithPermission(ctx, org, "billing.view")
	named := map[string]bool{}
	for _, id := range got {
		named[id] = true
	}
	if err != nil || !named[viewer] || !named[manager] || !named[owner] || named[scoped] || named[gone] {
		t.Fatalf("billing.view holders = %v, %v; want the viewer, the manager and the owner-role member, not the scoped role or the erased person", got, err)
	}

	// The owner role holds every permission whatever its stored list says, as permissions.Resolver treats it: a workspace
	// whose owner role lists nothing (the lazily seeded role of a bare test org) still has its owner-role member as a
	// manager.
	bareOrg := dbtesting.SeedOrg(t, db)
	bareOwner := dbtesting.SeedOrgMember(t, db, bareOrg, "owner")
	if got, err := db.ListOrgMembersWithPermission(ctx, bareOrg, "billing.manage"); err != nil || !reflect.DeepEqual(got, []string{bareOwner}) {
		t.Fatalf("an owner-role member whose role lists no permission: %v, %v; want %s named", got, err, bareOwner)
	}

	// A workspace nobody belongs to has no managers, and that is not an error.
	if got, err := db.ListOrgMembersWithPermission(ctx, uuid.NewString(), "billing.manage"); err != nil || len(got) != 0 {
		t.Fatalf("an unknown workspace: %v, %v; want nobody", got, err)
	}
}
