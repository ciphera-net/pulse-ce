//go:build !community

// Reconciler tests. DB-backed (TEST_DATABASE_URL) — the invariant is a NOT EXISTS
// join, so a mocked store would return whatever it was told and prove nothing.
//
// ⚠️ RUN PACKAGES SERIALLY AGAINST A SHARED TEST DATABASE.
//
//	go test -p 1 ./internal/...        # local, one shared DB
//
// These are the first tests in this package to write organization_billing rows, and
// `go test ./internal/...` runs packages CONCURRENTLY. internal/database's
// TestCountOrgSubscriptionsByStatus asserts a before/after delta on a GLOBAL count
// by status, so a row inserted by this package mid-flight makes that delta wrong.
// Observed once as `active delta = 0, want 1; past_due delta = 2, want 1`, then not
// reproduced in three further runs — it is timing-dependent, not deterministic.
//
// CI is structurally immune and this is not a fix waiting to happen there:
// .woodpecker/test.yml runs ./internal/database/ and ./internal/jobs/ as SEPARATE,
// sequential commands, so the two never overlap. The hazard is local-only, and it
// belongs to any package that writes a row an aggregate test counts globally — not
// to the reconciler specifically.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ---------- fake Mollie ----------

type reconcileMollie struct {
	payments      map[string][]billing.MolliePaymentSummary
	schedules     map[string]billing.MollieSchedule
	listErr       error
	listedFor     []string
	getSubCalls   int
	listCallCount int
	// cancelled records every subscription the reconciler asked Mollie to cancel, and cancelErr is Mollie's answer.
	cancelled []string
	cancelErr error
}

func (m *reconcileMollie) CreateCustomer(context.Context, string, map[string]string) (string, error) {
	return "cst_x", nil
}
func (m *reconcileMollie) CreateFirstPayment(context.Context, string, int64, string, string, string, string, string, string, map[string]string) (string, string, error) {
	return "", "", nil
}
func (m *reconcileMollie) CreateRecurringPayment(context.Context, string, string, int64, string, string, map[string]string) (string, error) {
	return "", nil
}
func (m *reconcileMollie) GetPayment(context.Context, string) (*mollie.Payment, error) {
	return nil, nil
}
func (m *reconcileMollie) CancelPayment(context.Context, string) error {
	return nil
}
func (m *reconcileMollie) CreateSubscription(context.Context, string, int64, string, string, string) (string, error) {
	return "", nil
}
func (m *reconcileMollie) CreateSubscriptionWithStartDate(context.Context, string, int64, string, string, string, billing.ChargeDate) (billing.MollieSchedule, error) {
	return billing.MollieSchedule{}, nil
}
func (m *reconcileMollie) GetSubscription(_ context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
	m.getSubCalls++
	if s, ok := m.schedules[subscriptionID]; ok {
		return s, nil
	}
	return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active"}, nil
}
func (m *reconcileMollie) ListCustomerPayments(_ context.Context, customerID string, _ time.Time) ([]billing.MolliePaymentSummary, error) {
	m.listCallCount++
	m.listedFor = append(m.listedFor, customerID)
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.payments[customerID], nil
}
func (m *reconcileMollie) RefundPayment(context.Context, string, int64, string) (string, error) {
	return "re_mock", nil
}
func (m *reconcileMollie) ListPaymentRefunds(context.Context, string) ([]billing.MollieRefund, error) {
	return nil, nil
}
func (m *reconcileMollie) UpdateSubscription(context.Context, string, string, int64, string) error {
	return nil
}
func (m *reconcileMollie) SetSubscriptionMandate(context.Context, string, string, string) error {
	return nil
}
func (m *reconcileMollie) CancelSubscription(_ context.Context, _, subscriptionID string) error {
	m.cancelled = append(m.cancelled, subscriptionID)
	return m.cancelErr
}
func (m *reconcileMollie) GetMandateCardExpiry(context.Context, string, string) (*time.Time, error) {
	return nil, nil
}
func (m *reconcileMollie) GetMandate(context.Context, string, string) (billing.MollieMandate, error) {
	return billing.MollieMandate{}, errors.New("reconcileMollie: GetMandate not configured")
}

var _ billing.MollieAPI = (*reconcileMollie)(nil)

// ---------- helpers ----------

func reconcileWorker(t *testing.T, db *database.Client) *BillingLifecycleWorker {
	t.Helper()
	return &BillingLifecycleWorker{db: db, cfg: &config.Config{}}
}

