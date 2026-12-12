//go:build !community

package database_test

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestBillingFreeRowsCarryTheFreePlansLimit: the two inserts that create a free billing row store the free plan's
// limit, the number Pulse meters a free row against (billing.FreeEventLimit), not a number of their own. They stored
// 5000 until 28-11-2026, the free plan of before 07-11-2026, and Warden showed it beside a team metered at 10,000.
//
// Either VALUES list with its old 5000 back fails its subtest.
func TestBillingFreeRowsCarryTheFreePlansLimit(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	stored := func(t *testing.T, orgID string) (string, int64) {
		t.Helper()
		t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, orgID) })
		var plan string
		var limit int64
		if err := c.DB().QueryRow(`SELECT plan_id, pageview_limit FROM organization_billing WHERE organization_id = $1`, orgID).
			Scan(&plan, &limit); err != nil {
			t.Fatalf("read the billing row: %v", err)
		}
		return plan, limit
	}
	for _, tc := range []struct {
		name   string
		create func(*database.Client, string) error
	}{
		{"EnsureOrganizationBillingExists", func(c *database.Client, orgID string) error {
			return c.EnsureOrganizationBillingExists(ctx, orgID)
		}},
		{"UpdateBillingCustomerID on a team with no row", func(c *database.Client, orgID string) error {
			return c.UpdateBillingCustomerID(ctx, orgID, "cst_free_row_test")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := dbtesting.SeedOrg(t, c)
			if err := tc.create(c, orgID); err != nil {
				t.Fatalf("create the free row: %v", err)
			}
			if plan, limit := stored(t, orgID); plan != "free" || limit != billingstate.FreeEventLimit {
				t.Errorf("the new row stores %s at %d, want free at %d", plan, limit, billingstate.FreeEventLimit)
			}
		})
	}
}
