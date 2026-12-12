package database_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/google/uuid"
)

func TestListOrgMembers_ResolvesRoleAndJoinedAt(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMember(t, db, org, "owner")
	member := dbtesting.SeedOrgMember(t, db, org, "member")

	// A second org's member must not leak into the first org's list.
	other := dbtesting.SeedOrg(t, db)
	dbtesting.SeedOrgMember(t, db, other, "owner")

	got, err := db.ListOrgMembers(ctx, org)
	if err != nil {
		t.Fatalf("ListOrgMembers: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected exactly the 2 members of this org, got %d", len(got))
	}

	seen := map[string]database.OrgMember{}
	for _, m := range got {
		seen[m.UserID] = m
	}
	for _, id := range []string{owner, member} {
		m, ok := seen[id]
		if !ok {
			t.Fatalf("member %s missing from the list", id)
		}
		if m.RoleSlug == "" {
			t.Errorf("member %s has no resolved role slug — the join to organization_roles is not working", id)
		}
		if m.RoleID == "" {
			t.Errorf("member %s has no role_id", id)
		}
		if m.JoinedAt.IsZero() {
			t.Errorf("member %s has a zero joined_at", id)
		}
	}
	if seen[owner].RoleSlug != "owner" {
		t.Errorf("owner resolved to role %q, want \"owner\"", seen[owner].RoleSlug)
	}
}

