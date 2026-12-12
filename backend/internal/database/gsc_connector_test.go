package database_test

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/google/uuid"
)

func seedGSCConnection(t *testing.T, c *database.Client, siteID, orgID string, connector *string) *database.GSCConnection {
	t.Helper()
	conn := &database.GSCConnection{
		SiteID:            siteID,
		OrgID:             orgID,
		GoogleEmail:       "someone@gmail.example",
		GSCProperty:       "sc-domain:test.example",
		EncryptedTokens:   []byte("sealed"),
		Status:            "active",
		ConnectedByUserID: connector,
	}
	if err := c.CreateGSCConnection(context.Background(), conn); err != nil {
		t.Fatalf("CreateGSCConnection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM gsc_connections WHERE id = $1`, conn.ID)
	})
	return conn
}

// TestGSCConnectionCarriesItsConnector pins the G17 stamp end to end through
// the data layer: written at create, read back by every connection read, and
// honestly NULL when the connect flow could not attribute one.
func TestGSCConnectionCarriesItsConnector(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)

	userID := uuid.NewString()
	seedGSCConnection(t, c, site.ID, orgID, &userID)

	got, err := c.GetGSCConnection(ctx, site.ID)
	if err != nil || got == nil {
		t.Fatalf("GetGSCConnection: %v (nil=%v)", err, got == nil)
	}
	if got.ConnectedByUserID == nil || *got.ConnectedByUserID != userID {
		t.Fatalf("connector did not round-trip: got %v, want %s", got.ConnectedByUserID, userID)
	}

	site2 := dbtesting.SeedSite(t, c, orgID)
	seedGSCConnection(t, c, site2.ID, orgID, nil)
	got2, err := c.GetGSCConnection(ctx, site2.ID)
	if err != nil || got2 == nil {
		t.Fatalf("GetGSCConnection(legacy): %v", err)
	}
	if got2.ConnectedByUserID != nil {
		t.Fatalf("an unattributed connection must read back NULL, got %q", *got2.ConnectedByUserID)
	}
}

// TestGSCConnectionSeverLeavesLegacyAndAggregates pins the three erasure
// properties at once:
//
//  1. the erased user's connection goes — token and address die together;
//  2. a NULL-connector (pre-168) connection is UNTOUCHED — severing on a guess
//     would damage a surviving customer;
//  3. the site's gsc_daily aggregates survive — they are organization data,
//     and this is deliberately NOT DeleteGSCConnection's disconnect purge.
func TestGSCConnectionSeverLeavesLegacyAndAggregates(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, c)
	mine := dbtesting.SeedSite(t, c, orgID)
	legacy := dbtesting.SeedSite(t, c, orgID)

	userID := uuid.NewString()
	seedGSCConnection(t, c, mine.ID, orgID, &userID)
	seedGSCConnection(t, c, legacy.ID, orgID, nil)

	if _, err := c.DB().Exec(`
		INSERT INTO gsc_daily (site_id, date, clicks, impressions, ctr, position)
		VALUES ($1, '2026-08-27', 4, 40, 0.1, 3.2)`, mine.ID); err != nil {
		t.Fatalf("seed gsc_daily: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM gsc_daily WHERE site_id = $1`, mine.ID) })

	n, err := c.DeleteGSCConnectionsByConnector(ctx, userID)
	if err != nil {
		t.Fatalf("DeleteGSCConnectionsByConnector: %v", err)
	}
	if n != 1 {
		t.Fatalf("severed %d connections, want exactly the erased user's 1", n)
	}

	if got, _ := c.GetGSCConnection(ctx, mine.ID); got != nil {
		t.Fatal("the erased user's connection survived — the address and token are still held")
	}
	if got, err := c.GetGSCConnection(ctx, legacy.ID); err != nil || got == nil {
		t.Fatal("the NULL-connector connection was severed on a guess — that damages a surviving customer")
	}

	var days int
	if err := c.DB().QueryRow(`SELECT COUNT(*) FROM gsc_daily WHERE site_id = $1`, mine.ID).Scan(&days); err != nil {
		t.Fatalf("count gsc_daily: %v", err)
	}
	if days != 1 {
		t.Fatalf("gsc_daily rows = %d after the sever — aggregates are org data and must survive", days)
	}
}
