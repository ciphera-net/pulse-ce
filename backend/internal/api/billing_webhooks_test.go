//go:build !community

package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/gin-gonic/gin"
)

// Webhook-dispatch tests drive MollieWebhookHandler end-to-end via httptest+gin
// (mirroring billing_handlers_test.go) with a mock MollieAPI swapped in through
// SetMollieClientForTest, and a real DB for the claim ledger + billing rows. Gated
// on TEST_DATABASE_URL, self-skipping when unset (same convention as the DB tests).

// ---------- Mock MollieAPI ----------

// mockMollie is a programmable MollieAPI double. Each function field, when set,
// overrides the default (a benign success). getPayment is the field the webhook
// envelope calls first; the rest back the individual handlers.
type mockMollie struct {
	getPayment                      func(ctx context.Context, id string) (*mollie.Payment, error)
	cancelPayment                   func(ctx context.Context, id string) error
	createSubscriptionWithStartDate func(ctx context.Context, customerID string, amountCents int64, interval, description, webhookURL string, startDate billing.ChargeDate) (billing.MollieSchedule, error)
	getSubscription                 func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error)
	listCustomerPayments            func(ctx context.Context, customerID string, since time.Time) ([]billing.MolliePaymentSummary, error)
	cancelSubscription              func(ctx context.Context, customerID, subscriptionID string) error
	setSubscriptionMandate          func(ctx context.Context, customerID, subscriptionID, mandateID string) error
	// mandateSets records each subscription the handler pointed at a mandate ("customer/subscription/mandate"),
	// successful calls only.
	mandateSets []string

	refundPayment      func(ctx context.Context, paymentID string, amountCents int64, description string) (string, error)
	listPaymentRefunds func(ctx context.Context, paymentID string) ([]billing.MollieRefund, error)
	refundCount        int
	refundedCents      int64

	subCreateCount int
	// proposedStart records the start date the handler PROPOSED to Mollie, so a
	// test can assert what was stored is the echo and not the proposal.
	proposedStart billing.ChargeDate
	// firstPaymentRedirectURL/CancelURL record what the checkout handler handed
	// Mollie, so the per-caller return-URL tests assert the real arguments.
	firstPaymentRedirectURL string
	firstPaymentCancelURL   string
	// firstPaymentWebhookURL and subscriptionWebhookURL record the webhookUrl the handlers handed
	// Mollie on the latest first payment and the latest subscription, so a test asserts which
	// origin the callback names.
	firstPaymentWebhookURL string
	subscriptionWebhookURL string
	// firstPaymentCount and the latest first payment's amount, currency, description and metadata, so the card-change
	// tests assert what the customer is asked to pay.
	firstPaymentCount       int
	firstPaymentAmountCents int64
	firstPaymentCurrency    string
	firstPaymentDescription string
	firstPaymentMetadata    map[string]string
	// firstPaymentID, when set, is the payment id CreateFirstPayment answers instead of "tr_mock".
	firstPaymentID *string
	// createRecurringPayment, when set, answers CreateRecurringPayment instead of "tr_mock_recurring";
	// recurringPayments records every one-off charge asked for (an upgrade's prorated charge).
	createRecurringPayment func(ctx context.Context, customerID, mandateID string, amountCents int64, description, webhookURL string, metadata map[string]string) (string, error)
	recurringPayments      []recurringPaymentCall
	// getMandate, when set, answers GetMandate; the default is Mollie's 410 for a mandate it no longer holds.
	getMandate func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error)
	// onFirstPayment, when set, runs as a checkout is created, before it is answered: a test reads the world at that
	// moment (the billing lock, the row).
	onFirstPayment func()
}

// recurringPaymentCall is one CreateRecurringPayment call as the mock received it.
type recurringPaymentCall struct {
	customerID, mandateID string
	amountCents           int64
	description           string
	metadata              map[string]string
}

func (m *mockMollie) CreateCustomer(ctx context.Context, name string, metadata map[string]string) (string, error) {
	return "cst_mock", nil
}
func (m *mockMollie) CreateFirstPayment(ctx context.Context, customerID string, amountCents int64, currency, description, method, redirectURL, cancelURL, webhookURL string, metadata map[string]string) (string, string, error) {
	if m.onFirstPayment != nil {
		m.onFirstPayment()
	}
	m.firstPaymentRedirectURL = redirectURL
	m.firstPaymentCancelURL = cancelURL
	m.firstPaymentWebhookURL = webhookURL
	m.firstPaymentCount++
	m.firstPaymentAmountCents = amountCents
	m.firstPaymentCurrency = currency
	m.firstPaymentDescription = description
	m.firstPaymentMetadata = metadata
	if m.firstPaymentID != nil {
		return "https://checkout.example/x", *m.firstPaymentID, nil
	}
	return "https://checkout.example/x", "tr_mock", nil
}
func (m *mockMollie) CreateRecurringPayment(ctx context.Context, customerID, mandateID string, amountCents int64, description, webhookURL string, metadata map[string]string) (string, error) {
	m.recurringPayments = append(m.recurringPayments, recurringPaymentCall{customerID, mandateID, amountCents, description, metadata})
	if m.createRecurringPayment != nil {
		return m.createRecurringPayment(ctx, customerID, mandateID, amountCents, description, webhookURL, metadata)
	}
	return "tr_mock_recurring", nil
}
func (m *mockMollie) GetPayment(ctx context.Context, id string) (*mollie.Payment, error) {
	if m.getPayment != nil {
		return m.getPayment(ctx, id)
	}
	return nil, errors.New("mockMollie: getPayment not configured")
}
func (m *mockMollie) CancelPayment(ctx context.Context, id string) error {
	if m.cancelPayment != nil {
		return m.cancelPayment(ctx, id)
	}
	return errors.New("mockMollie: cancelPayment not configured")
}
func (m *mockMollie) CreateSubscription(ctx context.Context, customerID string, amountCents int64, interval, description, webhookURL string) (string, error) {
	m.subCreateCount++
	return "sub_mock", nil
}
func (m *mockMollie) CreateSubscriptionWithStartDate(ctx context.Context, customerID string, amountCents int64, interval, description, webhookURL string, startDate billing.ChargeDate) (billing.MollieSchedule, error) {
	m.subCreateCount++
	m.proposedStart = startDate
	m.subscriptionWebhookURL = webhookURL
	if m.createSubscriptionWithStartDate != nil {
		return m.createSubscriptionWithStartDate(ctx, customerID, amountCents, interval, description, webhookURL, startDate)
	}
	return billing.MollieSchedule{SubscriptionID: "sub_mock", Status: "active", NextChargeOn: startDate}, nil
}
func (m *mockMollie) ListCustomerPayments(ctx context.Context, customerID string, since time.Time) ([]billing.MolliePaymentSummary, error) {
	if m.listCustomerPayments != nil {
		return m.listCustomerPayments(ctx, customerID, since)
	}
	return nil, nil
}
func (m *mockMollie) GetSubscription(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
	if m.getSubscription != nil {
		return m.getSubscription(ctx, customerID, subscriptionID)
	}
	return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active"}, nil
}