var reconcileOrgCounter int

func reconcileOrgID(t *testing.T) string {
	t.Helper()
	reconcileOrgCounter++
	return fmt.Sprintf("00000000-0000-4000-b000-%012x", reconcileOrgCounter)
}

func seedReconcileOrg(t *testing.T, db *database.Client, orgID, customerID, subID, lastPaymentID, status string, next billingstate.ChargeDate) {
	t.Helper()
	ctx := context.Background()
	// 🔴 FIXED 26-09-2026 (PULSE-84 phase 1) — this wrote only `id`, which
	// migration 196's real organizations table refuses
	// (name/slug/created_at/updated_at are NOT NULL). This package runs only
	// against a fully-migrated database (no local stub), so the fix is not
	// optional. slug is set to the org's own id: trivially unique.
	if _, err := db.GetDB().ExecContext(ctx, `
		INSERT INTO organizations (id, name, slug, created_at, updated_at)
		VALUES ($1, 'Test Org', $2, NOW(), NOW()) ON CONFLICT DO NOTHING`, orgID, orgID); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	if _, err := db.GetDB().ExecContext(ctx, `
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id, billing_interval,
			 pageview_limit, subscription_status, last_payment_id, last_payment_at, next_charge_on)
		VALUES ($1, $2, $3, 'solo', 'month', 10000, $4, $5, NOW(), $6)`,
		orgID, customerID, subID, status, lastPaymentID, next); err != nil {
		t.Fatalf("seed billing: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM invoices WHERE org_id = $1`, orgID)
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM organizations WHERE id = $1`, orgID)
	})
}

func paidAtMollie(id string, paidAt time.Time) billing.MolliePaymentSummary {
	return billing.MolliePaymentSummary{
		ID: id, Status: "paid", PaidAt: paidAt,
		AmountValue: "8.47", AmountCurrency: "EUR", AmountCents: 847,
	}
}

// plainGaugeVal reads a non-Vec Gauge. The package's existing helpers cover
// CounterVec/GaugeVec; this is the same idiom (Write into a dto.Metric) so no
// test-only dependency is vendored — the repo deliberately does not vendor
// client_golang/testutil.
func plainGaugeVal(t *testing.T, g prometheus.Gauge) float64 {
	t.Helper()
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		t.Fatalf("write gauge: %v", err)
	}
	return m.GetGauge().GetValue()
}

// plainCounterVal reads a non-Vec Counter.
func plainCounterVal(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.(prometheus.Metric).Write(&m); err != nil {
		t.Fatalf("write counter: %v", err)
	}
	return m.GetCounter().GetValue()
}

// ---------- tier 2 ----------

// TestBillingReconcilerProviderFindsAPaymentWithNoLocalTrace is the case ONLY tier 2
// can catch.
//
// A webhook that exhausted its redeliveries during a Mollie outage writes neither a
// claim row nor a last_payment_id, so tier 1 — which reads local evidence — sees
// nothing at all. The money exists only in Mollie's books. This is why the two tiers
// are not redundant and why retiring either one reopens a blind spot.
func TestBillingReconcilerProviderFindsAPaymentWithNoLocalTrace(t *testing.T) {
	db := balanceSyncTestDB(t)
	ctx := context.Background()

	orgID := reconcileOrgID(t)
	// last_payment_id deliberately EMPTY: no local trace whatsoever.
	seedReconcileOrg(t, db, orgID, "cst_notrace", "", "", "active", billingstate.ChargeDate{})

	fake := &reconcileMollie{payments: map[string][]billing.MolliePaymentSummary{
		"cst_notrace": {paidAtMollie("tr_only_at_mollie", time.Now().Add(-24*time.Hour))},
	}}
	billing.SetMollieClientForTest(fake)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	w := reconcileWorker(t, db)

	// Tier 1 is blind to this by construction — assert that, so the two tiers'
	// division of labour is a tested claim rather than a comment.
	local, err := db.CountChargedButUnbooked(ctx)
	if err != nil {
		t.Fatalf("tier 1: %v", err)
	}
	w.reconcileProvider(ctx, time.Now())

	if got := gaugeVal(t, metrics.BillingPaymentsUnreconciled, "provider"); got < 1 {
		t.Errorf("provider gauge = %v, want >= 1 — a payment held only in Mollie's books went unseen", got)
	}
	after, _ := db.CountChargedButUnbooked(ctx)
	if after != local {
		t.Errorf("tier 1 moved (%d -> %d); it cannot see this case and must not pretend to", local, after)
	}
}

func TestBillingReconcilerProviderIgnoresBookedPayments(t *testing.T) {
	db := balanceSyncTestDB(t)
	ctx := context.Background()

	orgID := reconcileOrgID(t)
	seedReconcileOrg(t, db, orgID, "cst_booked2", "", "tr_booked_2", "active", billingstate.ChargeDate{})
	if err := db.UpsertInvoiceMirror(ctx, orgID, "tr_booked_2", 700, 147, 847, "EUR", "paid", "invoice",
		"BE", "domestic", billingstate.OdooSynced, nil, nil); err != nil {
		t.Fatalf("seed invoice: %v", err)
	}

	fake := &reconcileMollie{payments: map[string][]billing.MolliePaymentSummary{
		"cst_booked2": {paidAtMollie("tr_booked_2", time.Now().Add(-24*time.Hour))},
	}}
	billing.SetMollieClientForTest(fake)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	reconcileWorker(t, db).reconcileProvider(ctx, time.Now())

	if got := gaugeVal(t, metrics.BillingPaymentsUnreconciled, "provider"); got != 0 {
		t.Errorf("provider gauge = %v, want 0 — a fully booked payment must not be flagged", got)
	}
}

// TestBillingReconcilerIgnoresPaymentsThatWereNeverCaptured: only CAPTURED money
// needs an invoice.
//
// An open, failed, expired or canceled payment has nothing to mirror. Counting them
// would make the gauge permanently non-zero for any customer who ever abandoned a
// checkout — and a critical alert that is always firing is one nobody reads. Every
// other case in this file uses a paid fixture, so without this the status filter
// could be deleted and the suite would stay green.
func TestBillingReconcilerIgnoresPaymentsThatWereNeverCaptured(t *testing.T) {
	db := balanceSyncTestDB(t)
	ctx := context.Background()

	orgID := reconcileOrgID(t)
	seedReconcileOrg(t, db, orgID, "cst_unpaid", "", "", "active", billingstate.ChargeDate{})

	// None of these have an invoice mirror, and none of them should.
	fake := &reconcileMollie{payments: map[string][]billing.MolliePaymentSummary{
		"cst_unpaid": {
			{ID: "tr_open", Status: "open", AmountValue: "8.47", AmountCurrency: "EUR", AmountCents: 847},
			{ID: "tr_failed", Status: "failed", AmountValue: "8.47", AmountCurrency: "EUR", AmountCents: 847},
			{ID: "tr_expired", Status: "expired", AmountValue: "8.47", AmountCurrency: "EUR", AmountCents: 847},
			{ID: "tr_canceled", Status: "canceled", AmountValue: "8.47", AmountCurrency: "EUR", AmountCents: 847},
		},
	}}
	billing.SetMollieClientForTest(fake)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	reconcileWorker(t, db).reconcileProvider(ctx, time.Now())

	if got := gaugeVal(t, metrics.BillingPaymentsUnreconciled, "provider"); got != 0 {
		t.Errorf("provider gauge = %v, want 0 — money that was never captured has no invoice to be missing", got)
	}
}

// TestBillingReconcilerIgnoresZeroAmountPayments: an invoice mirrors captured money
// and exists to be a VAT document. €0.00 is not captured money and no document is
// owed for it — Mollie produces these for mandate verification and similar flows.
//
// 🔴 Found by the reconciler's own first live pass on staging (16-08-2026), which
// flagged tr_sgjZ2EGMaQf6Zp3n559UJ (0.00 EUR, org 2c1f74ec) — correct by the letter
// of the invariant and useless in practice. Left in, it would hold a CRITICAL alert
// non-zero forever over something nobody can act on. Every other payment in that
// same sweep matched its invoice, so the sweep was working; only the definition of
// "needs an invoice" was too wide.
func TestBillingReconcilerIgnoresZeroAmountPayments(t *testing.T) {
	db := balanceSyncTestDB(t)
	ctx := context.Background()

	orgID := reconcileOrgID(t)
	seedReconcileOrg(t, db, orgID, "cst_zero", "", "", "active", billingstate.ChargeDate{})

	fake := &reconcileMollie{payments: map[string][]billing.MolliePaymentSummary{
		"cst_zero": {
			// The staging shape: paid, no invoice, and no money.
			{ID: "tr_zero", Status: "paid", AmountValue: "0.00", AmountCurrency: "EUR", AmountCents: 0},
		},
	}}
	billing.SetMollieClientForTest(fake)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	reconcileWorker(t, db).reconcileProvider(ctx, time.Now())

	if got := gaugeVal(t, metrics.BillingPaymentsUnreconciled, "provider"); got != 0 {
		t.Errorf("provider gauge = %v, want 0 — a zero-amount payment has no money to invoice", got)
	}
}

// TestBillingReconcilerStillFlagsRealMoneyAlongsideZeroAmounts is the positive half.
// Without it, the zero-amount skip above could be widened to skip everything and the
// suite would still be green.
func TestBillingReconcilerStillFlagsRealMoneyAlongsideZeroAmounts(t *testing.T) {
	db := balanceSyncTestDB(t)
	ctx := context.Background()

	orgID := reconcileOrgID(t)
	seedReconcileOrg(t, db, orgID, "cst_mixed", "", "", "active", billingstate.ChargeDate{})

	fake := &reconcileMollie{payments: map[string][]billing.MolliePaymentSummary{
		"cst_mixed": {
			{ID: "tr_zero_mixed", Status: "paid", AmountValue: "0.00", AmountCurrency: "EUR", AmountCents: 0},
			paidAtMollie("tr_real_money", time.Now().Add(-24*time.Hour)),
		},
	}}
	billing.SetMollieClientForTest(fake)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	reconcileWorker(t, db).reconcileProvider(ctx, time.Now())

	if got := gaugeVal(t, metrics.BillingPaymentsUnreconciled, "provider"); got != 1 {
		t.Errorf("provider gauge = %v, want exactly 1 — the real payment must still be flagged beside the zero-amount one", got)
	}
}

// TestBillingReconcilerSweepsCanceledOrgsToo: the narrower-than-its-subject
// regression test. A canceled org's captured payment still needs an invoice.
func TestBillingReconcilerSweepsCanceledOrgsToo(t *testing.T) {
	db := balanceSyncTestDB(t)
	ctx := context.Background()

	orgID := reconcileOrgID(t)
	seedReconcileOrg(t, db, orgID, "cst_cancelled", "", "", "canceled", billingstate.ChargeDate{})

	fake := &reconcileMollie{payments: map[string][]billing.MolliePaymentSummary{
		"cst_cancelled": {paidAtMollie("tr_cancelled_unbooked", time.Now().Add(-48*time.Hour))},
	}}
	billing.SetMollieClientForTest(fake)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	reconcileWorker(t, db).reconcileProvider(ctx, time.Now())

	swept := false
	for _, c := range fake.listedFor {
		if c == "cst_cancelled" {
			swept = true
		}
	}
	if !swept {
		t.Error("a canceled org was never swept — its captured payment still needs an invoice")
	}
	if got := gaugeVal(t, metrics.BillingPaymentsUnreconciled, "provider"); got < 1 {
		t.Errorf("provider gauge = %v, want >= 1", got)
	}
}

// TestBillingReconcilerCountsWhatItCannotScan: production carries a CHARGEBEE-era
// billing_customer_id on pioneer org 2c1f74ec. Mollie cannot answer for it, so tier
// 2 genuinely cannot cover that org — but skipping silently would let the sweep
// report "0 unreconciled" for a subject it never looked at.
func TestBillingReconcilerCountsWhatItCannotScan(t *testing.T) {
	db := balanceSyncTestDB(t)
	ctx := context.Background()

	legacy := reconcileOrgID(t)
	seedReconcileOrg(t, db, legacy, "BTLiH9VHollYO19Zn", "BTca68VHolleO197M", "", "active", billingstate.ChargeDate{})

	fake := &reconcileMollie{}
	billing.SetMollieClientForTest(fake)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	reconcileWorker(t, db).reconcileProvider(ctx, time.Now())

	for _, c := range fake.listedFor {
		if c == "BTLiH9VHollYO19Zn" {
			t.Error("a Chargebee customer id was handed to Mollie — that is a category error, and it would log an error every hour forever")
		}
	}
	if got := plainGaugeVal(t, metrics.BillingReconcilerUnscannableCustomers); got < 1 {
		t.Errorf("unscannable gauge = %v, want >= 1 — the coverage gap must be a number, not an assumption", got)
	}
}

// TestBillingReconcilerHoldsTheGaugeOnAProviderError: a failed sweep must not
// publish a count. Writing 0 after failing to look would report "all reconciled" for
// a pass that reconciled nothing.
func TestBillingReconcilerHoldsTheGaugeOnAProviderError(t *testing.T) {
	db := balanceSyncTestDB(t)
	ctx := context.Background()

	orgID := reconcileOrgID(t)
	seedReconcileOrg(t, db, orgID, "cst_err", "", "", "active", billingstate.ChargeDate{})

	// Seed the gauge with a known non-zero value, then fail the sweep.
	metrics.BillingPaymentsUnreconciled.WithLabelValues("provider").Set(7)

	fake := &reconcileMollie{listErr: errors.New("mollie unreachable")}
	billing.SetMollieClientForTest(fake)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	reconcileWorker(t, db).reconcileProvider(ctx, time.Now())

	if got := gaugeVal(t, metrics.BillingPaymentsUnreconciled, "provider"); got != 7 {
		t.Errorf("provider gauge = %v, want the previous 7 held — a failed sweep must not be reported as a clean one", got)
	}
}

// ---------- schedule cache refresh ----------

func TestBillingReconcilerCorrectsScheduleDrift(t *testing.T) {
	db := balanceSyncTestDB(t)
	ctx := context.Background()

	stored := billingstate.NewChargeDate(2026, time.September, 15)
	molliesAnswer := billingstate.NewChargeDate(2026, time.September, 2)

	orgID := reconcileOrgID(t)
	seedReconcileOrg(t, db, orgID, "cst_drift", "sub_drift", "", "active", stored)

	fake := &reconcileMollie{schedules: map[string]billing.MollieSchedule{
		"sub_drift": {SubscriptionID: "sub_drift", Status: "active", NextChargeOn: molliesAnswer},
	}}
	billing.SetMollieClientForTest(fake)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	before := plainCounterVal(t, metrics.BillingScheduleCorrections)

	reconcileWorker(t, db).reconcileProvider(ctx, time.Now())

	// Repeated corrections mean a write path is bypassing the echo and computing a
	// schedule locally again — the defect D2 exists to close — so the correction
	// must be counted, not merely applied.
	if got := plainCounterVal(t, metrics.BillingScheduleCorrections); got != before+1 {
		t.Errorf("schedule corrections = %v, want %v", got, before+1)
	}

	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if !ob.NextChargeOn.Equal(molliesAnswer) {
		t.Errorf("next_charge_on = %v, want %v — Mollie is the authority and the column is its cache",
			ob.NextChargeOn, molliesAnswer)
	}
}

func TestBillingReconcilerLeavesAnAgreeingScheduleAlone(t *testing.T) {
	db := balanceSyncTestDB(t)
	ctx := context.Background()

	agreed := billingstate.NewChargeDate(2026, time.September, 15)
	orgID := reconcileOrgID(t)
	seedReconcileOrg(t, db, orgID, "cst_agree", "sub_agree", "", "active", agreed)

	fake := &reconcileMollie{schedules: map[string]billing.MollieSchedule{
		"sub_agree": {SubscriptionID: "sub_agree", Status: "active", NextChargeOn: agreed},
	}}
	billing.SetMollieClientForTest(fake)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	reconcileWorker(t, db).reconcileProvider(ctx, time.Now())

	ob, _ := db.GetOrganizationBilling(ctx, orgID)
	if ob == nil || !ob.NextChargeOn.Equal(agreed) {
		t.Errorf("an agreeing schedule was disturbed: %v", ob)
	}
}

// TestBillingReconcilerSkipsScheduleReadWithoutASubscription: a grant has no
// subscription at Mollie, and NULL next_charge_on is its correct state. Calling
// GetSubscription with an empty id would be an error every hour forever.
func TestBillingReconcilerSkipsScheduleReadWithoutASubscription(t *testing.T) {
	db := balanceSyncTestDB(t)
	ctx := context.Background()

	orgID := reconcileOrgID(t)
	seedReconcileOrg(t, db, orgID, "cst_grant2", "", "", "active", billingstate.ChargeDate{})

	fake := &reconcileMollie{}
	billing.SetMollieClientForTest(fake)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	reconcileWorker(t, db).reconcileProvider(ctx, time.Now())

	if fake.getSubCalls != 0 {
		t.Errorf("GetSubscription called %d times for an org with no subscription id", fake.getSubCalls)
	}
	ob, _ := db.GetOrganizationBilling(ctx, orgID)
	if ob == nil || !ob.NextChargeOn.IsZero() {
		t.Errorf("a grant's NULL schedule was overwritten: %v", ob)
	}
}
