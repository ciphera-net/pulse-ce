package dbtesting

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
)

// SeedDemoSite inserts THE demo site (sites.is_demo, migration 245) in orgID and returns it (only ID,
// OrganizationID and IsDemo are populated), for the tests proving that a member write, a team delete, a job or ingest
// leaves the demo site alone (PUL-34 Phase 3, the fences). It mirrors seedDemoSite in internal/database's own tests,
// for the packages that cannot reach it.
//
// 🔴 The partial unique index sites_one_demo_site admits ONE is_demo row per database, and every DB-backed test of a
// package shares one database (CI runs them in one sequential `go test`). So the row is deleted in t.Cleanup, and the
// helper refuses, naming the row, when a demo site is already there: a leftover from a killed run would otherwise
// surface as an opaque unique violation in whichever demo test ran next. Rows a test hangs off the site must be
// deleted by cleanups registered AFTER this call, so they run before this one (LIFO).
func SeedDemoSite(t *testing.T, c *database.Client, orgID string) *database.Site {
	t.Helper()
	var existing string
	err := c.DB().QueryRow(`SELECT id FROM sites WHERE is_demo`).Scan(&existing)
	switch {
	case err == nil:
		t.Fatalf("dbtesting.SeedDemoSite: a demo site already exists (%s); a previous run left it, delete it first", existing)
	case !errors.Is(err, sql.ErrNoRows):
		t.Fatalf("dbtesting.SeedDemoSite: look for an existing demo site: %v", err)
	}

	id := uuid.New().String()
	_, err = c.DB().Exec(`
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
		t.Fatalf("dbtesting.SeedDemoSite: %v", err)
	}
	t.Cleanup(func() {
		if _, err := c.DB().Exec(`DELETE FROM sites WHERE id = $1`, id); err != nil {
			t.Errorf("dbtesting.SeedDemoSite cleanup: delete demo site %s: %v (delete the rows that reference it first)", id, err)
		}
	})
	return &database.Site{ID: id, OrganizationID: &orgID, IsDemo: true}
}