// refundPayment/listPaymentRefunds let a test drive the per-refund mirror path:
// what Mollie minted, and what it says exists on the payment afterwards.
func (m *mockMollie) RefundPayment(ctx context.Context, paymentID string, amountCents int64, description string) (string, error) {
	m.refundCount++
	m.refundedCents += amountCents
	if m.refundPayment != nil {
		return m.refundPayment(ctx, paymentID, amountCents, description)
	}
	return "re_mock", nil
}

func (m *mockMollie) ListPaymentRefunds(ctx context.Context, paymentID string) ([]billing.MollieRefund, error) {
	if m.listPaymentRefunds != nil {
		return m.listPaymentRefunds(ctx, paymentID)
	}
	return nil, nil
}
func (m *mockMollie) UpdateSubscription(ctx context.Context, customerID, subscriptionID string, amountCents int64, interval string) error {
	return nil
}
func (m *mockMollie) SetSubscriptionMandate(ctx context.Context, customerID, subscriptionID, mandateID string) error {
	if m.setSubscriptionMandate != nil {
		if err := m.setSubscriptionMandate(ctx, customerID, subscriptionID, mandateID); err != nil {
			return err
		}
	}
	m.mandateSets = append(m.mandateSets, customerID+"/"+subscriptionID+"/"+mandateID)
	return nil
}
func (m *mockMollie) CancelSubscription(ctx context.Context, customerID, subscriptionID string) error {
	if m.cancelSubscription != nil {
		return m.cancelSubscription(ctx, customerID, subscriptionID)
	}
	return nil
}

func (m *mockMollie) GetMandateCardExpiry(context.Context, string, string) (*time.Time, error) {
	return nil, nil
}

func (m *mockMollie) GetMandate(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
	if m.getMandate != nil {
		return m.getMandate(ctx, customerID, mandateID)
	}
	return billing.MollieMandate{}, &mollie.BaseError{Status: 410, Title: "Gone", Detail: "The mandate is no longer available"}
}

var _ billing.MollieAPI = (*mockMollie)(nil)

// ---------- Test harness ----------

func webhookTestDB(t *testing.T) *database.Client {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping webhook dispatch integration test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return database.NewClientFromDB(db)
}

var webhookOrgCounter int

func webhookOrgID(t *testing.T) string {
	t.Helper()
	webhookOrgCounter++
	return fmt.Sprintf("00000000-0000-4000-9000-%012x", webhookOrgCounter)
}

