//go:build !community

package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The retries of a failed upgrade charge (migration 301) through the payment webhook, the plan change, the renewal and
// the cancel. DB-backed (TEST_DATABASE_URL) and named *Billing* for CI's `-run 'Billing'` selection.
//
// The team is on Business 100,000 monthly and asked for Business 250,000 monthly; Mollie does not retry a one-off
// payment, so the webhook schedules each retry and the billing pass (internal/jobs) charges it.

// seedPendingUpgrade gives a seeded row a mandate and a pending upgrade to Business 250,000 monthly, waiting on
// paymentID ("" for none, stored as NULL: migration 329 refuses the empty string) after retries retries, with retryAt
// scheduled (nil: none).
func seedPendingUpgrade(t *testing.T, db *database.Client, orgID string, retries int, retryAt *time.Time, paymentID string) {
	t.Helper()
	if _, err := db.GetDB().ExecContext(context.Background(), `
		UPDATE organization_billing
		   SET billing_mandate_id = 'mdt_wh', pending_plan_id = 'business', pending_limit = 250000, pending_interval = 'month',
		       upgrade_retries = $2, upgrade_retry_at = $3, upgrade_payment_id = NULLIF($4, '')
		 WHERE organization_id = $1`, orgID, retries, retryAt, paymentID); err != nil {
		t.Fatalf("seed pending upgrade: %v", err)
	}
}

// upgradeCharge is an upgrade's prorated charge (the first one or a retry) to Business 250,000 monthly as Mollie
// returns it, failed or paid at at.
func upgradeCharge(orgID, paymentID, status string, at time.Time) func(ctx context.Context, id string) (*mollie.Payment, error) {
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		meta := map[string]interface{}{}
		for k, v := range billing.UpgradePaymentMetadata(orgID, "business", "month", 250000) {
			meta[k] = v
		}
		p := &mollie.Payment{ID: paymentID, Status: status, Amount: &mollie.Amount{Currency: "EUR", Value: "15.50"}, Metadata: meta}
		p.CustomerID = "cst_wh"
		p.SequenceType = mollie.RecurringSequence
		created := at.Add(-time.Minute)
		p.CreatedAt = &created
		if status == "paid" {
			p.PaidAt = &at
		} else {
			p.FailedAt = &at
		}
		return p, nil
	}
}

// payments answers GetPayment from a table of payments by id.
func payments(table map[string]func(context.Context, string) (*mollie.Payment, error)) func(context.Context, string) (*mollie.Payment, error) {
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		get, ok := table[id]
		if !ok {
			return nil, fmt.Errorf("unknown payment %s", id)
		}
		return get(ctx, id)
	}
}

// paymentFailedNotices counts the payment-failed notices produced for orgID: Iris is not configured in tests, so a
// produce lands in iris_outbox with its dedup key (billing_payment_failed:<org>:<payment>). The dunning email goes with
// this notice (notifyPaymentFailed); counting one counts the other.
func paymentFailedNotices(t *testing.T, db *database.Client, orgID string) int {
	t.Helper()
	var n int
	if err := db.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM iris_outbox WHERE dedup_key LIKE $1`,
		"billing_payment_failed:"+orgID+":%").Scan(&n); err != nil {
		t.Fatalf("count notices: %v", err)
	}
	return n
}

func cleanNotices(t *testing.T, db *database.Client, orgID string) {
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM iris_outbox WHERE dedup_key LIKE $1`, "billing_payment_failed:"+orgID+":%")
	})
}

func upgradeRetryMetric(t *testing.T, outcome string) float64 {
	t.Helper()
	return counterValue(t, metrics.BillingUpgradeRetries.WithLabelValues(outcome))
}

func mustBillingRow(t *testing.T, db *database.Client, orgID string) *database.OrganizationBilling {
	t.Helper()
	ob, err := db.GetOrganizationBilling(context.Background(), orgID)
	if err != nil || ob == nil {
		t.Fatalf("read billing: %v %v", ob, err)
	}
	return ob
}

