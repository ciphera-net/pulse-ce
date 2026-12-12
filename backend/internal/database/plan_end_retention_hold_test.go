//go:build !community

package database_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// A paid plan or a grant that ends keeps its retention for 30 days (ruling D16, 06-11-2026): every plan-end
// writer stamps the plan left and the end of the hold, every retention reader keeps the longer retention while it
// runs, and after it the free plan's applies. DB-backed; selected by
// ci/selectors/test/integration/internal/database/plan-end-retention-hold.txt.
//
// MUTATION CHECK: drop planEndRetentionHoldSet from ApplyImmediateCancel and the site reads 6 months right after the
// cancel; read sitePlanIDSQL alone in ListSitesWithRetention and the purge's list says 6 during the hold.
func TestPlanEndRetentionHold(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	dbtesting.SetOrgPlan(t, db, org, "business")
	free := database.FreeEntitlements{PlanID: "free", PageviewLimit: 10000}

	retention := func(label string, want int) {
		t.Helper()
		got, err := db.GetSiteByID(ctx, site.ID)
		if err != nil || got == nil {
			t.Fatalf("%s: GetSiteByID: %v", label, err)
		}
		if got.DataRetentionMonths != want {
			t.Errorf("%s: GetSiteByID retention %d, want %d", label, got.DataRetentionMonths, want)
		}
		scope, err := db.LoadImportScope(ctx, got)
		if err != nil {
			t.Fatalf("%s: LoadImportScope: %v", label, err)
		}
		if scope.RetentionMonths != want {
			t.Errorf("%s: import scope retention %d, want %d", label, scope.RetentionMonths, want)
		}
		listed, err := db.ListSitesWithRetention(ctx)
		if err != nil {
			t.Fatalf("%s: ListSitesWithRetention: %v", label, err)
		}
		for _, s := range listed {
			if s.ID == site.ID && s.DataRetentionMonths != want {
				t.Errorf("%s: the purge's list says %d months, want %d", label, s.DataRetentionMonths, want)
			}
		}
		now := time.Now()
		frozen, err := database.RollupsFrozenBefore(ctx, db.DB(), site.ID, now)
		if err != nil {
			t.Fatalf("%s: RollupsFrozenBefore: %v", label, err)
		}
		if cut := database.EventsRetentionCutoff(want, now); !frozen.Equal(cut) {
			t.Errorf("%s: rollups frozen before %v, want the %d-month cutoff %v", label, frozen, want, cut)
		}
		if _, err := db.SyncSiteRetentionMirror(ctx); err != nil {
			t.Fatalf("%s: SyncSiteRetentionMirror: %v", label, err)
		}
		var stored int
		if err := db.DB().QueryRow(`SELECT data_retention_months FROM sites WHERE id = $1`, site.ID).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored != want {
			t.Errorf("%s: the mirror wrote %d months, want %d", label, stored, want)
		}
	}
	hold := func() (sql.NullString, sql.NullTime) {
		t.Helper()
		var plan sql.NullString
		var until sql.NullTime
		if err := db.DB().QueryRow(`SELECT retention_hold_plan_id, retention_hold_until FROM organization_billing WHERE organization_id = $1`, org).Scan(&plan, &until); err != nil {
			t.Fatal(err)
		}
		return plan, until
	}

	retention("on business", 24)

	// * The plan ends: the team is on the free plan, and keeps business's 24 months for 30 days.
	if err := db.ApplyImmediateCancel(ctx, org, free); err != nil {
		t.Fatal(err)
	}
	plan, until := hold()
	if plan.String != "business" || !until.Valid {
		t.Fatalf("after the end: hold (%v, %v), want business with an end", plan, until)
	}
	if left := time.Until(until.Time); left < 29*24*time.Hour+23*time.Hour || left > 30*24*time.Hour+time.Minute {
		t.Errorf("after the end: the hold ends in %v, want 30 days", left)
	}
	var planID string
	if err := db.DB().QueryRow(`SELECT plan_id FROM organization_billing WHERE organization_id = $1`, org).Scan(&planID); err != nil {
		t.Fatal(err)
	}
	if planID != "free" {
		t.Fatalf("after the end: plan %q, want free", planID)
	}
	retention("during the hold", 24)

	// * A second end on a row already free starts no new hold and keeps the running one.
	if err := db.ApplyImmediateCancel(ctx, org, free); err != nil {
		t.Fatal(err)
	}
	if plan2, until2 := hold(); plan2.String != "business" || !until2.Time.Equal(until.Time) {
		t.Errorf("a second end: hold (%v, %v), want the first one (business, %v)", plan2, until2, until.Time)
	}

	// * After the hold, the free plan's 6 months apply.
	if _, err := db.DB().Exec(`UPDATE organization_billing SET retention_hold_until = NOW() - INTERVAL '1 minute' WHERE organization_id = $1`, org); err != nil {
		t.Fatal(err)
	}
	retention("after the hold", 6)
}

// Every writer that moves a team to the free plan starts the hold, not only the immediate cancel. DB-backed; same
// selector.
func TestPlanEndRetentionHoldEveryWriter(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	free := database.FreeEntitlements{PlanID: "free", PageviewLimit: 10000}
	now := time.Now()

	for _, tc := range []struct {
		name  string
		setup string // run against the org's billing row before the writer
		end   func(org string) error
	}{
		{"chargeback", ``, func(org string) error {
			return db.ApplyChargeback(ctx, database.ChargebackInput{OrgID: org, Free: free})
		}},
		{"period-end cancel", `UPDATE organization_billing SET cancel_at_period_end = TRUE, cancel_effective_at = NOW() - INTERVAL '1 hour' WHERE organization_id = $1`,
			func(string) error { _, err := db.FinalizeCanceledSubscriptions(ctx, now, free); return err }},
		{"dunning expiry", `UPDATE organization_billing SET subscription_status = 'past_due', payment_failed_at = NOW() - INTERVAL '30 days' WHERE organization_id = $1`,
			func(string) error { _, err := db.ExpireDunning(ctx, now, free); return err }},
		{"grant end", `UPDATE organization_billing SET subscription_status = 'active', grant_expires_on = (NOW() - INTERVAL '3 days')::date, grant_end_notice_for = (NOW() - INTERVAL '3 days')::date WHERE organization_id = $1`,
			func(string) error { _, err := db.EndNoticedGrants(ctx, now, free); return err }},
	} {
		for _, grantPlan := range []string{"startups", "nonprofit"} {
			t.Run(tc.name+"/"+grantPlan, func(t *testing.T) {
				org := dbtesting.SeedOrg(t, db)
				dbtesting.SetOrgPlan(t, db, org, grantPlan)
				if tc.setup != "" {
					if _, err := db.DB().Exec(tc.setup, org); err != nil {
						t.Fatal(err)
					}
				}
				if err := tc.end(org); err != nil {
					t.Fatal(err)
				}
				var planID string
				var held sql.NullString
				var until sql.NullTime
				if err := db.DB().QueryRow(`SELECT plan_id, retention_hold_plan_id, retention_hold_until FROM organization_billing WHERE organization_id = $1`, org).Scan(&planID, &held, &until); err != nil {
					t.Fatal(err)
				}
				if planID != "free" || held.String != grantPlan || !until.Valid || time.Until(until.Time) < 29*24*time.Hour {
					t.Errorf("after the %s: (plan %q, held %v, until %v), want (free, %s, in 30 days)", tc.name, planID, held, until, grantPlan)
				}
			})
		}
	}
}
