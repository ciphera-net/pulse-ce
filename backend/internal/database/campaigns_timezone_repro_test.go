package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/google/uuid"
)

// Repro for the 02-09-2026 /demo finding: GetCampaigns returned rows for
// explicit midnight-UTC bounds and NOTHING for the period resolver's
// site-timezone instants — same site, same events, same limit. Every other
// fan-out query answered both shapes. This test pins both shapes on the same
// seeded data; whichever way the defect lies, one of the two assertions
// catches it.
func TestGetCampaignsAnswersTimezoneResolvedBounds(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	// Six distinct sessions mid-window, all one campaign, so the row is
	// unambiguous and above any floor a caller might apply later.
	when := time.Now().UTC().Add(-10 * 24 * time.Hour)
	for i := 0; i < 6; i++ {
		if _, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, utm_source, utm_medium)
			VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4, 'newsletter', 'email')`,
			uuid.New().String(), site.ID, uuid.New().String()[:32], when.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}

	utcStart := time.Now().UTC().AddDate(0, 0, -29).Truncate(24 * time.Hour)
	utcEnd := time.Now().UTC()

	rows, err := db.GetCampaigns(ctx, site.ID, utcStart, utcEnd, 10, nil)
	if err != nil {
		t.Fatalf("GetCampaigns with UTC bounds: %v", err)
	}
	if len(rows) != 1 || rows[0].Visitors != 6 {
		t.Fatalf("UTC bounds: got %d row(s) %+v, want the one 6-visitor campaign", len(rows), rows)
	}

	// The period resolver's shape: instants carrying a site-timezone location
	// (Europe/Brussels here, like production's first sites).
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}
	tzNow := time.Now().In(loc)
	tzStart := time.Date(tzNow.Year(), tzNow.Month(), tzNow.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -29)
	tzEnd := time.Date(tzNow.Year(), tzNow.Month(), tzNow.Day(), 23, 59, 59, 0, loc)

	rows, err = db.GetCampaigns(ctx, site.ID, tzStart, tzEnd, 10, nil)
	if err != nil {
		t.Fatalf("GetCampaigns with timezone-resolved bounds: %v", err)
	}
	if len(rows) != 1 || rows[0].Visitors != 6 {
		t.Fatalf("TIMEZONE bounds: got %d row(s) %+v, want the one 6-visitor campaign — "+
			"this is the /demo empty-campaigns shape (02-09-2026)", len(rows), rows)
	}
}