// TestBillingWebhookUpgradeRetry_FailuresRetryThenGiveUp: the upgrade's first failed charge keeps the plan and the
// pending upgrade, schedules a retry a day later and tells the team once; each failed retry schedules the next and
// tells nobody; the fifth failed retry drops the upgrade, keeps the plan and tells nobody.
func TestBillingWebhookUpgradeRetry_FailuresRetryThenGiveUp(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(15*24*time.Hour)))
	cleanNotices(t, db, orgID)
	first := "tr_up0_" + orgID
	seedPendingUpgrade(t, db, orgID, 0, nil, first)
	failedAt := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	table := map[string]func(context.Context, string) (*mollie.Payment, error){first: upgradeCharge(orgID, first, "failed", failedAt)}
	for n := 1; n <= billing.UpgradeRetryLimit; n++ {
		id := fmt.Sprintf("tr_up%d_%s", n, orgID)
		table[id] = upgradeCharge(orgID, id, "failed", failedAt)
	}
	billing.SetMollieClientForTest(&mockMollie{getPayment: payments(table)})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)
	scheduled, givenUp := upgradeRetryMetric(t, metrics.UpgradeRetryScheduled), upgradeRetryMetric(t, metrics.UpgradeRetryGivenUp)
	skipped := counterValue(t, metrics.BillingDunningEmails.WithLabelValues(dunningSkippedRetry))

	if w := postWebhook(router, first); w.Code != http.StatusOK {
		t.Fatalf("first failure: code = %d (%s)", w.Code, w.Body.String())
	}
	ob := mustBillingRow(t, db, orgID)
	if ob.PlanID != "business" || ob.PageviewLimit != 100000 || ob.PendingPlanID != "business" || ob.PendingLimit != 250000 {
		t.Fatalf("after the first failure: plan %s/%d pending %s/%d; want the plan and the pending upgrade kept",
			ob.PlanID, ob.PageviewLimit, ob.PendingPlanID, ob.PendingLimit)
	}
	if ob.UpgradeRetries != 0 || ob.UpgradePaymentID != nil || ob.UpgradeRetryAt == nil || !ob.UpgradeRetryAt.Equal(failedAt.Add(24*time.Hour)) {
		t.Fatalf("after the first failure: retries %d, payment %q, retry_at %v; want the first retry due a day after the failure",
			ob.UpgradeRetries, upgradePaymentText(ob.UpgradePaymentID), ob.UpgradeRetryAt)
	}
	if n := paymentFailedNotices(t, db, orgID); n != 1 {
		t.Fatalf("notices after the first failure = %d, want 1", n)
	}

	for n := 1; n <= billing.UpgradeRetryLimit; n++ {
		id := fmt.Sprintf("tr_up%d_%s", n, orgID)
		// The billing pass charged retry n: claimed and its payment recorded (what ClaimUpgradeRetry and
		// RecordUpgradePayment leave).
		seedPendingUpgrade(t, db, orgID, n, nil, id)
		if w := postWebhook(router, id); w.Code != http.StatusOK {
			t.Fatalf("retry %d failure: code = %d (%s)", n, w.Code, w.Body.String())
		}
		if done, err := db.HasCompletedClaim(ctx, id); err != nil || !done {
			t.Errorf("retry %d: claim completed = %v (%v), want true", n, done, err)
		}
		ob = mustBillingRow(t, db, orgID)
		if n < billing.UpgradeRetryLimit {
			if ob.PendingLimit != 250000 || ob.UpgradeRetries != n || ob.UpgradeRetryAt == nil || ob.PlanID != "business" || ob.PageviewLimit != 100000 {
				t.Fatalf("after retry %d failed: pending %d retries %d retry_at %v plan %d; want the upgrade kept and retry %d scheduled",
					n, ob.PendingLimit, ob.UpgradeRetries, ob.UpgradeRetryAt, ob.PageviewLimit, n+1)
			}
		}
	}
	if ob.PendingPlanID != "" || ob.UpgradeRetries != 0 || ob.UpgradeRetryAt != nil || ob.UpgradePaymentID != nil {
		t.Errorf("after the fifth retry failed: pending %q retries %d retry_at %v payment %q; want the upgrade dropped and its retries cleared",
			ob.PendingPlanID, ob.UpgradeRetries, ob.UpgradeRetryAt, upgradePaymentText(ob.UpgradePaymentID))
	}
	if ob.PlanID != "business" || ob.PageviewLimit != 100000 || ob.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("plan %s/%d status %q after giving up; want the current plan kept, active", ob.PlanID, ob.PageviewLimit, ob.SubscriptionStatus)
	}
	if n := paymentFailedNotices(t, db, orgID); n != 1 {
		t.Errorf("notices after five failed retries = %d, want 1: the team is told at the first failure only", n)
	}
	if got := upgradeRetryMetric(t, metrics.UpgradeRetryScheduled) - scheduled; got != 5 {
		t.Errorf("scheduled counted %v, want 5 (the first failure and retries 1 to 4)", got)
	}
	if got := upgradeRetryMetric(t, metrics.UpgradeRetryGivenUp) - givenUp; got != 1 {
		t.Errorf("given_up counted %v, want 1", got)
	}
	if got := counterValue(t, metrics.BillingDunningEmails.WithLabelValues(dunningSkippedRetry)) - skipped; got != 5 {
		t.Errorf("skipped_retry counted %v, want 5: every failed retry sends nothing", got)
	}
}

