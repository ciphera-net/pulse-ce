//go:build !community

package database

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// The retry state of a failed upgrade charge (migration 301). The first test needs no database; the rest are DB-backed
// (TEST_DATABASE_URL) and named TestBilling* for the integration selector.

// TestEveryPendingChangeWriteResetsTheUpgradeRetry: a retry must never charge for a change that no longer stands, so
// every statement that clears or replaces the pending plan change resets the retry state in the same statement. They
// all go through clearPendingChangeSet and setPendingChangeSet, and this reads the package's SQL to hold it so: a new
// statement that spells the pending columns itself fails here.
//
// MUTATION CHECK: drop upgradeRetryResetSet from clearPendingChangeSet (a paid upgrade, ApplyUpgrade, would leave its
// retries behind), or clear the pending columns by name in a new statement, and this fails.
func TestEveryPendingChangeWriteResetsTheUpgradeRetry(t *testing.T) {
	for _, col := range []string{"upgrade_retries = 0", "upgrade_retry_at = NULL", "upgrade_payment_id = NULL", "upgrade_failed_amount_cents = NULL"} {
		if !strings.Contains(upgradeRetryResetSet, col) {
			t.Errorf("upgradeRetryResetSet does not reset %q", col)
		}
	}
	for name, set := range map[string]string{"clearPendingChangeSet": clearPendingChangeSet, "setPendingChangeSet": setPendingChangeSet} {
		if !strings.Contains(set, upgradeRetryResetSet) {
			t.Errorf("%s does not reset the upgrade retry: %q", name, set)
		}
	}

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	clears := regexp.MustCompile(`pending_plan_id\s*=\s*''`)
	sets := regexp.MustCompile(`pending_plan_id\s*=\s*\$\d+\s*,`)
	var clearAt, setAt []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if clears.MatchString(line) {
				clearAt = append(clearAt, f+":"+strconv.Itoa(i+1))
			}
			if sets.MatchString(line) {
				setAt = append(setAt, f+":"+strconv.Itoa(i+1))
			}
		}
	}
	if len(files) < 20 {
		t.Fatalf("read %d files: the glob is not looking at the package, and the test would pass vacuously", len(files))
	}
	if len(clearAt) != 1 || len(setAt) != 1 {
		t.Errorf("the pending change is cleared at %v and set at %v; want each once, in clearPendingChangeSet and setPendingChangeSet: "+
			"use them, so the upgrade retry state is reset with the change", clearAt, setAt)
	}
}

// seedUpgradeRetry gives a seeded row a mandate, a pending upgrade (Business 250,000 monthly) and retry state, waiting on
// paymentID ("" for none, stored as NULL: migration 329 refuses the empty string).
func seedUpgradeRetry(t *testing.T, c *Client, orgID string, retries int, retryAt *time.Time, paymentID string) {
	t.Helper()
	if _, err := c.getDB().ExecContext(context.Background(), `
		UPDATE organization_billing
		   SET billing_mandate_id = 'mdt_seed', pending_plan_id = 'business', pending_limit = 250000, pending_interval = 'month',
		       upgrade_retries = $2, upgrade_retry_at = $3, upgrade_payment_id = NULLIF($4, '')
		 WHERE organization_id = $1`, orgID, retries, retryAt, paymentID); err != nil {
		t.Fatalf("seed upgrade retry: %v", err)
	}
}

func upgradeClaim(orgID string, retries int, now time.Time) UpgradeRetryClaim {
	return UpgradeRetryClaim{OrgID: orgID, Retries: retries, MaxRetries: 5, PendingPlanID: "business", PendingLimit: 250000,
		PendingInterval: "month", Now: now, LeaseUntil: now.Add(time.Hour)}
}