// 🔴 The operator surface must not imply it knows who someone is. pulse stores
// no names or emails for members and ciphera-id is zero-knowledge, so the wire
// shape must not carry those keys at all — an empty "name" field would read as
// missing data rather than as data that does not exist.
func TestListOrgMembers_WireShapeCarriesNoNameOrEmail(t *testing.T) {
	blob, err := json.Marshal(database.OrgMember{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var keys map[string]any
	if err := json.Unmarshal(blob, &keys); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, forbidden := range []string{"name", "email", "display_name", "full_name"} {
		if _, present := keys[forbidden]; present {
			t.Errorf("OrgMember exposes %q — pulse does not have it and must not pretend to", forbidden)
		}
	}
	// Control: the keys it SHOULD have are present, so this test fails if the
	// struct is emptied rather than passing vacuously.
	for _, required := range []string{"user_id", "role_slug", "joined_at"} {
		if _, present := keys[required]; !present {
			t.Errorf("OrgMember is missing %q", required)
		}
	}
}

// The distinction the BroadcastAudience type exists to make: a broadcast fans
// out per ORGANIZATION, so somebody in two selected orgs receives two
// notifications. Recipients and People are different numbers and the send
// screen shows both.
func TestCountBroadcastAudience_RecipientsAreNotPeople(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	orgA := dbtesting.SeedOrg(t, db)
	orgB := dbtesting.SeedOrg(t, db)

	shared := uuid.New().String()
	seedMemberAs(t, db, orgA, shared, "owner")
	seedMemberAs(t, db, orgB, shared, "owner")
	dbtesting.SeedOrgMember(t, db, orgA, "member")

	got, err := db.CountBroadcastAudience(ctx, orgScope(orgA, orgB), nil)
	if err != nil {
		t.Fatalf("CountBroadcastAudience: %v", err)
	}
	if got.Organizations != 2 {
		t.Errorf("organizations = %d, want 2", got.Organizations)
	}
	if got.Recipients != 3 {
		t.Errorf("recipients = %d, want 3 (two orgs for the shared person, one for the other)", got.Recipients)
	}
	if got.People != 2 {
		t.Errorf("people = %d, want 2 — the shared member must be counted once", got.People)
	}
	if got.Recipients == got.People {
		t.Error("recipients and people came out equal, so the fixture is not exercising the distinction this test exists for")
	}
}

// "Empty org_ids means everyone" is asserted against the explicit list rather
// than a hardcoded number, so it holds on a shared test database where other
// rows exist. A preview that disagreed with the send would be believed, which
// is worse than having no preview.
//
// The rule now lives in BroadcastOrgScope.All rather than in an empty slice,
// because the same empty list has to be able to mean "no organizations at all"
// for a send that names people — see the people-only test below.
func TestCountBroadcastAudience_AllMeansEveryOrganization(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	orgA := dbtesting.SeedOrg(t, db)
	dbtesting.SeedOrgMember(t, db, orgA, "owner")

	implicit, err := db.CountBroadcastAudience(ctx, database.BroadcastOrgScope{All: true}, nil)
	if err != nil {
		t.Fatalf("implicit: %v", err)
	}
	all, err := db.ListActiveOrganizationIDs(ctx)
	if err != nil {
		t.Fatalf("ListActiveOrganizationIDs: %v", err)
	}
	explicit, err := db.CountBroadcastAudience(ctx, orgScope(all...), nil)
	if err != nil {
		t.Fatalf("explicit: %v", err)
	}

	if implicit != explicit {
		t.Errorf("All counted %+v but the explicit full list counted %+v — the preview would disagree with the send", implicit, explicit)
	}
	if implicit.Organizations == 0 {
		t.Error("counted zero organizations with a seeded member present; the fixture is not reaching the table")
	}
}

// 🔴 The scope's zero value is NONE, not everyone. An empty list with All unset
// is what a people-only send looks like, and if it fell back to "every active
// organization" the composer would show the whole estate's numbers for a send
// addressed to one person.
//
// Asserted against the fleet's own count rather than 0-versus-something, so the
// test cannot pass by the table being empty.
func TestCountBroadcastAudience_TheZeroScopeIsNoOrganizationsNotEveryOne(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	person := uuid.New().String()
	seedMemberAs(t, db, org, person, "owner")

	fleet, err := db.CountBroadcastAudience(ctx, database.BroadcastOrgScope{All: true}, nil)
	if err != nil {
		t.Fatalf("fleet: %v", err)
	}
	if fleet.Organizations == 0 {
		t.Fatal("the fleet count is zero, so this test cannot tell 'none' from 'everyone'")
	}

	got, err := db.CountBroadcastAudience(ctx, database.BroadcastOrgScope{}, []string{person})
	if err != nil {
		t.Fatalf("CountBroadcastAudience: %v", err)
	}
	if got.Organizations != 0 {
		t.Errorf("organizations = %d, want 0 — the empty scope expanded to the fleet (%d organizations)", got.Organizations, fleet.Organizations)
	}
	// The one addressed person is the whole audience: one notification, one
	// human.
	if got.Recipients != 1 || got.People != 1 {
		t.Errorf("recipients/people = %d/%d, want 1/1", got.Recipients, got.People)
	}
}

// The union both legs are counted over. A person who is in a selected
// organization AND named directly is ONE human receiving TWO notifications, so
// People must not grow while Recipients must.
//
// Counting the legs apart and adding them up is the mutation this pins: it
// gives people = 3 for the two humans that exist.
func TestCountBroadcastAudience_ADirectlyNamedMemberIsOnePersonAndTwoRecipients(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	both := uuid.New().String()
	seedMemberAs(t, db, org, both, "owner")
	// A second member nobody named, so People cannot pass by being 1.
	dbtesting.SeedOrgMember(t, db, org, "member")
	// A second organization for the named person, so his org leg alone is
	// already two receipts and a test reading `people` off `recipients` fails.
	second := dbtesting.SeedOrg(t, db)
	seedMemberAs(t, db, second, both, "owner")

	got, err := db.CountBroadcastAudience(ctx, orgScope(org, second), []string{both})
	if err != nil {
		t.Fatalf("CountBroadcastAudience: %v", err)
	}
	if got.Organizations != 2 {
		t.Errorf("organizations = %d, want 2 — the direct leg must not touch this number", got.Organizations)
	}
	if got.People != 2 {
		t.Errorf("people = %d, want 2 — the named member is already in the org half and must be counted once", got.People)
	}
	if got.Recipients != 4 {
		t.Errorf("recipients = %d, want 4 (two org receipts for the named person, one for the other member, one direct)", got.Recipients)
	}

	// Control: without the direct leg the SAME orgs are 3 recipients and the
	// same 2 people, so the assertions above are measuring the direct leg and
	// not the fixture.
	orgsOnly, err := db.CountBroadcastAudience(ctx, orgScope(org, second), nil)
	if err != nil {
		t.Fatalf("orgs only: %v", err)
	}
	if orgsOnly.Recipients != got.Recipients-1 {
		t.Errorf("org-only recipients = %d, want one fewer than %d — naming a member added something other than his one direct notification", orgsOnly.Recipients, got.Recipients)
	}
	if orgsOnly.People != got.People {
		t.Errorf("naming an existing member moved people from %d to %d — nobody joined", orgsOnly.People, got.People)
	}
}

// orgScope is the explicit-list scope, which is what every caller but the
// fleet-wide one passes.
func orgScope(ids ...string) database.BroadcastOrgScope {
	return database.BroadcastOrgScope{IDs: ids}
}

// seedMemberAs is SeedOrgMember for a CHOSEN user id, which the shared helper
// does not offer because it always mints a new one.
func seedMemberAs(t *testing.T, c *database.Client, orgID, userID, roleSlug string) {
	t.Helper()
	roleID := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO organization_roles (id, organization_id, name, slug, is_builtin, permissions)
		VALUES ($1, $2, $3, $4, TRUE, '{}')
		ON CONFLICT (organization_id, slug) DO NOTHING`,
		roleID, orgID, roleSlug, roleSlug); err != nil {
		t.Fatalf("seedMemberAs: role: %v", err)
	}
	if err := c.DB().QueryRow(
		`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = $2`,
		orgID, roleSlug).Scan(&roleID); err != nil {
		t.Fatalf("seedMemberAs: resolve role: %v", err)
	}
	if _, err := c.DB().Exec(`
		INSERT INTO organization_members (user_id, organization_id, role_id, joined_at)
		VALUES ($1, $2, $3, NOW())`, userID, orgID, roleID); err != nil {
		t.Fatalf("seedMemberAs: member: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM organization_members WHERE user_id = $1 AND organization_id = $2`, userID, orgID)
	})
}