// TestBillingWebhookUpgradeRetry_PaidRetryAppliesTheUpgrade: a retry that is paid applies the upgrade as a paid first
// charge does, and the retries end with it.
func TestBillingWebhookUpgradeRetry_PaidRetryAppliesTheUpgrade(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(10*24*time.Hour)))
	retry := "tr_up2_" + orgID
	seedPendingUpgrade(t, db, orgID, 2, nil, retry)
	mock := &mockMollie{getPayment: upgradeCharge(orgID, retry, "paid", time.Now().Add(-time.Minute))}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	paid := upgradeRetryMetric(t, metrics.UpgradeRetryPaid)

	if w := postWebhook(newWebhookRouter(db), retry); w.Code != http.StatusOK {
		t.Fatalf("paid retry: code = %d (%s)", w.Code, w.Body.String())
	}
	ob := mustBillingRow(t, db, orgID)
	if ob.PlanID != "business" || ob.PageviewLimit != 250000 || ob.PendingPlanID != "" || ob.BillingSubscriptionID != "sub_mock" {
		t.Errorf("after the paid retry: plan %s/%d pending %q subscription %q; want the upgrade applied on the new subscription",
			ob.PlanID, ob.PageviewLimit, ob.PendingPlanID, ob.BillingSubscriptionID)
	}
	if ob.UpgradeRetries != 0 || ob.UpgradeRetryAt != nil || ob.UpgradePaymentID != nil {
		t.Errorf("retry state after the paid retry: %d, %v, %q; want cleared with the upgrade", ob.UpgradeRetries, ob.UpgradeRetryAt, upgradePaymentText(ob.UpgradePaymentID))
	}
	if mirror, err := db.GetInvoiceMirrorByPaymentID(context.Background(), retry); err != nil || mirror == nil || mirror.TotalCents != 1550 {
		t.Errorf("invoice of the paid retry = %+v (%v), want 1550 booked", mirror, err)
	}
	if got := upgradeRetryMetric(t, metrics.UpgradeRetryPaid) - paid; got != 1 {
		t.Errorf("paid counted %v, want 1", got)
	}
}