// TestBillingUpgradeRetryClaimIsACompareAndSet: the billing pass's claim matches only a due retry with retries left, on
// the pending change it priced, for an active team that is not cancelling and has a mandate; and only once.
func TestBillingUpgradeRetryClaimIsACompareAndSet(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	due := now.Add(-time.Hour)
	next := billingstate.ChargeDateFromTime(now.Add(15 * 24 * time.Hour))

	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, next)
	seedUpgradeRetry(t, c, orgID, 0, &due, "")

	if ok, err := c.ClaimUpgradeRetry(ctx, upgradeClaim(orgID, 0, now)); err != nil || !ok {
		t.Fatalf("first claim = %v (%v), want claimed", ok, err)
	}
	ob := mustGetBilling(t, c, orgID)
	if ob.UpgradeRetries != 1 || ob.UpgradeRetryAt == nil || !ob.UpgradeRetryAt.Equal(now.Add(time.Hour)) || ob.UpgradePaymentID != nil {
		t.Fatalf("after the claim: %d, %v, %s; want 1, the lease's end, no payment", ob.UpgradeRetries, ob.UpgradeRetryAt, upgradePaymentText(ob.UpgradePaymentID))
	}
	if ok, err := c.ClaimUpgradeRetry(ctx, upgradeClaim(orgID, 0, now)); err != nil || ok {
		t.Fatalf("a second claim on the same read = %v (%v), want refused", ok, err)
	}
	if ok, err := c.ClaimUpgradeRetry(ctx, upgradeClaim(orgID, 1, now)); err != nil || ok {
		t.Fatalf("a claim inside the lease = %v (%v), want refused: the retry is not due", ok, err)
	}

	// Given back (Mollie down): not counted, due at dueAt, claimable again.
	if ok, err := c.ReleaseUpgradeRetry(ctx, orgID, 1, due); err != nil || !ok {
		t.Fatalf("release = %v (%v)", ok, err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.UpgradeRetries != 0 || ob.UpgradeRetryAt == nil || !ob.UpgradeRetryAt.Equal(due) {
		t.Fatalf("after the release: %d, %v; want 0, due again", ob.UpgradeRetries, ob.UpgradeRetryAt)
	}

	// Each condition of the claim, one at a time, on the row as it is now.
	for _, tc := range []struct {
		name, set string
		claim     UpgradeRetryClaim
	}{
		{"the pending change differs from the one priced", "", func() UpgradeRetryClaim { cl := upgradeClaim(orgID, 0, now); cl.PendingLimit = 500000; return cl }()},
		{"another retry count", "", upgradeClaim(orgID, 3, now)},
		{"not due", "", upgradeClaim(orgID, 0, due.Add(-time.Minute))},
		{"past due", "subscription_status = 'past_due'", upgradeClaim(orgID, 0, now)},
		{"cancelled", "subscription_status = 'canceled'", upgradeClaim(orgID, 0, now)},
		{"cancelling", "cancel_at_period_end = TRUE", upgradeClaim(orgID, 0, now)},
		{"no mandate", "billing_mandate_id = ''", upgradeClaim(orgID, 0, now)},
		{"no retries left", "upgrade_retries = 5", func() UpgradeRetryClaim { return upgradeClaim(orgID, 5, now) }()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set != "" {
				if _, err := c.getDB().ExecContext(ctx, `UPDATE organization_billing SET `+tc.set+` WHERE organization_id = $1`, orgID); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_, _ = c.getDB().ExecContext(ctx, `UPDATE organization_billing SET subscription_status = 'active', cancel_at_period_end = FALSE,
						billing_mandate_id = 'mdt_seed', upgrade_retries = 0 WHERE organization_id = $1`, orgID)
				})
			}
			if ok, err := c.ClaimUpgradeRetry(ctx, tc.claim); err != nil || ok {
				t.Errorf("claim = %v (%v), want refused", ok, err)
			}
		})
	}

	// Claimed again, the charge named, its failure scheduled a day later with the webhook claim in the same transaction.
	if ok, err := c.ClaimUpgradeRetry(ctx, upgradeClaim(orgID, 0, now)); err != nil || !ok {
		t.Fatalf("claim again = %v (%v)", ok, err)
	}
	if ok, err := c.RecordUpgradePayment(ctx, orgID, 1, "tr_r1_"+orgID); err != nil || !ok {
		t.Fatalf("record = %v (%v)", ok, err)
	}
	if ob := mustGetBilling(t, c, orgID); upgradePaymentText(ob.UpgradePaymentID) != "tr_r1_"+orgID || ob.UpgradeRetryAt != nil {
		t.Fatalf("after the record: payment %s, retry_at %v; want named, nothing due", upgradePaymentText(ob.UpgradePaymentID), ob.UpgradeRetryAt)
	}
	if ok, err := c.ScheduleUpgradeRetry(ctx, UpgradeRetrySchedule{OrgID: orgID, Retries: 1, PaymentID: "tr_other", DueAt: now.Add(24 * time.Hour)}); err != nil || ok {
		t.Fatalf("a failure of another payment scheduled = %v (%v), want refused", ok, err)
	}
	failedID := "tr_r1_" + orgID
	if claimed, err := c.ClaimWebhookEvent(ctx, failedID, billingstate.EventFailure, orgID); err != nil || !claimed {
		t.Fatalf("webhook claim: %v %v", claimed, err)
	}
	if ok, err := c.ScheduleUpgradeRetry(ctx, UpgradeRetrySchedule{OrgID: orgID, Retries: 1, PaymentID: failedID, DueAt: now.Add(24 * time.Hour),
		ClaimPaymentID: failedID, ClaimEventType: billingstate.EventFailure}); err != nil || !ok {
		t.Fatalf("schedule = %v (%v)", ok, err)
	}
	if done, err := c.HasCompletedClaim(ctx, failedID); err != nil || !done {
		t.Errorf("the webhook claim completed = %v (%v), want true, in the schedule's transaction", done, err)
	}
	ob = mustGetBilling(t, c, orgID)
	if ob.UpgradeRetries != 1 || ob.UpgradePaymentID != nil || ob.UpgradeRetryAt == nil || !ob.UpgradeRetryAt.Equal(now.Add(24*time.Hour)) {
		t.Errorf("after the schedule: %d, %s, %v; want 1, no payment, due a day later", ob.UpgradeRetries, upgradePaymentText(ob.UpgradePaymentID), ob.UpgradeRetryAt)
	}

	// Dropped: only the pending change named.
	if ok, err := c.DropPendingUpgrade(ctx, UpgradeDrop{OrgID: orgID, PlanID: "business", Limit: 500000, Interval: "month"}); err != nil || ok {
		t.Fatalf("drop of another change = %v (%v), want refused", ok, err)
	}
	if ok, err := c.DropPendingUpgrade(ctx, UpgradeDrop{OrgID: orgID, PlanID: "business", Limit: 250000, Interval: "month"}); err != nil || !ok {
		t.Fatalf("drop = %v (%v)", ok, err)
	}
	ob = mustGetBilling(t, c, orgID)
	if ob.PendingPlanID != "" || ob.UpgradeRetries != 0 || ob.UpgradeRetryAt != nil || ob.PlanID != "business" || ob.PageviewLimit != 100000 {
		t.Errorf("after the drop: pending %q, retries %d, retry_at %v, plan %s/%d; want nothing pending, the plan kept",
			ob.PendingPlanID, ob.UpgradeRetries, ob.UpgradeRetryAt, ob.PlanID, ob.PageviewLimit)
	}
}