// seedWebhookBilling inserts a billing row and registers cleanup of its billing,
// invoice, and webhook-event rows.
func seedWebhookBilling(t *testing.T, db *database.Client, orgID, planID, status string, limit int64, nextChargeOn billing.ChargeDate) {
	t.Helper()
	ctx := context.Background()
	_, err := db.GetDB().ExecContext(ctx, `
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id, billing_interval,
			 pageview_limit, subscription_status, next_charge_on, billing_country, created_at, updated_at)
		VALUES ($1, 'cst_wh', 'sub_wh', $2, 'month', $3, $4, $5, 'BE', NOW(), NOW())`,
		orgID, planID, limit, status, nextChargeOn)
	if err != nil {
		t.Fatalf("seed webhook billing: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM invoices WHERE org_id = $1`, orgID)
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM billing_webhook_events WHERE org_id = $1`, orgID)
	})
}

// newWebhookRouter wires MollieWebhookHandler with nil optional collaborators
// (odoo/relay/sos/alerter) — the durable side effects no-op without them — and a
// no-op triggerSync.
func newWebhookRouter(db *database.Client) *gin.Engine {
	return newWebhookRouterFor(db, &config.Config{PulseAppURL: "https://pulse.test", FrontendURL: "https://pulse.test"})
}

// newWebhookRouterFor is newWebhookRouter with the caller's config, for a test whose subject is
// something the config decides.
func newWebhookRouterFor(db *database.Client, cfg *config.Config) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/webhooks/mollie", MollieWebhookHandler(db, cfg, nil, nil, nil, nil, func(string) {}, nil))
	return router
}

// postWebhook fires a form-encoded Mollie webhook (id=paymentID) at the router.
func postWebhook(router *gin.Engine, paymentID string) *httptest.ResponseRecorder {
	form := url.Values{}
	form.Set("id", paymentID)
	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/mollie", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// TestBillingCountersWarmedAtZero is the FIX 3 warming regression for the counters
// this package's init() pre-warms: pulse_billing_webhook_events_total (8×4),
// pulse_billing_payments_total (4×2), and pulse_billing_refunds_total (2×2). Each
// cell must EXIST from process start (init ran on package load) so the increase()>0
// rules (PulseBillingWebhookFailures, payment/refund panels) observe a 0→1 first
// event — a series born lazily at 1 is never caught by increase()>0. Read off
// DefaultGatherer so an unwarmed cell is a genuine absence, not one the assertion
// creates.
func TestBillingCountersWarmedAtZero(t *testing.T) {
	type cell struct {
		name   string
		labels map[string]string
	}
	var want []cell
	for _, et := range billingWebhookEventTypes {
		for _, oc := range billingWebhookOutcomes {
			want = append(want, cell{"pulse_billing_webhook_events_total", map[string]string{"event_type": et, "outcome": oc}})
		}
	}
	for _, k := range billingPaymentKinds {
		for _, oc := range billingPaymentOutcomes {
			want = append(want, cell{"pulse_billing_payments_total", map[string]string{"kind": k, "outcome": oc}})
		}
	}
	// 🔴 CROSS-PRODUCT since 02-09-2026. `origin` separates a refund pulse issued
	// from one made in the Mollie dashboard, and the DASHBOARD cell is the rare
	// one — so it is the one most likely to be born mid-flight at 1, which
	// `increase(...) > 0` can never see. Warming it is what makes
	// PulseBillingRefundUnreconciled able to catch the first refund nobody at
	// Ciphera issued.
	for _, k := range billingRefundKinds {
		for _, o := range billingRefundOrigins {
			want = append(want, cell{"pulse_billing_refunds_total", map[string]string{"kind": k, "origin": o}})
		}
	}

	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	// Index gathered series by name -> list of (labels,value).
	type sample struct {
		labels map[string]string
		value  float64
	}
	byName := map[string][]sample{}
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			ls := map[string]string{}
			for _, lp := range m.GetLabel() {
				ls[lp.GetName()] = lp.GetValue()
			}
			byName[mf.GetName()] = append(byName[mf.GetName()], sample{ls, m.GetCounter().GetValue()})
		}
	}

	for _, c := range want {
		found := false
		for _, s := range byName[c.name] {
			if len(s.labels) != len(c.labels) {
				continue
			}
			match := true
			for k, v := range c.labels {
				if s.labels[k] != v {
					match = false
					break
				}
			}
			if match {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s%v not warmed (series absent)", c.name, c.labels)
		}
	}
}

// webhookEventCount reads pulse_billing_webhook_events_total{event_type,outcome}.
func webhookEventCount(t *testing.T, eventType, outcome string) float64 {
	t.Helper()
	c, err := metrics.BillingWebhookEvents.GetMetricWithLabelValues(eventType, outcome)
	if err != nil {
		t.Fatalf("webhook events counter %q/%q: %v", eventType, outcome, err)
	}
	return counterValue(t, c)
}

// paymentCount reads pulse_billing_payments_total{kind,outcome}.
func paymentCount(t *testing.T, kind, outcome string) float64 {
	t.Helper()
	c, err := metrics.BillingPayments.GetMetricWithLabelValues(kind, outcome)
	if err != nil {
		t.Fatalf("payments counter %q/%q: %v", kind, outcome, err)
	}
	return counterValue(t, c)
}

// paymentAmount reads pulse_billing_payment_amount_cents_total{kind}.
func paymentAmount(t *testing.T, kind string) float64 {
	t.Helper()
	c, err := metrics.BillingPaymentAmountCents.GetMetricWithLabelValues(kind)
	if err != nil {
		t.Fatalf("payment amount counter %q: %v", kind, err)
	}
	return counterValue(t, c)
}

// paidFirstPayment builds a paid first-sequence payment carrying checkout metadata.
func paidFirstPayment(orgID, paymentID string) *mollie.Payment {
	p := &mollie.Payment{
		ID:     paymentID,
		Status: "paid",
		Amount: &mollie.Amount{Currency: "EUR", Value: "18.15"},
		Metadata: map[string]interface{}{
			"org_id":   orgID,
			"plan_id":  "business", // the one purchasable plan since 11-09-2026
			"interval": "month",
			"limit":    "100000",
			"country":  "BE",
		},
	}
	p.CustomerID = "cst_wh"
	p.MandateID = "mdt_wh"
	p.SequenceType = mollie.FirstSequence
	return p
}

// ---------- First payment: activation happens once ----------

func TestBillingWebhookFirstPayment_ActivatesOnce(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "free", "", 5000, billing.ChargeDate{})
	paymentID := "tr_first_" + orgID

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidFirstPayment(orgID, paymentID), nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	router := newWebhookRouter(db)

	// Snapshot the billing counters so the assertions test deltas, not absolute
	// values (other tests in the package touch the same global collectors).
	claimed0 := webhookEventCount(t, billingstate.EventFirstPayment, "claimed")
	completed0 := webhookEventCount(t, billingstate.EventFirstPayment, "completed")
	duplicate0 := webhookEventCount(t, billingstate.EventFirstPayment, "duplicate")
	payFirst0 := paymentCount(t, "first", "paid")
	amtFirst0 := paymentAmount(t, "first")

	// First delivery → activation applied, exactly one subscription created.
	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("first delivery: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("status = %q, want active", ob.SubscriptionStatus)
	}
	if ob.PlanID != "business" || ob.PageviewLimit != 100000 {
		t.Errorf("plan/limit = %q/%d, want business/100000", ob.PlanID, ob.PageviewLimit)
	}
	if mock.subCreateCount != 1 {
		t.Errorf("subscription created %d times, want 1", mock.subCreateCount)
	}

	// Paid first payment: one claimed, one completed, one payment paid, amount +1815
	// (18.15 EUR gross). No duplicate yet.
	if got := webhookEventCount(t, billingstate.EventFirstPayment, "claimed") - claimed0; got != 1 {
		t.Errorf("claimed delta = %v, want 1", got)
	}
	if got := webhookEventCount(t, billingstate.EventFirstPayment, "completed") - completed0; got != 1 {
		t.Errorf("completed delta = %v, want 1", got)
	}
	if got := paymentCount(t, "first", "paid") - payFirst0; got != 1 {
		t.Errorf("payments paid delta = %v, want 1", got)
	}
	if got := paymentAmount(t, "first") - amtFirst0; got != 1815 {
		t.Errorf("payment amount delta = %v cents, want 1815", got)
	}
	if got := webhookEventCount(t, billingstate.EventFirstPayment, "duplicate") - duplicate0; got != 0 {
		t.Errorf("duplicate delta after first delivery = %v, want 0", got)
	}

	// Duplicate delivery (at-least-once) → 200 no-op, still exactly one subscription.
	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("duplicate delivery: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	if mock.subCreateCount != 1 {
		t.Errorf("subscription created %d times after duplicate, want 1 (P1-2)", mock.subCreateCount)
	}

	// Redelivery of an already-handled event: exactly one duplicate, and the paid /
	// completed / amount counters must NOT advance again (no double-count of money).
	if got := webhookEventCount(t, billingstate.EventFirstPayment, "duplicate") - duplicate0; got != 1 {
		t.Errorf("duplicate delta after redelivery = %v, want 1", got)
	}
	if got := webhookEventCount(t, billingstate.EventFirstPayment, "completed") - completed0; got != 1 {
		t.Errorf("completed delta after redelivery = %v, want 1 (no double-count)", got)
	}
	if got := paymentCount(t, "first", "paid") - payFirst0; got != 1 {
		t.Errorf("payments paid delta after redelivery = %v, want 1 (no double-count)", got)
	}
	if got := paymentAmount(t, "first") - amtFirst0; got != 1815 {
		t.Errorf("payment amount delta after redelivery = %v cents, want 1815 (no double-count)", got)
	}
}

// The recurring subscription the first-payment webhook creates carries the Mollie webhook URL, and
// Mollie sends every renewal's webhook to it for the subscription's life: the configured base when
// there is one, PULSE_APP_URL's origin otherwise.
func TestBillingWebhookFirstPayment_SubscriptionWebhookURL(t *testing.T) {
	for _, tc := range []struct{ name, base, want string }{
		{"unset follows PULSE_APP_URL", "", "https://pulse.test/api/webhooks/mollie"},
		{"set replaces PULSE_APP_URL", "https://hooks.pulse.test", "https://hooks.pulse.test/api/webhooks/mollie"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := webhookTestDB(t)
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "free", "", 5000, billing.ChargeDate{})
			paymentID := "tr_first_" + orgID

			mock := &mockMollie{
				getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
					return paidFirstPayment(orgID, paymentID), nil
				},
			}
			billing.SetMollieClientForTest(mock)
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

			cfg := &config.Config{PulseAppURL: "https://pulse.test", FrontendURL: "https://pulse.test", MollieWebhookBaseURL: tc.base}
			if w := postWebhook(newWebhookRouterFor(db, cfg), paymentID); w.Code != http.StatusOK {
				t.Fatalf("delivery: code = %d, want 200 (body %s)", w.Code, w.Body.String())
			}
			if mock.subCreateCount != 1 {
				t.Fatalf("subscription created %d times, want 1", mock.subCreateCount)
			}
			if mock.subscriptionWebhookURL != tc.want {
				t.Errorf("subscription webhookUrl = %q, want %q", mock.subscriptionWebhookURL, tc.want)
			}
		})
	}
}

// ---------- Payment failure → past_due ----------

func TestBillingWebhookPaymentFailure_MovesToPastDue(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	paymentID := "tr_failed_" + orgID

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			p := &mollie.Payment{
				ID:       paymentID,
				Status:   "failed",
				Amount:   &mollie.Amount{Currency: "EUR", Value: "18.15"},
				Metadata: map[string]interface{}{"org_id": orgID},
			}
			p.SubscriptionID = "sub_wh" // a subscription renewal that failed
			return p, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	// A failed subscription renewal: the FAILURE webhook event is claimed and
	// processed (org → past_due), so the webhook outcome is completed, while the
	// money outcome is a failed renewal payment.
	claimed0 := webhookEventCount(t, billingstate.EventFailure, "claimed")
	completed0 := webhookEventCount(t, billingstate.EventFailure, "completed")
	failedPay0 := paymentCount(t, "renewal", "failed")
	paidPay0 := paymentCount(t, "renewal", "paid")

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("failure webhook: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.SubscriptionStatus != billingstate.StatusPastDue {
		t.Errorf("status = %q, want past_due", ob.SubscriptionStatus)
	}
	if ob.PaymentFailedAt == nil {
		t.Error("payment_failed_at not set")
	}
	// Entitlements kept during grace.
	// The seeded row is a RETIRED plan on purpose: a payment failure must not touch
	// what a legacy row was sold, and nothing on this path reads the catalog.
	if ob.PlanID != "solo" || ob.PageviewLimit != 100000 {
		t.Errorf("entitlements dropped on failure: %q/%d, want solo/100000", ob.PlanID, ob.PageviewLimit)
	}

	if got := webhookEventCount(t, billingstate.EventFailure, "claimed") - claimed0; got != 1 {
		t.Errorf("failure claimed delta = %v, want 1", got)
	}
	if got := webhookEventCount(t, billingstate.EventFailure, "completed") - completed0; got != 1 {
		t.Errorf("failure completed delta = %v, want 1", got)
	}
	if got := paymentCount(t, "renewal", "failed") - failedPay0; got != 1 {
		t.Errorf("renewal-failed payment delta = %v, want 1", got)
	}
	// A failed renewal must never register as a paid one.
	if got := paymentCount(t, "renewal", "paid") - paidPay0; got != 0 {
		t.Errorf("renewal-paid delta on failure = %v, want 0", got)
	}
}

// ---------- Chargeback detection ----------

func TestBillingWebhookChargeback_CancelsAndDropsToFree(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	paymentID := "tr_cb_" + orgID

	var canceled bool
	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			// A previously-paid payment now shows a chargeback amount — the dispatch
			// must treat it as a chargeback, not a fresh success.
			p := &mollie.Payment{
				ID:                paymentID,
				Status:            "paid",
				Amount:            &mollie.Amount{Currency: "EUR", Value: "18.15"},
				AmountChargedBack: &mollie.Amount{Currency: "EUR", Value: "18.15"},
				Metadata:          map[string]interface{}{"org_id": orgID},
			}
			p.SubscriptionID = "sub_wh"
			p.CustomerID = "cst_wh"
			return p, nil
		},
		cancelSubscription: func(ctx context.Context, customerID, subscriptionID string) error {
			canceled = true
			return nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("chargeback webhook: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	if !canceled {
		t.Error("chargeback did not cancel the Mollie subscription")
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.SubscriptionStatus != billingstate.StatusCanceled {
		t.Errorf("status = %q, want canceled", ob.SubscriptionStatus)
	}
	if ob.PlanID != freePlanID {
		t.Errorf("plan = %q, want %q (free)", ob.PlanID, freePlanID)
	}
}

// ---------- Envelope: transient GetPayment error → 500 ----------

func TestBillingWebhookGetPaymentTransientError_Returns500(t *testing.T) {
	db := webhookTestDB(t)
	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return nil, errors.New("mollie: 503 service unavailable")
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), "tr_transient"); w.Code != http.StatusInternalServerError {
		t.Fatalf("transient GetPayment failure: code = %d, want 500 (Mollie should retry)", w.Code)
	}
}

// ---------- Envelope: Mollie 404 → 200 (not ours / test residue) ----------

func TestBillingWebhookGetPaymentNotFound_Returns200(t *testing.T) {
	db := webhookTestDB(t)
	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return nil, errors.New("mollie get payment: 404 Not Found")
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), "tr_notours"); w.Code != http.StatusOK {
		t.Fatalf("Mollie 404: code = %d, want 200 (ack, not our payment)", w.Code)
	}
}

// ---------- Envelope: malformed amount rejected ----------

func TestBillingWebhookMalformedChargebackAmount_RefusesToRoute(t *testing.T) {
	// Ruled F-A23 (25-08): a garbage dispute amount REFUSES (500 → Mollie
	// redelivers), it does not fall through. The previous contract treated the
	// parse error as "no chargeback" and re-processed the payment as an
	// ordinary renewal — downgrading the most adversarial money event in the
	// file into a routine success path.
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	paymentID := "tr_badamt_" + orgID

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			p := &mollie.Payment{
				ID:                paymentID,
				Status:            "paid",
				Amount:            &mollie.Amount{Currency: "EUR", Value: "18.15"},
				AmountChargedBack: &mollie.Amount{Currency: "EUR", Value: "not-a-number"},
				Metadata:          map[string]interface{}{"org_id": orgID},
			}
			p.SubscriptionID = "sub_wh"
			p.CustomerID = "cst_wh"
			return p, nil
		},
		cancelSubscription: func(ctx context.Context, customerID, subscriptionID string) error {
			t.Error("malformed chargeback amount wrongly triggered a subscription cancel")
			return nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusInternalServerError {
		t.Fatalf("malformed dispute amount: code = %d, want 500 (refuse to route)", w.Code)
	}
	// Nothing changed: no chargeback downgrade, and no renewal processed either.
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("status = %q, want active (nothing routed)", ob.SubscriptionStatus)
	}
	if mirror, _ := db.GetInvoiceMirrorByPaymentID(ctx, paymentID); mirror != nil {
		t.Error("a refused delivery must not book an invoice mirror")
	}
}

// ---------- Mandate update acks through the ledger (F-A1) ----------

func TestBillingWebhookMandateUpdate_AcksThroughLedger(t *testing.T) {
	// handleMandateUpdate was the ONE handler whose 200 never touched the claim
	// ledger, so every routine payment-method update fired the ack contract's
	// `unattributed` CRITICAL — training the 15-08 incident detector into noise.
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	paymentID := "tr_mandate_" + orgID

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			p := &mollie.Payment{
				ID:       paymentID,
				Status:   "paid",
				Amount:   &mollie.Amount{Currency: "EUR", Value: "0.00"},
				Metadata: map[string]interface{}{"org_id": orgID, "type": "mandate_update"},
			}
			p.CustomerID = "cst_wh"
			p.MandateID = "mdt_updated"
			return p, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)

	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("mandate update: code = %d, want 200", w.Code)
	}
	// The mandate persisted AND the 2xx is attributable: the claim ledger holds
	// a completed claim, which is what routes recordAck to `ledger_done`.
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.BillingMandateID != "mdt_updated" {
		t.Errorf("mandate = %q, want mdt_updated", ob.BillingMandateID)
	}
	// The subscription now charges the new card (Mollie would otherwise pick any valid mandate).
	if len(mock.mandateSets) != 1 || mock.mandateSets[0] != "cst_wh/sub_wh/mdt_updated" {
		t.Errorf("subscription pointed at %v, want [cst_wh/sub_wh/mdt_updated]", mock.mandateSets)
	}
	done, err := db.HasCompletedClaim(ctx, paymentID)
	if err != nil {
		t.Fatalf("read claim ledger: %v", err)
	}
	if !done {
		t.Error("mandate update acked 200 with NO completed claim — the unattributed door (the F-A1 false CRITICAL)")
	}
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM billing_webhook_events WHERE payment_id = $1`, paymentID)
	})

	// A redelivery is a clean duplicate: 200, mandate unchanged, Mollie not called again.
	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("mandate update redelivery: code = %d, want 200", w.Code)
	}
	if len(mock.mandateSets) != 1 {
		t.Errorf("a duplicate delivery must not call Mollie again: %v", mock.mandateSets)
	}
}

