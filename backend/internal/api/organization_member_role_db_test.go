package api

// R34 over real SQL: PUT /api/v1/organizations/:id/members/:userId/role with
// *database.Client as the store, so the handler, the guarded transaction and
// the activity log row are exercised together. DB-backed; self-skips without
// TEST_DATABASE_URL. Selected in CI by
// ci/selectors/test/integration/internal/api/settings-roles-and-keys.txt.

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"sort"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// teamRoleID is the id of orgID's role with this slug.
func teamRoleID(t *testing.T, db *database.Client, orgID, slug string) string {
	t.Helper()
	var id string
	if err := db.DB().QueryRow(
		`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = $2`, orgID, slug,
	).Scan(&id); err != nil {
		t.Fatalf("role %q of %s: %v", slug, orgID, err)
	}
	return id
}

// roleChangeAuditRows reads every member_role_changed row of orgID.
func roleChangeAuditRows(t *testing.T, db *database.Client, orgID string) []map[string]string {
	t.Helper()
	rows, err := db.DB().Query(
		`SELECT actor_id::text, payload FROM org_audit_log WHERE org_id = $1 AND action = 'member_role_changed'`, orgID)
	if err != nil {
		t.Fatalf("read audit rows: %v", err)
	}
	defer rows.Close()
	var out []map[string]string
	for rows.Next() {
		var actor string
		var raw []byte
		if err := rows.Scan(&actor, &raw); err != nil {
			t.Fatalf("scan audit row: %v", err)
		}
		p := map[string]string{}
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("decode audit payload %s: %v", raw, err)
		}
		p["actor_id"] = actor
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read audit rows: %v", err)
	}
	// By the role moved to, not by time: two rows written in one test can
	// share a timestamp.
	sort.Slice(out, func(i, j int) bool { return out[i]["to"] < out[j]["to"] })
	return out
}

func TestChangeOrganizationMemberRoleHandler_OwnerPromotesAndDemotesOverRealSQL(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-role-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	target := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")
	adminRole := teamRoleID(t, db, org.ID, "admin")
	memberRole := teamRoleID(t, db, org.ID, "member")

	w := memberRoleServe(t, db, owner, org.ID, target, roleBody(adminRole))
	if w.Code != http.StatusOK {
		t.Fatalf("promote: status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var got database.OrgMemberRoute
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	if got.OrganizationID != org.ID || got.UserID != target || got.Role != "admin" {
		t.Errorf("promote answered %+v, want %s in %s as admin", got, target, org.ID)
	}
	if slug, _, _ := db.GetOrgMemberRoleSlug(ctx, org.ID, target); slug != "admin" {
		t.Errorf("stored role = %q, want admin", slug)
	}

	// Asking again for the role they hold writes nothing.
	if w := memberRoleServe(t, db, owner, org.ID, target, roleBody(adminRole)); w.Code != http.StatusOK {
		t.Fatalf("same role: status = %d, want 200 (%s)", w.Code, w.Body.String())
	}

	if w := memberRoleServe(t, db, owner, org.ID, target, roleBody(memberRole)); w.Code != http.StatusOK {
		t.Fatalf("demote: status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	if slug, _, _ := db.GetOrgMemberRoleSlug(ctx, org.ID, target); slug != "member" {
		t.Errorf("stored role = %q, want member", slug)
	}

	want := []map[string]string{
		{"actor_id": owner, "user_id": target, "from": "member", "to": "admin"},
		{"actor_id": owner, "user_id": target, "from": "admin", "to": "member"},
	}
	if rows := roleChangeAuditRows(t, db, org.ID); !reflect.DeepEqual(rows, want) {
		t.Errorf("member_role_changed rows = %v, want exactly %v (none for the no-op)", rows, want)
	}
}

func TestChangeOrganizationMemberRoleHandler_RefusalsOverRealSQL(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-role-no-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	admin := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "admin")
	target := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")

	cases := []struct {
		name, caller, target, roleID string
		want                         int
	}{
		{"an admin caller", admin, target, teamRoleID(t, db, org.ID, "admin"), http.StatusForbidden},
		{"the owner role", owner, target, teamRoleID(t, db, org.ID, "owner"), http.StatusBadRequest},
		{"the owner's own row", owner, owner, teamRoleID(t, db, org.ID, "admin"), http.StatusBadRequest},
		{"a non-member target", owner, uuid.New().String(), teamRoleID(t, db, org.ID, "admin"), http.StatusNotFound},
		{"a non-member caller", uuid.New().String(), target, teamRoleID(t, db, org.ID, "admin"), http.StatusNotFound},
	}
	for _, tc := range cases {
		if w := memberRoleServe(t, db, tc.caller, org.ID, tc.target, roleBody(tc.roleID)); w.Code != tc.want {
			t.Errorf("%s: status = %d, want %d (%s)", tc.name, w.Code, tc.want, w.Body.String())
		}
	}

	if slug, _, _ := db.GetOrgMemberRoleSlug(ctx, org.ID, target); slug != "member" {
		t.Errorf("target's role = %q after refusals, want member", slug)
	}
	if slug, _, _ := db.GetOrgMemberRoleSlug(ctx, org.ID, owner); slug != "owner" {
		t.Errorf("owner's role = %q after refusals, want owner", slug)
	}
	if n := countAudit(t, db, org.ID, "member_role_changed"); n != 0 {
		t.Errorf("refused changes wrote %d member_role_changed rows, want 0", n)
	}
}