// TestBillingUpgradeRetryListLeavesPastDueOut: the pass reads due retries only, and never a past-due team's.
func TestBillingUpgradeRetryListLeavesPastDueOut(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	due, later := now.Add(-time.Hour), now.Add(time.Hour)
	next := billingstate.ChargeDateFromTime(now.Add(15 * 24 * time.Hour))
	active, pastDue, notDue := uniqueOrgID(t), uniqueOrgID(t), uniqueOrgID(t)
	seedBilling(t, c, active, "business", billingstate.StatusActive, 100000, next)
	seedUpgradeRetry(t, c, active, 0, &due, "")
	seedBilling(t, c, pastDue, "business", billingstate.StatusPastDue, 100000, next)
	seedUpgradeRetry(t, c, pastDue, 0, &due, "")
	seedBilling(t, c, notDue, "business", billingstate.StatusActive, 100000, next)
	seedUpgradeRetry(t, c, notDue, 0, &later, "")

	ids, err := c.ListUpgradeRetriesDue(ctx, now, 1000)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		seen[id] = true
	}
	if !seen[active] || seen[pastDue] || seen[notDue] {
		t.Errorf("listed active %v, past due %v, not due %v; want only the active team's due retry", seen[active], seen[pastDue], seen[notDue])
	}
}