// mandateUpdatePayment is a paid card-change payment as Mollie returns it.
func mandateUpdatePayment(orgID, paymentID, mandateID string) func(ctx context.Context, id string) (*mollie.Payment, error) {
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		p := &mollie.Payment{
			ID:       paymentID,
			Status:   "paid",
			Amount:   &mollie.Amount{Currency: "EUR", Value: "0.00"},
			Metadata: map[string]interface{}{"org_id": orgID, "type": "mandate_update"},
		}
		p.CustomerID = "cst_wh"
		p.MandateID = mandateID
		return p, nil
	}
}

// TestBillingWebhookMandateUpdate_MollieDownRetriesBoth: a passing Mollie failure while moving the subscription fails
// the claim and stores nothing, so Mollie's redelivery does both; the card is never stored with the subscription
// still on the old one.
func TestBillingWebhookMandateUpdate_MollieDownRetriesBoth(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusPastDue, 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	paymentID := "tr_mandate_down_" + orgID
	down := true
	mock := &mockMollie{
		getPayment: mandateUpdatePayment(orgID, paymentID, "mdt_new"),
		setSubscriptionMandate: func(ctx context.Context, customerID, subscriptionID, mandateID string) error {
			if down {
				return errors.New("connection reset by peer")
			}
			return nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)

	if w := postWebhook(router, paymentID); w.Code != http.StatusInternalServerError {
		t.Fatalf("Mollie down: code = %d, want 500 (so Mollie redelivers)", w.Code)
	}
	if ob, _ := db.GetOrganizationBilling(ctx, orgID); ob == nil || ob.BillingMandateID == "mdt_new" {
		t.Fatalf("the card must not be stored while the subscription still charges the old one: %+v", ob)
	}
	down = false
	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("redelivery: code = %d, want 200", w.Code)
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil || ob.BillingMandateID != "mdt_new" {
		t.Fatalf("after the redelivery the card is stored: %+v %v", ob, err)
	}
	if len(mock.mandateSets) != 1 || mock.mandateSets[0] != "cst_wh/sub_wh/mdt_new" {
		t.Errorf("subscription pointed at %v", mock.mandateSets)
	}
}

// TestBillingWebhookMandateUpdate_RefusalStillStoresTheCard: a structured Mollie refusal (a 422) will not change on a
// retry, so the card is stored and the delivery acknowledged; a canceled subscription is not asked at all.
func TestBillingWebhookMandateUpdate_RefusalStillStoresTheCard(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name, status string
		refuse       bool
		wantCalls    int
	}{
		{"refused", billingstate.StatusActive, true, 0},
		{"canceled_not_asked", billingstate.StatusCanceled, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "solo", tc.status, 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
			paymentID := "tr_mandate_" + tc.name + "_" + orgID
			asked := 0
			mock := &mockMollie{
				getPayment: mandateUpdatePayment(orgID, paymentID, "mdt_"+tc.name),
				setSubscriptionMandate: func(ctx context.Context, customerID, subscriptionID, mandateID string) error {
					asked++
					if tc.refuse {
						return &mollie.BaseError{Status: 422, Title: "Unprocessable Entity", Detail: "The mandate is invalid"}
					}
					return nil
				},
			}
			billing.SetMollieClientForTest(mock)
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
			router := newWebhookRouter(db)

			if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
				t.Fatalf("code = %d, want 200", w.Code)
			}
			ob, err := db.GetOrganizationBilling(ctx, orgID)
			if err != nil || ob == nil || ob.BillingMandateID != "mdt_"+tc.name {
				t.Fatalf("the card is stored: %+v %v", ob, err)
			}
			if len(mock.mandateSets) != tc.wantCalls {
				t.Errorf("successful moves %v, want %d", mock.mandateSets, tc.wantCalls)
			}
			if tc.status == billingstate.StatusCanceled && asked != 0 {
				t.Errorf("a canceled subscription must not be sent to Mollie (asked %d times)", asked)
			}
		})
	}
}

