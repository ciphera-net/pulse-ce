package database_test

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestSiteFrameworkRoundTrip pins the platform column end to end: it must be
// readable back through the normal site read (it was write-only until
// 09-08-2026 — /detect-framework persisted it while siteColumns never selected
// it, so every client saw the field unset forever), and clearing it must store
// NULL rather than an empty string.
//
// The empty-string half is not pedantry. An ” sentinel gives the column two
// different "unknown" values that every reader must special-case, which is the
// same shape as the blanked timezone that silently re-bucketed 98 days of
// daily_stats. NULL is the column's own unknown; nothing else may mean it.
//
// Runs in CI's db step via the TestSiteFramework filter; self-skips without
// TEST_DATABASE_URL.
func TestSiteFrameworkRoundTrip(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	// A fresh site has no platform, and that must read back as NULL, not "".
	fresh, err := db.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get fresh site: %v", err)
	}
	if fresh.DetectedFramework != nil {
		t.Fatalf("new site should have no platform, got %q", *fresh.DetectedFramework)
	}

	// Setting it must survive a read — the half that was broken.
	if err := db.UpdateSiteFramework(ctx, site.ID, "nextjs"); err != nil {
		t.Fatalf("set framework: %v", err)
	}
	got, err := db.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get site after set: %v", err)
	}
	if got.DetectedFramework == nil {
		t.Fatal("platform did not survive the read — the column is write-only again")
	}
	if *got.DetectedFramework != "nextjs" {
		t.Fatalf("platform = %q, want %q", *got.DetectedFramework, "nextjs")
	}

	// Clearing must store NULL, never ''.
	if err := db.UpdateSiteFramework(ctx, site.ID, ""); err != nil {
		t.Fatalf("clear framework: %v", err)
	}
	cleared, err := db.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get site after clear: %v", err)
	}
	if cleared.DetectedFramework != nil {
		t.Fatalf("clearing stored %q — an empty-string sentinel; it must be NULL", *cleared.DetectedFramework)
	}

	// Assert against the column itself, not just the hydrated struct: a scan
	// into *string cannot tell '' from NULL if the read path ever changes.
	var isNull bool
	if err := db.DB().QueryRow(
		`SELECT detected_framework IS NULL FROM sites WHERE id = $1`, site.ID,
	).Scan(&isNull); err != nil {
		t.Fatalf("probe column nullness: %v", err)
	}
	if !isNull {
		t.Fatal("detected_framework is not NULL after clearing")
	}
}
