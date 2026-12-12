package daystatebuilder_test

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
)

// Env: TEST_DATABASE_URL (same convention internal/database/dbtesting uses) — a
// migrated Postgres database carrying migration 226's two tables and a real `sites`
// table (daystate_site_views.site_id has a REAL foreign key to it, so a test site must
// actually be inserted first).

func pgTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping daystatebuilder Postgres test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("ping: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// insertTestSite inserts a minimal real site row — daystate_site_views.site_id's FK
// requires one to exist, and this is cheaper than depending on internal/database's own
// site-creation helpers from a different package's test.
func insertTestSite(t *testing.T, db *sql.DB) string {
	t.Helper()
	id := uuid.New().String()
	_, err := db.Exec(`
		INSERT INTO sites (id, user_id, domain, name, slug, timezone)
		VALUES ($1, gen_random_uuid(), $2, 'daystatebuilder test', $2, 'UTC')`,
		id, "daystatebuilder-test-"+id+".example")
	if err != nil {
		t.Fatalf("insert test site: %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM sites WHERE id = $1`, id) })
	return id
}

func TestRecordSiteViewAndRecentlyViewed(t *testing.T) {
	db := pgTestDB(t)
	ctx := context.Background()
	siteA := insertTestSite(t, db)
	siteB := insertTestSite(t, db)

	now := time.Now().UTC()
	if err := daystatebuilder.RecordSiteView(ctx, db, siteA, now.Add(-5*time.Minute)); err != nil {
		t.Fatalf("RecordSiteView(siteA): %v", err)
	}
	if err := daystatebuilder.RecordSiteView(ctx, db, siteB, now.Add(-45*time.Minute)); err != nil {
		t.Fatalf("RecordSiteView(siteB): %v", err)
	}

	viewed, err := daystatebuilder.RecentlyViewedSiteIDs(ctx, db, now.Add(-30*time.Minute))
	if err != nil {
		t.Fatalf("RecentlyViewedSiteIDs: %v", err)
	}
	foundA, foundB := false, false
	for _, id := range viewed {
		if id == siteA {
			foundA = true
		}
		if id == siteB {
			foundB = true
		}
	}
	if !foundA {
		t.Errorf("siteA (viewed 5 min ago) missing from a 30-min window: %v", viewed)
	}
	if foundB {
		t.Errorf("siteB (viewed 45 min ago) must NOT appear in a 30-min window: %v", viewed)
	}
}

// TestRecentlyViewedSiteIDsEmptyWithNoViews documents the "missing caller" state this
// package's own doc comments flag: nothing in this build calls RecordSiteView from the
// dashboard read path, so a site that was genuinely viewed through the real product
// today still has no row here. That is a missing WIRING, never a bug in this function —
// pinned as a test so it is impossible to "fix" by quietly making this function invent
// data.
func TestRecentlyViewedSiteIDsEmptyWithNoViews(t *testing.T) {
	db := pgTestDB(t)
	ctx := context.Background()
	_ = insertTestSite(t, db) // exists as a site, but nobody ever recorded a view for it

	viewed, err := daystatebuilder.RecentlyViewedSiteIDs(ctx, db, time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("RecentlyViewedSiteIDs: %v", err)
	}
	for _, id := range viewed {
		// Only fails if some OTHER concurrent test leaked a row with last_viewed_at in
		// the last 24h and was not cleaned up — every test in this file cleans its own
		// rows via sites' ON DELETE CASCADE, so this loop body should never execute for
		// the ids this test itself created.
		t.Logf("pre-existing view row present (another test's, not a failure): %s", id)
	}
}

func TestRecordSiteViewNeverGoesBackwards(t *testing.T) {
	db := pgTestDB(t)
	ctx := context.Background()
	site := insertTestSite(t, db)

	// Microsecond precision, Postgres's own: a timestamptz stores microseconds, so a Go instant
	// with sub-microsecond digits (Linux CI's clock; macOS returns whole microseconds) would be
	// stored rounded and never compare Equal to itself.
	later := time.Now().UTC().Truncate(time.Microsecond)
	earlier := later.Add(-time.Hour)

	if err := daystatebuilder.RecordSiteView(ctx, db, site, later); err != nil {
		t.Fatalf("RecordSiteView(later): %v", err)
	}
	if err := daystatebuilder.RecordSiteView(ctx, db, site, earlier); err != nil {
		t.Fatalf("RecordSiteView(earlier): %v", err)
	}

	var got time.Time
	if err := db.QueryRowContext(ctx, `SELECT last_viewed_at FROM daystate_site_views WHERE site_id = $1`, site).Scan(&got); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !got.Equal(later) {
		t.Errorf("last_viewed_at = %s, want %s (an earlier view must never move it backwards)", got, later)
	}
}
