package database

import (
	"database/sql"
	"testing"

	"github.com/google/uuid"
)

// seedDemoSite inserts THE demo site (sites.is_demo, migration 245) in the given org and returns it
// (only ID, OrganizationID and IsDemo are populated), for the tests proving that a job, ingest or a
// member write leaves the demo site alone (PUL-34 Phase 3, the fences).
//
// 🔴 The partial unique index sites_one_demo_site admits ONE is_demo row per database, and every
// DB-backed test of this package shares one database (CI runs them in one sequential `go test`).
// So the row is deleted in t.Cleanup, and the helper refuses, naming the row, when a demo site is
// already there: a leftover from a killed run would otherwise surface as an opaque unique violation
// in whichever demo test ran next. Rows a test hangs off the site (a monitor, a connection) must be
// deleted by cleanups registered AFTER this call, so they run before this one (LIFO).
func seedDemoSite(t *testing.T, c *Client, orgID string) *Site {
	t.Helper()
	var existing string
	err := c.getDB().QueryRow(`SELECT id FROM sites WHERE is_demo`).Scan(&existing)
	switch {
	case err == nil:
		t.Fatalf("seedDemoSite: a demo site already exists (%s); a previous run left it, delete it first", existing)
	case err != sql.ErrNoRows:
		t.Fatalf("seedDemoSite: look for an existing demo site: %v", err)
	}

	id := uuid.New().String()
	_, err = c.getDB().Exec(`
		INSERT INTO sites (id, user_id, organization_id, domain, name, slug, is_demo)
		VALUES ($1, $2, $3, $4, $5, $6, true)`,
		id,
		uuid.New().String(), // user_id — not FK-constrained in test DB
		orgID,
		"test-demo-"+id+".example.com",
		"Test Demo Site "+id,
		"test-demo-"+id,
	)
	if err != nil {
		t.Fatalf("seedDemoSite: %v", err)
	}
	t.Cleanup(func() {
		if _, err := c.getDB().Exec(`DELETE FROM sites WHERE id = $1`, id); err != nil {
			t.Errorf("seedDemoSite cleanup: delete demo site %s: %v (delete the rows that reference it first)", id, err)
		}
	})
	return &Site{ID: id, OrganizationID: &orgID, IsDemo: true}
}
