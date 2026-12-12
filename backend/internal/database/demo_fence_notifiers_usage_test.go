//go:build !community

package database_test

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestDemoFenceNotifiersUsageMonitoring: the usage checker meters every organization's pageviews over the plan period
// and mails the members at 80, 90 and 100 per cent (billing mail cannot be muted) and alerts the operators at 100. The
// demo team's pageviews are generated, so it is never metered, with or without a billing row: its grant keeps the
// numbers far from any limit, and the fence keeps the mail from depending on that grant ever being there.
//
// The list is a union of two queries, one over billing rows and one over the teams with none (site-owning or not,
// since 28-11-2026), so the demo team is checked through both halves.
// MUTATION CHECK: drop the NOT EXISTS from the first query of ListOrgsForUsageMonitoring and the demo team's billing
// row is listed; drop it from the second and the demo team is listed as an organization with no billing row.
func TestDemoFenceNotifiersUsageMonitoring(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	find := func(subjects []database.OrgUsageSubject, orgID string) *database.OrgUsageSubject {
		for i := range subjects {
			if subjects[i].OrganizationID == orgID {
				return &subjects[i]
			}
		}
		return nil
	}
	billingRow := func(t *testing.T, orgID string) {
		t.Helper()
		notifierFenceExec(t, c, `
			INSERT INTO organization_billing
				(organization_id, subscription_status, pageview_limit, billing_subscription_id, plan_id, billing_interval)
			VALUES ($1, 'active', 100000, 'sub_notifier_fence', 'solo', 'month')`, orgID)
		t.Cleanup(func() {
			_, _ = c.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
		})
	}

	ordinaryBilled, ordinaryFree, demoOrg := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
	dbtesting.SeedSite(t, c, ordinaryBilled)
	dbtesting.SeedSite(t, c, ordinaryFree)
	dbtesting.SeedDemoSite(t, c, demoOrg)
	billingRow(t, ordinaryBilled)

	// the demo team without a billing row: the second query's half
	subjects, err := c.ListOrgsForUsageMonitoring(ctx)
	if err != nil {
		t.Fatalf("ListOrgsForUsageMonitoring: %v", err)
	}
	if s := find(subjects, ordinaryBilled); s == nil || s.Billing == nil {
		t.Errorf("an ordinary organization with a billing row is not monitored (%+v): the fence must not cost it its meter", s)
	}
	if s := find(subjects, ordinaryFree); s == nil || s.Billing != nil {
		t.Errorf("an ordinary site-owning organization with no billing row is not monitored as one (%+v): the fence must not blind the second half", s)
	}
	if find(subjects, demoOrg) != nil {
		t.Error("the team that holds the demo site is metered although it has no billing row: it would reach the free limit on generated pageviews and be mailed")
	}

	// the same team with its grant: the first query's half
	billingRow(t, demoOrg)
	subjects, err = c.ListOrgsForUsageMonitoring(ctx)
	if err != nil {
		t.Fatalf("ListOrgsForUsageMonitoring (with the grant): %v", err)
	}
	if find(subjects, demoOrg) != nil {
		t.Error("the team that holds the demo site is metered through its billing row: its generated pageviews could mail its member at 80, 90 and 100 per cent")
	}
	if find(subjects, ordinaryBilled) == nil {
		t.Error("an ordinary organization with a billing row stopped being monitored once the demo team had one")
	}
}