// TestBillingWebhookUpgradeRetry_AFailureTheUpgradeDoesNotWaitOnChangesNothing: an earlier charge failing late, a
// charge for an upgrade that no longer stands, or one for another change, schedules nothing, clears nothing and tells
// nobody.
func TestBillingWebhookUpgradeRetry_AFailureTheUpgradeDoesNotWaitOnChangesNothing(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup func(orgID string)
		want  func(t *testing.T, ob *database.OrganizationBilling)
	}{
		{"an earlier charge, while the upgrade waits on a retry", func(orgID string) {
			seedPendingUpgrade(t, db, orgID, 1, nil, "tr_retry1_"+orgID)
		}, func(t *testing.T, ob *database.OrganizationBilling) {
			if ob.PendingLimit != 250000 || ob.UpgradeRetries != 1 || upgradePaymentText(ob.UpgradePaymentID) != "tr_retry1_"+ob.OrganizationID || ob.UpgradeRetryAt != nil {
				t.Errorf("row = pending %d retries %d payment %q retry_at %v; want it as it was", ob.PendingLimit, ob.UpgradeRetries, upgradePaymentText(ob.UpgradePaymentID), ob.UpgradeRetryAt)
			}
		}},
		{"no upgrade pending any more", func(orgID string) {}, func(t *testing.T, ob *database.OrganizationBilling) {
			if ob.PendingPlanID != "" || ob.UpgradeRetryAt != nil {
				t.Errorf("row = pending %q retry_at %v; want nothing scheduled", ob.PendingPlanID, ob.UpgradeRetryAt)
			}
		}},
		{"a scheduled downgrade is pending", func(orgID string) {
			if err := db.SetPendingPlanChange(ctx, orgID, "business", 50000, "month"); err != nil {
				t.Fatal(err)
			}
		}, func(t *testing.T, ob *database.OrganizationBilling) {
			if ob.PendingPlanID != "business" || ob.PendingLimit != 50000 || ob.UpgradeRetryAt != nil {
				t.Errorf("row = pending %s/%d retry_at %v; want the downgrade kept and nothing scheduled", ob.PendingPlanID, ob.PendingLimit, ob.UpgradeRetryAt)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(10*24*time.Hour)))
			cleanNotices(t, db, orgID)
			tc.setup(orgID)
			stale := "tr_stale_" + orgID
			billing.SetMollieClientForTest(&mockMollie{getPayment: upgradeCharge(orgID, stale, "failed", time.Now().Add(-time.Minute))})
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

			if w := postWebhook(newWebhookRouter(db), stale); w.Code != http.StatusOK {
				t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
			}
			if done, err := db.HasCompletedClaim(ctx, stale); err != nil || !done {
				t.Errorf("claim completed = %v (%v), want true", done, err)
			}
			if n := paymentFailedNotices(t, db, orgID); n != 0 {
				t.Errorf("notices = %d, want 0: no retry follows this failure", n)
			}
			tc.want(t, mustBillingRow(t, db, orgID))
		})
	}
}

// TestBillingWebhookUpgradeRetry_ARenewalInsideTheRetryWindowKeepsTheUpgradePending: a renewal paid while an upgrade
// waits on its charge renews the current plan, at the old subscription's price, and leaves the upgrade and its retry
// pending (the renewal used to apply the pending change, any pending change, so the team got the larger plan at the old
// price with the prorated amount never paid). A scheduled downgrade still applies at the renewal.
func TestBillingWebhookUpgradeRetry_ARenewalInsideTheRetryWindowKeepsTheUpgradePending(t *testing.T) {
	db := webhookTestDB(t)
	for _, tc := range []struct {
		name         string
		pendingLimit int64
		wantLimit    int64
		wantPending  bool
	}{
		{"an upgrade waiting on its charge", 250000, 100000, true},
		{"a scheduled downgrade", 50000, 50000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now()))
			retryAt := time.Now().Add(5 * time.Hour)
			if tc.pendingLimit == 250000 {
				seedPendingUpgrade(t, db, orgID, 1, &retryAt, "")
			} else if err := db.SetPendingPlanChange(context.Background(), orgID, "business", tc.pendingLimit, "month"); err != nil {
				t.Fatal(err)
			}
			renewal := "tr_renewal_" + orgID
			next := billing.ChargeDateFromTime(time.Now().AddDate(0, 1, 0))
			billing.SetMollieClientForTest(&mockMollie{
				getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
					p := &mollie.Payment{ID: renewal, Status: "paid", Amount: &mollie.Amount{Currency: "EUR", Value: "19.00"},
						Metadata: map[string]interface{}{"org_id": orgID}}
					p.SubscriptionID, p.CustomerID = "sub_wh", "cst_wh"
					paid := time.Now().Add(-time.Minute)
					p.PaidAt = &paid
					return p, nil
				},
				getSubscription: subscriptionCharging(1900, next),
			})
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

			if w := postWebhook(newWebhookRouter(db), renewal); w.Code != http.StatusOK {
				t.Fatalf("renewal: code = %d (%s)", w.Code, w.Body.String())
			}
			ob := mustBillingRow(t, db, orgID)
			if ob.PageviewLimit != tc.wantLimit || !ob.NextChargeOn.Equal(next) {
				t.Errorf("after the renewal: limit %d next %s; want %d, %s", ob.PageviewLimit, ob.NextChargeOn, tc.wantLimit, next)
			}
			if got := ob.PendingPlanID != ""; got != tc.wantPending {
				t.Errorf("pending after the renewal = %v (%s/%d), want %v", got, ob.PendingPlanID, ob.PendingLimit, tc.wantPending)
			}
			if tc.wantPending && (ob.UpgradeRetries != 1 || ob.UpgradeRetryAt == nil) {
				t.Errorf("retry after the renewal: %d, %v; want it kept", ob.UpgradeRetries, ob.UpgradeRetryAt)
			}
		})
	}
}