// TestBillingUpgradeRetryEveryClearResetsIt: every write that ends or replaces the pending change resets the retry
// state with it, so a retry never charges for a change that no longer stands: a paid upgrade, a failed one given up, a
// cancel (at the period's end or at once), a resume, a chargeback, the end of a cancellation or of dunning, and a new
// plan change (upgrade or downgrade). (A grant's end, EndNoticedGrants, uses the same SET list; a grant has no Mollie
// subscription to charge an upgrade on.)
func TestBillingUpgradeRetryEveryClearResetsIt(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	due := now.Add(-time.Hour)
	free := FreeEntitlements{PlanID: "free", PageviewLimit: 10000}
	next := billingstate.ChargeDateFromTime(now.Add(15 * 24 * time.Hour))

	cases := []struct {
		name  string
		setup string // a column change the write needs to match
		apply func(orgID string) error
	}{
		{"ClearPendingPlanChange", "", func(o string) error { return c.ClearPendingPlanChange(ctx, o) }},
		{"a new pending change", "", func(o string) error { return c.SetPendingPlanChange(ctx, o, "business", 500000, "month") }},
		{"a scheduled downgrade", "", func(o string) error {
			return c.ApplyDowngradeSchedule(ctx, o, next, "business", 50000, "month", "cst_seed", "sub_new")
		}},
		{"ApplyProrationFailure", "", func(o string) error {
			if _, err := c.ClaimWebhookEvent(ctx, "tr_fail_"+o, billingstate.EventFailure, o); err != nil {
				return err
			}
			return c.ApplyProrationFailure(ctx, o, "tr_fail_"+o, billingstate.EventFailure, 0)
		}},
		{"ApplyUpgrade (a paid charge)", "", func(o string) error {
			if _, err := c.ClaimWebhookEvent(ctx, "tr_paid_"+o, billingstate.EventProration, o); err != nil {
				return err
			}
			return c.ApplyUpgrade(ctx, UpgradeInput{OrgID: o, CustomerID: "cst_seed", SubscriptionID: "sub_up", PlanID: "business",
				Interval: "month", PageviewLimit: 250000, NextChargeOn: next, LastPaymentID: "tr_paid_" + o,
				WebhookPaymentID: "tr_paid_" + o, WebhookEventType: billingstate.EventProration})
		}},
		{"ApplyCancelAtPeriodEnd", "", func(o string) error { return c.ApplyCancelAtPeriodEnd(ctx, o, now.Add(24*time.Hour)) }},
		{"ApplyImmediateCancel", "", func(o string) error { return c.ApplyImmediateCancel(ctx, o, free) }},
		{"ApplyResume", "", func(o string) error { return c.ApplyResume(ctx, o, "sub_resumed") }},
		{"ApplyChargeback", "", func(o string) error {
			if _, err := c.ClaimWebhookEvent(ctx, "tr_cb_"+o, billingstate.EventChargeback, o); err != nil {
				return err
			}
			return c.ApplyChargeback(ctx, ChargebackInput{OrgID: o, Free: free, WebhookPaymentID: "tr_cb_" + o, WebhookEventType: billingstate.EventChargeback})
		}},
		{"FinalizeCanceledSubscriptions", "cancel_at_period_end = TRUE, cancel_effective_at = NOW() - interval '1 hour'", func(o string) error {
			_, err := c.FinalizeCanceledSubscriptions(ctx, now, free)
			return err
		}},
		{"ExpireDunning", "subscription_status = 'past_due', payment_failed_at = NOW() - interval '30 days'", func(o string) error {
			_, err := c.ExpireDunning(ctx, now.Add(-14*24*time.Hour), free)
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orgID := uniqueOrgID(t)
			seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, next)
			seedUpgradeRetry(t, c, orgID, 3, &due, "")
			if tc.setup != "" {
				if _, err := c.getDB().ExecContext(ctx, `UPDATE organization_billing SET `+tc.setup+` WHERE organization_id = $1`, orgID); err != nil {
					t.Fatal(err)
				}
			}
			if err := tc.apply(orgID); err != nil {
				t.Fatalf("apply: %v", err)
			}
			ob := mustGetBilling(t, c, orgID)
			if ob.UpgradeRetries != 0 || ob.UpgradeRetryAt != nil || ob.UpgradePaymentID != nil {
				t.Errorf("retry state after %s: retries %d, retry_at %v, payment %s; want reset", tc.name, ob.UpgradeRetries, ob.UpgradeRetryAt, upgradePaymentText(ob.UpgradePaymentID))
			}
		})
	}
}