// ---------- Renewal mirror derives from the CAPTURED amount (F-A2/F-A22) ----------

func TestBillingWebhookRenewal_MirrorDerivesFromCapturedAmount(t *testing.T) {
	// A LEGACY plan id with no catalog price: the old shape read the deprecated
	// 0-sentinel catalog lookup and booked a €0.00 net/VAT mirror against the
	// real €8.47 charge. The mirror must split the CAPTURED gross at the
	// destination rate (BE domestic 21%: 847 = 700 + 147), never read a catalog.
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "pioneer", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	paymentID := "tr_renewlegacy_" + orgID

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			p := &mollie.Payment{
				ID:       paymentID,
				Status:   "paid",
				Amount:   &mollie.Amount{Currency: "EUR", Value: "8.47"},
				Metadata: map[string]interface{}{"org_id": orgID},
			}
			p.SubscriptionID = "sub_wh"
			p.CustomerID = "cst_wh"
			now := time.Now()
			p.PaidAt = &now
			return p, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("legacy-plan renewal: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	mirror, err := db.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil || mirror == nil {
		t.Fatalf("mirror lookup: mirror=%v err=%v", mirror, err)
	}
	if mirror.TotalCents != 847 {
		t.Errorf("mirror total = %d, want 847 (the captured gross)", mirror.TotalCents)
	}
	if mirror.AmountCents != 700 || mirror.VATCents != 147 {
		t.Errorf("mirror net/VAT = %d/%d, want 700/147 — catalog-derived €0 against a real charge is the F-A22 defect", mirror.AmountCents, mirror.VATCents)
	}
	if mirror.AmountCents+mirror.VATCents != mirror.TotalCents {
		t.Errorf("net+VAT = %d ≠ total %d (F-A2: the invariant every mirror must hold)", mirror.AmountCents+mirror.VATCents, mirror.TotalCents)
	}
	if mirror.Currency != "EUR" {
		t.Errorf("currency = %q, want the payment's own EUR", mirror.Currency)
	}
}