// TestBillingWebhookUpgradeRetry_ACureKeepsTheUpgradePending: the open amount paid late is the renewal that failed,
// so it renews the current plan as the renewal would, and an upgrade waiting on its charge stays pending.
func TestBillingWebhookUpgradeRetry_ACureKeepsTheUpgradePending(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(-2*24*time.Hour)))
	markPastDue(t, db, orgID, 2*24*time.Hour)
	retryAt := time.Now().Add(-time.Hour)
	seedPendingUpgrade(t, db, orgID, 2, &retryAt, "")
	cure := "tr_cure_up_" + orgID
	billing.SetMollieClientForTest(&mockMollie{getPayment: curePayment(orgID, cure, "mdt_cure", "19.00"),
		getSubscription: subscriptionCharging(1900, billing.ChargeDateFromTime(time.Now().Add(28*24*time.Hour)))})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), cure); w.Code != http.StatusOK {
		t.Fatalf("cure: code = %d (%s)", w.Code, w.Body.String())
	}
	ob := mustBillingRow(t, db, orgID)
	if ob.SubscriptionStatus != billingstate.StatusActive || ob.PageviewLimit != 100000 || ob.PendingLimit != 250000 || ob.UpgradeRetries != 2 {
		t.Errorf("after the cure: status %q limit %d pending %d retries %d; want active on the current plan, the upgrade still pending",
			ob.SubscriptionStatus, ob.PageviewLimit, ob.PendingLimit, ob.UpgradeRetries)
	}
}

// postPlanRequest drives ChangePlanHandler or CancelSubscriptionHandler for one workspace.
func postPlanRequest(orgID, path, body string, h gin.HandlerFunc) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", "00000000-0000-4000-8000-0000000000aa")
		c.Set("organizationID", orgID)
		c.Next()
	})
	router.POST(path, h)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// TestBillingChangePlan_UpgradeRecordsTheChargeItWaitsOn: the plan change charges the first prorated amount and records
// the payment the pending upgrade waits on (only its failure schedules a retry); the call is the one it always made (no
// mandate named). While the upgrade is pending, another change is refused.
func TestBillingChangePlan_UpgradeRecordsTheChargeItWaitsOn(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(15*24*time.Hour)))
	mock := &mockMollie{}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	cfg := &config.Config{PulseAppURL: "https://pulse.test", FrontendURL: "https://pulse.test"}
	h := ChangePlanHandler(db, cfg, nil, nil, func(string) {}, nil)

	if w := postPlanRequest(orgID, "/change-plan", `{"plan_id":"business","interval":"month","limit":250000}`, h); w.Code != http.StatusAccepted {
		t.Fatalf("upgrade: code = %d (%s), want 202", w.Code, w.Body.String())
	}
	if len(mock.recurringPayments) != 1 {
		t.Fatalf("charges = %d, want 1", len(mock.recurringPayments))
	}
	c := mock.recurringPayments[0]
	if c.mandateID != "" || c.description != billing.UpgradePaymentDescription("business") || c.metadata["type"] != billing.PaymentTypeProrationUpgrade || c.metadata["limit"] != "250000" {
		t.Errorf("first charge = %+v, want the call it always made: no mandate named, the upgrade's description and metadata", c)
	}
	ob := mustBillingRow(t, db, orgID)
	if ob.PendingLimit != 250000 || upgradePaymentText(ob.UpgradePaymentID) != "tr_mock_recurring" || ob.UpgradeRetries != 0 || ob.UpgradeRetryAt != nil {
		t.Errorf("after the upgrade request: pending %d, payment %q, retries %d, retry_at %v; want pending on tr_mock_recurring, no retry",
			ob.PendingLimit, upgradePaymentText(ob.UpgradePaymentID), ob.UpgradeRetries, ob.UpgradeRetryAt)
	}
	if ob.PageviewLimit != 100000 {
		t.Errorf("limit = %d before the charge is paid, want 100000: grant follows money", ob.PageviewLimit)
	}

	if w := postPlanRequest(orgID, "/change-plan", `{"plan_id":"business","interval":"month","limit":500000}`, h); w.Code != http.StatusConflict {
		t.Errorf("a second change while the upgrade is pending: code = %d, want 409", w.Code)
	}
	if len(mock.recurringPayments) != 1 {
		t.Errorf("charges after the refused change = %d, want 1", len(mock.recurringPayments))
	}
}

