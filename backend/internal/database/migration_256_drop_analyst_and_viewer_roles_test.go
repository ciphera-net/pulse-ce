package database_test

// Migration 256 deletes the built-in Analyst and Viewer roles (migration 106) after moving the API keys on them to
// their team's built-in Member role, and refuses while a member holds one or a key has no Member role to go to. The
// tests run the committed file inside a transaction they roll back, against fixtures seeded in that transaction: CI's
// database has run every migration, 256 included, so the rows it deletes exist only there, and nothing outside the
// transaction is touched.

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// migration256SQL reads the committed file and checks that its lock_timeout is set before it writes anything.
func migration256SQL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/256_drop_analyst_and_viewer_roles.sql")
	if err != nil {
		t.Fatalf("read migration 256: %v", err)
	}
	s := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if n := strings.Count(s, want); n != 1 {
		t.Fatalf("migration 256: expected exactly one %q, found %d", want, n)
	}
	if strings.Index(s, want) > strings.Index(s, "UPDATE api_keys") || strings.Index(s, want) > strings.Index(s, "DELETE FROM organization_roles") {
		t.Fatalf("migration 256: the lock_timeout must be set before the writes")
	}
	return s
}

// m256Fixture seeds teams, roles, members, keys and grants inside one transaction.
type m256Fixture struct {
	t  *testing.T
	tx *sql.Tx
}

func (f m256Fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.tx.Exec(query, args...); err != nil {
		f.t.Fatalf("fixture: %v\n%s", err, query)
	}
}

func (f m256Fixture) team() string {
	f.t.Helper()
	id := uuid.NewString()
	f.exec(`INSERT INTO organizations (id, name, slug, created_at, updated_at) VALUES ($1, 'M256 team', $2, NOW(), NOW())`, id, id)
	return id
}

// role inserts a role of the team and returns its id. Built-in unless custom.
func (f m256Fixture) role(org, slug string, custom bool) string {
	f.t.Helper()
	id := uuid.NewString()
	f.exec(`INSERT INTO organization_roles (id, organization_id, name, slug, is_builtin, permissions, created_at, updated_at)
		VALUES ($1, $2, $3, $3, $4, '{}', NOW(), NOW())`, id, org, slug, !custom)
	return id
}

func (f m256Fixture) member(org, roleID string) {
	f.t.Helper()
	f.exec(`INSERT INTO organization_members (organization_id, user_id, role_id, joined_at) VALUES ($1, $2, $3, NOW())`,
		org, uuid.NewString(), roleID)
}

// key inserts an API key on roleID, revoked or live, and returns its id.
func (f m256Fixture) key(org, roleID string, revoked bool) string {
	f.t.Helper()
	var id string
	if err := f.tx.QueryRow(`
		INSERT INTO api_keys (organization_id, created_by_user_id, name, key_hash, key_prefix, key_last4, role_id,
		                      scope_all_sites, expires_at, revoked_at)
		VALUES ($1, $2, 'M256 key', $3, 'pulse_sk_test', 'abcd', $4, TRUE, NOW() + INTERVAL '30 days',
		        CASE WHEN $5 THEN NOW() END)
		RETURNING id`, org, uuid.NewString(), []byte(uuid.NewString()), roleID, revoked).Scan(&id); err != nil {
		f.t.Fatalf("fixture key: %v", err)
	}
	return id
}

func (f m256Fixture) keyRole(keyID string) string {
	f.t.Helper()
	var role string
	if err := f.tx.QueryRow(`SELECT role_id FROM api_keys WHERE id = $1`, keyID).Scan(&role); err != nil {
		f.t.Fatalf("read key role: %v", err)
	}
	return role
}

func (f m256Fixture) roleExists(roleID string) bool {
	f.t.Helper()
	var n int
	if err := f.tx.QueryRow(`SELECT count(*) FROM organization_roles WHERE id = $1`, roleID).Scan(&n); err != nil {
		f.t.Fatalf("read role: %v", err)
	}
	return n == 1
}

func beginM256(t *testing.T) m256Fixture {
	t.Helper()
	c := dbtesting.OpenDB(t)
	tx, err := c.DB().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return m256Fixture{t: t, tx: tx}
}