// ---------- Service period persisted on charge invoice mirrors (§4) ----------

// TestBillingWebhookFirstPayment_PersistsServicePeriod asserts the first-payment
// charge writes a non-NULL service period on the invoice mirror row (deferred
// revenue, §4) running roughly one interval forward.
func TestBillingWebhookFirstPayment_PersistsServicePeriod(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "free", "", 5000, billing.ChargeDate{})
	paymentID := "tr_period_" + orgID

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidFirstPayment(orgID, paymentID), nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	before := time.Now()
	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("first payment: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	after := time.Now()

	m, err := db.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil || m == nil {
		t.Fatalf("get invoice mirror: %v (mirror %v)", err, m)
	}
	if m.PeriodStart == nil || m.PeriodEnd == nil {
		t.Fatalf("service period not persisted: start=%v end=%v", m.PeriodStart, m.PeriodEnd)
	}
	// periodStart is the charge instant; periodEnd is one month out (interval=month).
	if m.PeriodStart.Before(before.Add(-time.Minute)) || m.PeriodStart.After(after.Add(time.Minute)) {
		t.Errorf("period_start = %v, want ~now (%v..%v)", m.PeriodStart, before, after)
	}
	if !m.PeriodEnd.After(*m.PeriodStart) {
		t.Errorf("period_end (%v) not after period_start (%v)", m.PeriodEnd, m.PeriodStart)
	}
	// One monthly interval ≈ 28-31 days forward.
	gap := m.PeriodEnd.Sub(*m.PeriodStart)
	if gap < 27*24*time.Hour || gap > 32*24*time.Hour {
		t.Errorf("period length = %v, want ~1 month", gap)
	}
}