// TestBillingCancel_EndsTheUpgradeRetry: cancelling (at the period's end or at once) ends the pending upgrade and its
// retries, so the billing pass never charges for an upgrade the team walked away from.
func TestBillingCancel_EndsTheUpgradeRetry(t *testing.T) {
	db := webhookTestDB(t)
	for _, atPeriodEnd := range []bool{true, false} {
		t.Run(fmt.Sprintf("at_period_end=%v", atPeriodEnd), func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(15*24*time.Hour)))
			retryAt := time.Now().Add(-time.Hour)
			seedPendingUpgrade(t, db, orgID, 3, &retryAt, "")
			billing.SetMollieClientForTest(&mockMollie{})
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

			body := fmt.Sprintf(`{"at_period_end":%v}`, atPeriodEnd)
			if w := postPlanRequest(orgID, "/cancel", body, CancelSubscriptionHandler(db, nil)); w.Code != http.StatusOK {
				t.Fatalf("cancel: code = %d (%s)", w.Code, w.Body.String())
			}
			ob := mustBillingRow(t, db, orgID)
			if ob.PendingPlanID != "" || ob.UpgradeRetries != 0 || ob.UpgradeRetryAt != nil || ob.UpgradePaymentID != nil {
				t.Errorf("after the cancel: pending %q retries %d retry_at %v payment %q; want the upgrade and its retries ended",
					ob.PendingPlanID, ob.UpgradeRetries, ob.UpgradeRetryAt, upgradePaymentText(ob.UpgradePaymentID))
			}
		})
	}
}

type offerStub struct {
	offer *database.BillingOffer
	err   error
}

func (o offerStub) GetBillingOffer(context.Context, string) (*database.BillingOffer, error) {
	return o.offer, o.err
}

