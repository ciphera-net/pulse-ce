package database

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// testDB opens a *Client backed by TEST_DATABASE_URL, creates the tables
// needed for notification tests, and registers cleanup.
// It skips the test if TEST_DATABASE_URL is not set.
//
// Expected DSN: postgres://postgres:postgres@localhost:5434/pulse?sslmode=disable
func testDB(t *testing.T) *Client {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	// 🔴 The pool closes with the test (registered first, so it runs after every cleanup the test adds later, which
	// may still need it). Until 07-11-2026 it never closed: each of the ~90 tests calling testDB left its idle
	// connections open for the rest of the package run, the count climbed past the CI Postgres service's 100, and
	// the first test needing a dozen at once (TestMCPOAuthConcurrentRedemptionsKeepThePersonBound) failed with "too
	// many clients already" as soon as two more tests used this helper.
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatalf("ping db: %v", err)
	}
	c := NewClientFromDB(db)

	// Ensure the organizations stub and notification_events tables exist.
	// These are created as temp-ish test tables for a BARE, unmigrated
	// database; on a migrated one (CI always runs cmd/migrate first) this is
	// a no-op and the real table — migration 196, PULSE-84 phase 1 — wins.
	// Nullable here (unlike the real table's NOT NULL name/slug/created_at/
	// updated_at) purely so the stub itself never rejects a row; seedOrg
	// below supplies every column regardless.
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS organizations (
			id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			name                    TEXT,
			slug                    TEXT UNIQUE,
			created_at              TIMESTAMPTZ,
			updated_at              TIMESTAMPTZ,
			onboarding_completed_at TIMESTAMPTZ
		)
	`)
	if err != nil {
		t.Fatalf("create organizations stub: %v", err)
	}

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS notification_events (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
			type            TEXT NOT NULL,
			payload         JSONB NOT NULL,
			link_url        TEXT,
			link_label_key  TEXT,
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			expires_at      TIMESTAMPTZ NOT NULL
		)
	`)
	if err != nil {
		t.Fatalf("create notification_events: %v", err)
	}

	// organization_members lives in ciphera-id; stub it for the test DB so
	// FanoutReceipts can query it.
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS organization_members (
			user_id         UUID NOT NULL,
			organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
			role            TEXT NOT NULL,
			PRIMARY KEY (user_id, organization_id)
		)
	`)
	if err != nil {
		t.Fatalf("create organization_members stub: %v", err)
	}

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS notification_receipts (
			user_id      UUID NOT NULL,
			event_id     UUID NOT NULL REFERENCES notification_events(id) ON DELETE CASCADE,
			delivered_at TIMESTAMPTZ,
			read_at      TIMESTAMPTZ,
			PRIMARY KEY (user_id, event_id)
		)
	`)
	if err != nil {
		t.Fatalf("create notification_receipts: %v", err)
	}

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS notification_category_settings (
			organization_id UUID NOT NULL,
			category        TEXT NOT NULL,
			enabled         BOOLEAN NOT NULL DEFAULT TRUE,
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (organization_id, category)
		)
	`)
	if err != nil {
		t.Fatalf("create notification_category_settings: %v", err)
	}

	return c
}

// seedOrg inserts a minimal organizations row and returns its UUID string.
//
// 🔴 FIXED 26-09-2026 (PULSE-84 phase 1) — this wrote only `id`, which
// migration 196's REAL table refuses (name/slug/created_at/updated_at are
// NOT NULL there). slug is set to the org's own id: trivially unique.
func seedOrg(t *testing.T, c *Client) string {
	t.Helper()
	id := uuid.New().String()
	_, err := c.getDB().Exec(`
		INSERT INTO organizations (id, name, slug, created_at, updated_at)
		VALUES ($1, 'Test Org', $2, NOW(), NOW())`, id, id)
	if err != nil {
		t.Fatalf("seedOrg: %v", err)
	}
	t.Cleanup(func() {
		// CASCADE takes care of notification_events and organization_members rows.
		_, _ = c.getDB().Exec(`DELETE FROM organizations WHERE id = $1`, id)
	})
	return id
}

// seedOrgMember adds a member in the given ROLE and returns the new user UUID string.
//
// 🔴 PULSE-94 Phase 7: this used to go through UpsertOrgMemberBySlug, the
// production self-heal writer — deleted along with every other writer
// capable of resurrecting a membership row from outside Pulse. seedOrg above
// creates a bare organizations row with no roles at all (unlike
// CreateOrganizationWithOwner, which seeds all three builtins with the
// owner), so this helper resolves-or-creates the role itself via
// ensureOrgRole, then inserts the membership directly — a test fixture, not
// a second implementation of a production write path.
func seedOrgMember(t *testing.T, c *Client, orgID, role string) string {
	t.Helper()
	userID := uuid.New().String()
	roleID := ensureOrgRole(t, c, orgID, role)
	if _, err := c.getDB().Exec(`
		INSERT INTO organization_members (organization_id, user_id, role_id, joined_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (organization_id, user_id) DO UPDATE SET role_id = EXCLUDED.role_id`,
		orgID, userID, roleID); err != nil {
		t.Fatalf("seedOrgMember: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.getDB().Exec(
			`DELETE FROM organization_members WHERE user_id = $1 AND organization_id = $2`,
			userID, orgID,
		)
	})
	return userID
}

// ensureOrgRole returns orgID's role row id for slug, creating a minimal
// builtin-shaped row (no permissions — nothing in this package's tests
// exercises RBAC through it) if none exists yet.
func ensureOrgRole(t *testing.T, c *Client, orgID, slug string) string {
	t.Helper()
	if role, err := c.GetOrganizationRoleBySlug(context.Background(), orgID, slug); err == nil {
		return role.ID
	} else if !errors.Is(err, ErrRoleNotFound) {
		t.Fatalf("ensureOrgRole: %v", err)
	}
	id := uuid.New().String()
	if _, err := c.getDB().Exec(`
		INSERT INTO organization_roles (id, organization_id, name, slug, is_builtin, permissions, created_at, updated_at)
		VALUES ($1, $2, $3, $4, TRUE, $5, NOW(), NOW())
		ON CONFLICT (organization_id, slug) DO NOTHING`,
		id, orgID, slug, slug, pq.Array([]string{})); err != nil {
		t.Fatalf("ensureOrgRole: insert: %v", err)
	}
	role, err := c.GetOrganizationRoleBySlug(context.Background(), orgID, slug)
	if err != nil {
		t.Fatalf("ensureOrgRole: re-read: %v", err)
	}
	return role.ID
}

// seedSite inserts a minimal sites row belonging to the given org and returns
// the created Site (only ID and OrganizationID are guaranteed populated).
func seedSite(t *testing.T, c *Client, orgID string) *Site {
	t.Helper()
	id := uuid.New().String()
	_, err := c.getDB().Exec(`
		INSERT INTO sites (id, user_id, organization_id, domain, name, slug)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		id,
		uuid.New().String(), // user_id — not FK-constrained in test DB
		orgID,
		"test-"+id+".example.com",
		"Test Site "+id,
		// * slug is NOT NULL since migration 109. It is user-editable and must never enter a URL,
		// * which is why the public API is UUID-only — but it is still required on write.
		"test-"+id,
	)
	if err != nil {
		t.Fatalf("seedSite: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.getDB().Exec(`DELETE FROM sites WHERE id = $1`, id)
	})
	return &Site{ID: id, OrganizationID: &orgID, Domain: "test-" + id + ".example.com"}
}