// ---------- Refund-in pins VAT scenario to the original invoice (§5) ----------

// seedInvoiceMirror inserts a paid invoice mirror row keyed on providerPaymentID so
// the refund/downgrade scenario-pin lookups can resolve the original invoice.
func seedInvoiceMirror(t *testing.T, db *database.Client, orgID, providerPaymentID, country, vatScenario string) {
	t.Helper()
	ctx := context.Background()
	if err := db.UpsertInvoiceMirror(ctx, orgID, providerPaymentID,
		1500, 315, 1815, "EUR", "paid", "invoice", country, vatScenario,
		billingstate.OdooSynced, nil, nil); err != nil {
		t.Fatalf("seed invoice mirror: %v", err)
	}
}

// paidRefundedPayment builds a paid payment carrying a refund (manual dashboard
// refund) that no local credit note yet matches — the refund-in path.
func paidRefundedPayment(orgID, paymentID string) *mollie.Payment {
	p := &mollie.Payment{
		ID:             paymentID,
		Status:         "paid",
		Amount:         &mollie.Amount{Currency: "EUR", Value: "18.15"},
		AmountRefunded: &mollie.Amount{Currency: "EUR", Value: "18.15"},
		Metadata:       map[string]interface{}{"org_id": orgID},
	}
	p.CustomerID = "cst_wh"
	return p
}

// oneRefund is what Mollie reports for a payment refunded exactly once.
//
// The refund-in path now enumerates REFUNDS rather than reading the payment's
// cumulative amountRefunded, because a payment can be refunded many times and
// only the refund id identifies one of them. A test that supplies no refund list
// is a test where Mollie says nothing was refunded.
func oneRefund(paymentID, refundID, value string, cents int64) func(context.Context, string) ([]billing.MollieRefund, error) {
	return func(context.Context, string) ([]billing.MollieRefund, error) {
		return []billing.MollieRefund{{
			ID: refundID, PaymentID: paymentID, Status: "refunded",
			AmountCents: cents, CreatedAt: time.Now(),
		}}, nil
	}
}