// TestRenewalPlanChange: a renewal (or a cure) applies a downgrade scheduled for it and never an upgrade waiting on its
// prorated charge, priced as the plan change priced it. No database.
//
// MUTATION CHECK: return the pending change whatever its timing, and "an upgrade waiting on its charge" fails.
func TestRenewalPlanChange(t *testing.T) {
	ctx := context.Background()
	row := func(pendingLimit int64, offerID string) *database.OrganizationBilling {
		return &database.OrganizationBilling{OrganizationID: "org-1", PlanID: "business", PageviewLimit: 100000, BillingInterval: "month",
			PendingPlanID: "business", PendingLimit: pendingLimit, PendingInterval: "month", AgreedOfferID: offerID}
	}
	if got, err := renewalPlanChange(ctx, offerStub{}, row(250000, "")); err != nil || got != (pendingPlanChange{}) {
		t.Errorf("an upgrade waiting on its charge: %+v (%v), want nothing applied", got, err)
	}
	if got, err := renewalPlanChange(ctx, offerStub{}, row(50000, "")); err != nil || got != (pendingPlanChange{PlanID: "business", Limit: 50000, Interval: "month"}) {
		t.Errorf("a scheduled downgrade: %+v (%v), want it applied", got, err)
	}
	// At an agreed renewal price above the bigger tier's list price, the same change is a downgrade and applies.
	if got, err := renewalPlanChange(ctx, offerStub{offer: &database.BillingOffer{RenewalPriceCents: 9900}}, row(250000, "off_1")); err != nil || got.PlanID != "business" {
		t.Errorf("below the agreed price: %+v (%v), want it applied", got, err)
	}
	if _, err := renewalPlanChange(ctx, offerStub{err: fmt.Errorf("down")}, row(250000, "off_1")); err == nil {
		t.Error("an unreadable offer must fail the renewal's claim, never guess the timing")
	}
	if got, err := renewalPlanChange(ctx, offerStub{}, &database.OrganizationBilling{PlanID: "business"}); err != nil || got != (pendingPlanChange{}) {
		t.Errorf("no pending change: %+v (%v)", got, err)
	}
	// A plan the price list does not hold: no timing, applied as before.
	legacy := row(250000, "")
	legacy.PlanID = "pioneer"
	if got, err := renewalPlanChange(ctx, offerStub{}, legacy); err != nil || got.PlanID != "business" {
		t.Errorf("an unpriced current plan: %+v (%v), want the change applied as before", got, err)
	}
}

// TestBillingWebhookUpgradeRetry_AFailedRenewalSchedulesNoUpgradeRetry: a failed renewal is not an upgrade charge. It
// moves the team to past_due as before and schedules no upgrade retry; an upgrade retry already scheduled stays as it
// was (the billing pass then waits while the team is past due). Mollie's subscription is live here (the mock's
// default), so Mollie retries the renewal and Pulse schedules no renewal try either (billing_renewal_retries_test.go).
func TestBillingWebhookUpgradeRetry_AFailedRenewalSchedulesNoUpgradeRetry(t *testing.T) {
	db := webhookTestDB(t)
	for _, withUpgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending_upgrade=%v", withUpgrade), func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now()))
			cleanNotices(t, db, orgID)
			retryAt := time.Now().Add(6 * time.Hour).UTC().Truncate(time.Second)
			if withUpgrade {
				seedPendingUpgrade(t, db, orgID, 2, &retryAt, "")
			}
			renewal := "tr_renewal_failed_" + orgID
			billing.SetMollieClientForTest(&mockMollie{getPayment: failedRenewal(orgID, renewal, time.Now().Add(-time.Minute))})
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

			if w := postWebhook(newWebhookRouter(db), renewal); w.Code != http.StatusOK {
				t.Fatalf("failed renewal: code = %d (%s)", w.Code, w.Body.String())
			}
			ob := mustBillingRow(t, db, orgID)
			if ob.SubscriptionStatus != billingstate.StatusPastDue {
				t.Errorf("status = %q, want past_due", ob.SubscriptionStatus)
			}
			if !withUpgrade && (ob.UpgradeRetryAt != nil || ob.UpgradeRetries != 0 || ob.UpgradePaymentID != nil) {
				t.Errorf("a failed renewal scheduled an upgrade retry: %d, %v, %q", ob.UpgradeRetries, ob.UpgradeRetryAt, upgradePaymentText(ob.UpgradePaymentID))
			}
			if billing.RenewalRetriesJoined(ob) {
				t.Errorf("a renewal try was scheduled while Mollie's subscription is live: %d, %v", ob.RenewalRetries, ob.RenewalRetryAt)
			}
			if withUpgrade && (ob.UpgradeRetries != 2 || ob.UpgradeRetryAt == nil || !ob.UpgradeRetryAt.Equal(retryAt) || ob.PendingLimit != 250000) {
				t.Errorf("the upgrade's retry after a failed renewal: %d, %v, pending %d; want it as it was",
					ob.UpgradeRetries, ob.UpgradeRetryAt, ob.PendingLimit)
			}
		})
	}
}

// upgradePaymentText is a row's upgrade_payment_id as a test message words it: the payment named, or "none" (nil).
func upgradePaymentText(p *string) string {
	if p == nil {
		return "none"
	}
	return *p
}
