//go:build !community

package database_test

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// findSubject returns the monitoring subject for an org, or nil.
func findSubject(subjects []database.OrgUsageSubject, orgID string) *database.OrgUsageSubject {
	for i := range subjects {
		if subjects[i].OrganizationID == orgID {
			return &subjects[i]
		}
	}
	return nil
}

func seedBilling(t *testing.T, c *database.Client, orgID, status string, limit int64, subID string) {
	t.Helper()
	_, err := c.DB().Exec(`
		INSERT INTO organization_billing
			(organization_id, subscription_status, pageview_limit, billing_subscription_id, plan_id, billing_interval)
		VALUES ($1, $2, $3, $4, 'solo', 'month')`,
		orgID, status, limit, subID)
	if err != nil {
		t.Fatalf("seed organization_billing: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
	})
}

// TestBillingUsagePopulationIncludesOrgsWithNoBillingRow is the DB-backed half of
// the notification-population widening.
//
// The pre-15-08-2026 query was `FROM organization_billing WHERE pageview_limit > 0`,
// so an org that owned sites but had never subscribed was never iterated: never
// metered, never notified, and able to cross a cap with no signal anywhere. Four of
// the six site-owning orgs in production were in exactly that state. It has to be a
// live-DB test — the defect was a SQL FROM clause, and a mocked store would return
// whatever it was handed and prove nothing.
//
// MUTATION CHECK: delete the second query in ListOrgsForUsageMonitoring and the
// unbilled subtest fails; change the union back to a plain LEFT JOIN from sites and
// the siteless-subscriber subtest fails; read the second half from site owners again
// (the query before 28-11-2026) and the team-with-neither subtest fails.
func TestBillingUsagePopulationIncludesOrgsWithNoBillingRow(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	// (a) owns a site, has NO billing row — the population that was invisible.
	unbilled := dbtesting.SeedOrg(t, c)
	dbtesting.SeedSite(t, c, unbilled)

	// (b) owns a site AND has a billing row.
	billed := dbtesting.SeedOrg(t, c)
	dbtesting.SeedSite(t, c, billed)
	seedBilling(t, c, billed, "active", 100_000, "sub_billed")

	// (c) has a billing row and NO sites — the org from the 15-08-2026 incident.
	// A naive "LEFT JOIN from site-owning orgs" would drop precisely this one.
	siteless := dbtesting.SeedOrg(t, c)
	seedBilling(t, c, siteless, "active", 10_000, "sub_55FYgAUpvc")

	// (d) has a billing row with an unset pageview_limit. The old query's
	// `WHERE pageview_limit > 0` filter dropped it; a 0 is an org to meter at the
	// free tier, not an org to stop looking at.
	zeroLimit := dbtesting.SeedOrg(t, c)
	seedBilling(t, c, zeroLimit, "", 0, "")

	// (e) has neither a billing row nor a site: a team that never added one, or deleted its only one. Until
	// 28-11-2026 it dropped out of the pass and its last measurement stayed in workspace_usage for good.
	neither := dbtesting.SeedOrg(t, c)

	subjects, err := c.ListOrgsForUsageMonitoring(ctx)
	if err != nil {
		t.Fatalf("ListOrgsForUsageMonitoring: %v", err)
	}

	t.Run("site-owning org with no billing row is present and resolves to free", func(t *testing.T) {
		s := findSubject(subjects, unbilled)
		if s == nil {
			t.Fatal("an org that owns sites but has no billing row was not monitored at all")
		}
		if s.Billing != nil {
			t.Errorf("Billing must be a typed nil for an org with no row, got %+v", s.Billing)
		}
		ent := billing.ResolveEntitlement(billing.EntitlementInput{HasBillingRow: false})
		if ent.PlanLimit != billing.FreeEventLimit {
			t.Errorf("PlanLimit: want %d, got %d", billing.FreeEventLimit, ent.PlanLimit)
		}
		if ent.Basis != billing.BasisNoBillingRow {
			t.Errorf("Basis: want %q, got %q", billing.BasisNoBillingRow, ent.Basis)
		}
	})

	t.Run("site-owning org with a billing row carries its row", func(t *testing.T) {
		s := findSubject(subjects, billed)
		if s == nil || s.Billing == nil {
			t.Fatalf("billed org missing its row: %+v", s)
		}
		if s.Billing.PageviewLimit != 100_000 {
			t.Errorf("PageviewLimit: want 100000, got %d", s.Billing.PageviewLimit)
		}
		if s.Billing.BillingSubscriptionID != "sub_billed" {
			t.Errorf("BillingSubscriptionID: want sub_billed, got %q", s.Billing.BillingSubscriptionID)
		}
	})

	t.Run("subscriber with zero sites is still monitored", func(t *testing.T) {
		if findSubject(subjects, siteless) == nil {
			t.Error("the subscribed-but-siteless org was dropped — that is the org from the incident")
		}
	})

	t.Run("a billing row with an unset limit is still monitored", func(t *testing.T) {
		s := findSubject(subjects, zeroLimit)
		if s == nil || s.Billing == nil {
			t.Fatalf("org with pageview_limit=0 was dropped: %+v", s)
		}
		ent := billing.ResolveEntitlement(billing.EntitlementInputForRow(
			s.Billing.SubscriptionStatus, s.Billing.PageviewLimit, s.Billing.BillingSubscriptionID))
		if ent.PlanLimit != billing.FreeEventLimit {
			t.Errorf("an unset limit must resolve to the free tier, got %d", ent.PlanLimit)
		}
		if ent.HardCeiling <= 0 {
			t.Errorf("a ceiling of %d would refuse every event", ent.HardCeiling)
		}
	})

	t.Run("a team with no billing row and no site is monitored", func(t *testing.T) {
		s := findSubject(subjects, neither)
		if s == nil {
			t.Fatal("a team with neither a billing row nor a site was not monitored: its last count would never refresh")
		}
		if s.Billing != nil {
			t.Errorf("Billing must be a typed nil for a team with no row, got %+v", s.Billing)
		}
	})

	t.Run("no org appears twice", func(t *testing.T) {
		// The union must not double-count an org that both owns sites and has a
		// billing row; a duplicate would notify twice and meter twice.
		seen := map[string]int{}
		for _, s := range subjects {
			seen[s.OrganizationID]++
		}
		for _, orgID := range []string{unbilled, billed, siteless, zeroLimit, neither} {
			if n := seen[orgID]; n != 1 {
				t.Errorf("org %s appears %d times, want exactly 1", orgID, n)
			}
		}
	})
}