// TestBillingWebhookRefundIn_PinsScenarioFromOriginalInvoice asserts a manual
// refund's credit note inherits the ORIGINAL invoice's VAT scenario + country
// (§5), NOT a live recompute. The org is seeded EU (NL) with a VAT id; the original
// invoice booked eu_reverse_charge. The pinned credit note must carry
// eu_reverse_charge — a recompute (which would also hit VIES) would yield domestic.
func TestBillingWebhookRefundIn_PinsScenarioFromOriginalInvoice(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	// Move the org to NL + a VAT id: a live recompute here would call VIES and, on
	// rejection, downgrade to domestic. Pinning must ignore both.
	if _, err := db.GetDB().ExecContext(ctx,
		`UPDATE organization_billing SET billing_country='NL', vat_id='NL123456789B01' WHERE organization_id=$1`, orgID); err != nil {
		t.Fatalf("set org NL+vat: %v", err)
	}
	paymentID := "tr_refundpin_" + orgID
	seedInvoiceMirror(t, db, orgID, paymentID, "NL", "eu_reverse_charge")

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRefundedPayment(orgID, paymentID), nil
		},
		listPaymentRefunds: oneRefund(paymentID, "re_pin", "18.15", 1815),
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("refund-in: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}

	cn, err := db.GetInvoiceMirrorByPaymentID(ctx, "refund_in_re_pin")
	if err != nil || cn == nil {
		t.Fatalf("get credit note mirror: %v (cn %v)", err, cn)
	}
	if cn.DocumentType != "credit_note" {
		t.Errorf("document_type = %q, want credit_note", cn.DocumentType)
	}
	if cn.VATScenario != "eu_reverse_charge" {
		t.Errorf("credit note vat_scenario = %q, want eu_reverse_charge (pinned from original)", cn.VATScenario)
	}
	if cn.BillingCountry != "NL" {
		t.Errorf("credit note billing_country = %q, want NL (pinned from original)", cn.BillingCountry)
	}
	// eu_reverse_charge → 0% VAT, so the whole gross is the net; vat_cents == 0.
	if cn.VATCents != 0 {
		t.Errorf("credit note vat_cents = %d, want 0 (reverse charge)", cn.VATCents)
	}
	if cn.TotalCents != -1815 {
		t.Errorf("credit note total_cents = %d, want -1815", cn.TotalCents)
	}
}

// TestBillingWebhookRefundIn_FallsBackKeepsStoredVATScenario asserts that when no
// original invoice mirror exists to pin from, the refund-in credit note recomputes
// the scenario WITHOUT a VIES call but FROM the org's stored (checkout-validated)
// VAT id: an NL org with a VAT id keeps eu_reverse_charge rather than silently
// degrading to domestic 21%, and the path never blocks on network.
func TestBillingWebhookRefundIn_FallsBackKeepsStoredVATScenario(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	if _, err := db.GetDB().ExecContext(ctx,
		`UPDATE organization_billing SET billing_country='NL', vat_id='NL123456789B01' WHERE organization_id=$1`, orgID); err != nil {
		t.Fatalf("set org NL+vat: %v", err)
	}
	paymentID := "tr_refundfallback_" + orgID
	// Deliberately DO NOT seed an original invoice mirror for paymentID.

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRefundedPayment(orgID, paymentID), nil
		},
		listPaymentRefunds: oneRefund(paymentID, "re_fallback", "18.15", 1815),
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("refund-in fallback: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}

	cn, err := db.GetInvoiceMirrorByPaymentID(ctx, "refund_in_re_fallback")
	if err != nil || cn == nil {
		t.Fatalf("get credit note mirror: %v (cn %v)", err, cn)
	}
	if cn.VATScenario != "eu_reverse_charge" {
		t.Errorf("fallback credit note vat_scenario = %q, want eu_reverse_charge (recomputed from stored VAT id, no VIES downgrade)", cn.VATScenario)
	}
	if cn.BillingCountry != "NL" {
		t.Errorf("fallback credit note billing_country = %q, want NL", cn.BillingCountry)
	}
}

// TestBillingWebhookRefundIn_FallsBackToDomesticWhenNoVATID asserts that the same
// no-original-mirror fallback still degrades to domestic for an org with NO stored
// VAT id — the stored-VAT-id trust must not manufacture a reverse charge out of
// nothing.
func TestBillingWebhookRefundIn_FallsBackToDomesticWhenNoVATID(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	if _, err := db.GetDB().ExecContext(ctx,
		`UPDATE organization_billing SET billing_country='NL', vat_id='' WHERE organization_id=$1`, orgID); err != nil {
		t.Fatalf("set org NL, no vat: %v", err)
	}
	paymentID := "tr_refundfallbacknovat_" + orgID
	// Deliberately DO NOT seed an original invoice mirror for paymentID.

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRefundedPayment(orgID, paymentID), nil
		},
		listPaymentRefunds: oneRefund(paymentID, "re_fallbacknovat", "18.15", 1815),
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("refund-in fallback (no vat): code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}

	cn, err := db.GetInvoiceMirrorByPaymentID(ctx, "refund_in_re_fallbacknovat")
	if err != nil || cn == nil {
		t.Fatalf("get credit note mirror: %v (cn %v)", err, cn)
	}
	if cn.VATScenario != "domestic" {
		t.Errorf("no-vat fallback credit note vat_scenario = %q, want domestic (no VAT id → no reverse charge)", cn.VATScenario)
	}
	if cn.BillingCountry != "NL" {
		t.Errorf("no-vat fallback credit note billing_country = %q, want NL", cn.BillingCountry)
	}
}

// ---------- Envelope: missing payment id → 200 ----------

func TestBillingWebhookNoPaymentID_Returns200(t *testing.T) {
	db := webhookTestDB(t)
	// No Mollie client needed; the handler returns before calling GetPayment.
	billing.SetMollieClientForTest(&mockMollie{})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/mollie", strings.NewReader(""))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	newWebhookRouter(db).ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("empty webhook: code = %d, want 200", w.Code)
	}
}