// Keys on Analyst or Viewer move to their own team's Member role, the two roles go with their site grants, and
// nothing else moves: Owner, Admin and Member, a key already on Member, and a team's custom role that happens to use
// the slug "viewer". A second run changes nothing.
//
// MUTATION CHECKS (07-11-2026, by hand, against a disposable Postgres 16 with every migration applied): joining the
// Member role without the team (m.organization_id = r.organization_id) moves keys into another team's role and fails
// the team assertion; dropping is_builtin from the DELETE deletes the custom role and fails its assertion; dropping the
// UPDATE makes the DELETE fail on api_keys' RESTRICT.
func TestMigration256MovesKeysToMemberAndDropsTheRoles(t *testing.T) {
	f := beginM256(t)
	sqlText := migration256SQL(t)

	a := f.team()
	aOwner, aAdmin, aMember := f.role(a, "owner", false), f.role(a, "admin", false), f.role(a, "member", false)
	aAnalyst, aViewer := f.role(a, "analyst", false), f.role(a, "viewer", false)
	f.member(a, aOwner)
	f.member(a, aMember)
	site := uuid.NewString()
	f.exec(`INSERT INTO sites (id, user_id, organization_id, domain, name, slug) VALUES ($1, $2, $3, $4, 'M256 site', $5)`,
		site, uuid.NewString(), a, "m256-"+site[:8]+".example", site)
	f.exec(`INSERT INTO role_site_grants (organization_id, role_id, site_id) VALUES ($1, $2, $3)`, a, aAnalyst, site)
	revokedOnViewer := f.key(a, aViewer, true)
	liveOnAnalyst := f.key(a, aAnalyst, false)
	onMember := f.key(a, aMember, false)

	b := f.team()
	_, _, bMember := f.role(b, "owner", false), f.role(b, "admin", false), f.role(b, "member", false)
	bViewer := f.role(b, "viewer", false)
	bKey := f.key(b, bViewer, true)

	c := f.team()
	f.role(c, "owner", false)
	f.role(c, "member", false)
	customViewer := f.role(c, "viewer", true)
	f.member(c, customViewer)

	for run := 1; run <= 2; run++ {
		if _, err := f.tx.Exec(sqlText); err != nil {
			t.Fatalf("migration 256, run %d: %v", run, err)
		}
		for name, got := range map[string][2]string{
			"team A's revoked key on Viewer": {f.keyRole(revokedOnViewer), aMember},
			"team A's live key on Analyst":   {f.keyRole(liveOnAnalyst), aMember},
			"team A's key on Member":         {f.keyRole(onMember), aMember},
			"team B's key on Viewer":         {f.keyRole(bKey), bMember},
		} {
			if got[0] != got[1] {
				t.Errorf("run %d: %s is on role %s, want its own team's Member %s", run, name, got[0], got[1])
			}
		}
		for name, id := range map[string]string{"A's Analyst": aAnalyst, "A's Viewer": aViewer, "B's Viewer": bViewer} {
			if f.roleExists(id) {
				t.Errorf("run %d: %s survived", run, name)
			}
		}
		for name, id := range map[string]string{"A's Owner": aOwner, "A's Admin": aAdmin, "A's Member": aMember, "B's Member": bMember, "C's custom viewer": customViewer} {
			if !f.roleExists(id) {
				t.Errorf("run %d: %s was deleted", run, name)
			}
		}
		var grants int
		if err := f.tx.QueryRow(`SELECT count(*) FROM role_site_grants WHERE role_id = $1`, aAnalyst).Scan(&grants); err != nil || grants != 0 {
			t.Errorf("run %d: %d site grants left on the deleted Analyst role (%v), want 0", run, grants, err)
		}
	}
}

// A member still holding Viewer stops the migration with a named error, and nothing changes: no key moves, no role
// goes.
//
// MUTATION CHECK: removing the guard fails with the foreign key's own error instead (organization_members.role_id),
// which names no team; the message assertion catches it.
func TestMigration256RefusesWhileAMemberHoldsAnOldRole(t *testing.T) {
	f := beginM256(t)
	sqlText := migration256SQL(t)

	org := f.team()
	f.role(org, "owner", false)
	member := f.role(org, "member", false)
	viewer := f.role(org, "viewer", false)
	f.member(org, viewer)
	key := f.key(org, viewer, true)

	f.exec(`SAVEPOINT before_256`)
	_, err := f.tx.Exec(sqlText)
	if err == nil || !strings.Contains(err.Error(), "members still hold the Analyst or Viewer role") || !strings.Contains(err.Error(), org) {
		t.Fatalf("migration 256 with a member on Viewer: err %v; want the named refusal naming the team", err)
	}
	f.exec(`ROLLBACK TO SAVEPOINT before_256`)
	if !f.roleExists(viewer) || f.keyRole(key) != viewer {
		t.Errorf("after the refusal: Viewer exists %v, key on %s; want both unchanged", f.roleExists(viewer), f.keyRole(key))
	}
	if f.keyRole(key) == member {
		t.Error("the key moved to Member although the migration refused")
	}
}

// A key on Viewer in a team with no built-in Member role has nowhere to go: the migration refuses by name rather
// than failing on api_keys' RESTRICT.
func TestMigration256RefusesAKeyWithNoMemberRoleToGoTo(t *testing.T) {
	f := beginM256(t)
	sqlText := migration256SQL(t)

	org := f.team()
	f.role(org, "owner", false)
	viewer := f.role(org, "viewer", false)
	f.key(org, viewer, true)

	_, err := f.tx.Exec(sqlText)
	if err == nil || !strings.Contains(err.Error(), "no built-in Member role") || !strings.Contains(err.Error(), org) {
		t.Fatalf("migration 256 with a key and no Member role: err %v; want the named refusal naming the team", err)
	}
}
