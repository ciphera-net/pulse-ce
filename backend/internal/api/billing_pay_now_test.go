//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// POST /api/billing/pay-now's every branch, with Mollie faked at its client boundary (mockMollie) and the billing row in
// a store that keeps the statements' compare-and-set rules (payNowFakeStore). No database: the statements themselves are
// TestBillingPayNow* in internal/database, and the webhook restoring the plan from a Pay now is
// TestBillingWebhookPayNow_* here, against Postgres.

// payNowFakeStore is payNowStore over one team's billing row held in memory, with the database statements' conditions.
type payNowFakeStore struct {
	mu   sync.Mutex // the team's billing lock
	rmu  sync.Mutex // the row
	row  database.OrganizationBilling
	none bool // no billing row at all

	unbooked     map[string]bool // paid payment ids with no invoice mirror
	claims       int
	records      []string
	releases     int
	ends         []string
	refreshes    []int64
	retries      []string // Mollie's own retries recorded on the row (RecordMollieRetryPayment)
	methodUpdate string
	audits       []map[string]interface{}
	auditActions []string
	failClaim    error
}

func (s *payNowFakeStore) WithBillingLock(ctx context.Context, orgID string, fn func(ctx context.Context) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fn(ctx)
}

func (s *payNowFakeStore) GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if s.none {
		return nil, nil
	}
	ob := s.row
	return &ob, nil
}

func (s *payNowFakeStore) RefreshOpenAmount(ctx context.Context, orgID string, failedAt time.Time, cents int64, currency string) (bool, error) {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if s.row.PaymentFailedAt == nil || !s.row.PaymentFailedAt.Equal(failedAt) || s.row.SubscriptionStatus != billingstate.StatusPastDue {
		return false, nil
	}
	if s.row.OpenAmountCents != nil && *s.row.OpenAmountCents == cents && s.row.OpenAmountCurrency == currency {
		return false, nil
	}
	s.row.OpenAmountCents, s.row.OpenAmountCurrency = &cents, currency
	s.refreshes = append(s.refreshes, cents)
	return true, nil
}

// RecordMollieRetryPayment keeps database.RecordMollieRetryPayment's conditions.
func (s *payNowFakeStore) RecordMollieRetryPayment(ctx context.Context, orgID string, failedAt time.Time, paymentID string) (bool, error) {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	r := &s.row
	if r.SubscriptionStatus != billingstate.StatusPastDue || r.PaymentFailedAt == nil || !r.PaymentFailedAt.Equal(failedAt) ||
		r.MollieRetryPaymentID == paymentID {
		return false, nil
	}
	r.MollieRetryPaymentID = paymentID
	s.retries = append(s.retries, paymentID)
	return true, nil
}

// ClaimPayNow keeps database.ClaimPayNow's conditions.
func (s *payNowFakeStore) ClaimPayNow(ctx context.Context, c database.PayNowClaim) (bool, error) {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if s.failClaim != nil {
		return false, s.failClaim
	}
	r := &s.row
	if r.SubscriptionStatus != billingstate.StatusPastDue || r.PaymentFailedAt == nil || !r.PaymentFailedAt.Equal(c.FailedAt) ||
		r.CancelAtPeriodEnd || r.PayNowPaymentID != "" || (r.PayNowStartedAt != nil && r.PayNowStartedAt.After(c.StaleBefore)) ||
		r.RenewalRetryPaymentID != "" || r.RenewalRetryClaimedAt != nil {
		return false, nil
	}
	at := c.Now
	r.PayNowStartedAt, r.PayNowPaymentID = &at, ""
	s.claims++
	return true, nil
}

func (s *payNowFakeStore) RecordPayNowPayment(ctx context.Context, orgID string, startedAt time.Time, paymentID string) (bool, error) {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	r := &s.row
	if r.PayNowStartedAt == nil || !r.PayNowStartedAt.Equal(startedAt) || r.PayNowPaymentID != "" {
		return false, nil
	}
	r.PayNowPaymentID = paymentID
	s.records = append(s.records, paymentID)
	return true, nil
}

func (s *payNowFakeStore) ReleasePayNow(ctx context.Context, orgID string, startedAt time.Time) (bool, error) {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	r := &s.row
	if r.PayNowStartedAt == nil || !r.PayNowStartedAt.Equal(startedAt) || r.PayNowPaymentID != "" {
		return false, nil
	}
	r.PayNowStartedAt = nil
	s.releases++
	return true, nil
}

func (s *payNowFakeStore) EndPayNow(ctx context.Context, orgID, paymentID string) (bool, error) {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	r := &s.row
	if r.PayNowPaymentID != paymentID {
		return false, nil
	}
	r.PayNowPaymentID, r.PayNowStartedAt = "", nil
	s.ends = append(s.ends, paymentID)
	return true, nil
}

func (s *payNowFakeStore) PaymentsWithoutInvoice(ctx context.Context, ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		if s.unbooked[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

func (s *payNowFakeStore) RecordPaymentMethodUpdate(ctx context.Context, orgID, paymentID string) error {
	s.methodUpdate = paymentID
	return nil
}

func (s *payNowFakeStore) InsertAuditLog(ctx context.Context, orgID string, actorID *string, actorEmail *string, action, resourceType string, payload interface{}) error {
	s.auditActions = append(s.auditActions, action)
	if m, ok := payload.(map[string]interface{}); ok {
		s.audits = append(s.audits, m)
	}
	return nil
}

func (s *payNowFakeStore) rowNow() database.OrganizationBilling {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	return s.row
}

var _ payNowStore = (*payNowFakeStore)(nil)

// payNowWebhookRecorder stands in for the payment webhook's own code, recording what it was handed.
type payNowWebhookRecorder struct {
	mu       sync.Mutex
	payments []*billing.MolliePaymentAccessor
	err      error
}

func (w *payNowWebhookRecorder) ProcessMolliePayment(ctx context.Context, p *billing.MolliePaymentAccessor) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.payments = append(w.payments, p)
	return "", w.err
}

// payNowTeam is a past-due team: its renewal failed 26 hours ago, Mollie ended its subscription (sub_wh), its saved
// payment method is mdt_saved, and its open amount, 2420 EUR, is stored.
func payNowTeam(now time.Time) database.OrganizationBilling {
	failed := now.Add(-26 * time.Hour).Truncate(time.Microsecond)
	open := int64(2420)
	return database.OrganizationBilling{
		OrganizationID: "org-paynow", BillingCustomerID: "cst_wh", BillingSubscriptionID: "sub_wh", BillingMandateID: "mdt_saved",
		PlanID: "business", BillingInterval: "month", PageviewLimit: 100000, SubscriptionStatus: billingstate.StatusPastDue,
		PaymentFailedAt: &failed, OpenAmountCents: &open, OpenAmountCurrency: "EUR",
	}
}

// payNowMollie is Mollie for payNowTeam: the subscription ended stating 2420 EUR, the saved card valid, no payment of
// the team held, a Pay now created as tr_paynow, read back with statuses in turn (the last one repeated).
func payNowMollie(statuses ...string) *mockMollie {
	reads := 0
	return &mockMollie{
		getSubscription: endedSubscription,
		getMandate: func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
			return billing.MollieMandate{ID: mandateID, Method: "creditcard", Status: "valid"}, nil
		},
		createRecurringPayment: func(ctx context.Context, customerID, mandateID string, amountCents int64, description, webhookURL string, metadata map[string]string) (string, error) {
			return "tr_paynow", nil
		},
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			status := statuses[len(statuses)-1]
			if reads < len(statuses) {
				status = statuses[reads]
			}
			reads++
			return payNowPayment(id, status), nil
		},
	}
}

// payNowPayment is a Pay now of payNowTeam as Mollie returns it.
func payNowPayment(id, status string) *mollie.Payment {
	p := &mollie.Payment{
		ID:       id,
		Status:   status,
		Amount:   &mollie.Amount{Currency: "EUR", Value: "24.20"},
		Metadata: map[string]interface{}{"org_id": "org-paynow", "type": "dunning_cure", "source": "pay_now"},
	}
	p.CustomerID, p.MandateID, p.SequenceType = "cst_wh", "mdt_saved", mollie.RecurringSequence
	return p
}

// payNowRun drives one Pay now through the handler, on a clock that moves only when the route waits.
type payNowRun struct {
	store   *payNowFakeStore
	webhook *payNowWebhookRecorder
	mu      sync.Mutex
	now     time.Time
}

func newPayNowRun(row database.OrganizationBilling, now time.Time) *payNowRun {
	return &payNowRun{store: &payNowFakeStore{row: row, unbooked: map[string]bool{}}, webhook: &payNowWebhookRecorder{}, now: now}
}

func (r *payNowRun) clock() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now
}

func (r *payNowRun) advance(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now = r.now.Add(d)
}

func (r *payNowRun) post(body string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", "00000000-0000-4000-8000-0000000000aa")
		c.Set("organizationID", "org-paynow")
		c.Next()
	})
	p := payNow{store: r.store, cfg: &config.Config{FrontendURL: "https://pulse.test", PulseAppURL: "https://pulse.test"},
		payments: r.webhook, clock: r.clock, pause: func(ctx context.Context, d time.Duration) error { r.advance(d); return nil }}
	router.POST("/pay-now", payNowHandler(p))
	req := httptest.NewRequest(http.MethodPost, "/pay-now", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

const payNowBody = `{"amount_cents":2420,"currency":"EUR"}`

func payNowAnswer(t *testing.T, w *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var body map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("answer %q: %v", w.Body.String(), err)
	}
	return body
}

// payNowCount reads pulse_billing_pay_now_total{outcome}. The tests that read it do not run in parallel.
func payNowCount(outcome string) float64 {
	return payNowCounter(metrics.BillingPayNow.WithLabelValues(outcome))
}

// TestPayNowPaidOnTheSavedCard: a past-due team whose saved card still works pays its open amount in one click. One
// recurring payment of the open amount on the saved mandate, typed as the dunning cure, claimed before Mollie is asked
// and recorded after; a card answers within the wait, so the paid payment is handed to the payment webhook's own code
// before the answer, which says paid. The audit row names the amount and the result, no card detail.
//
// MUTATION CHECK: answer processing without reading the payment back, and the answer is not paid and the webhook's code
// is not handed the payment; charge the customer's mandate "" (Mollie's pick), and the mandate check fails; skip the
// claim, and Mollie is asked to charge with nothing on the row.
func TestPayNowPaidOnTheSavedCard(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	now := time.Now().UTC()
	run := newPayNowRun(payNowTeam(now), now)
	mock := payNowMollie("pending", "paid")
	var claimedFirst bool
	create := mock.createRecurringPayment
	mock.createRecurringPayment = func(ctx context.Context, customerID, mandateID string, amountCents int64, description, webhookURL string, metadata map[string]string) (string, error) {
		row := run.store.rowNow()
		claimedFirst = row.PayNowStartedAt != nil && row.PayNowPaymentID == ""
		return create(ctx, customerID, mandateID, amountCents, description, webhookURL, metadata)
	}
	billing.SetMollieClientForTest(mock)
	paidBefore := payNowCount(metrics.PayNowPaid)

	w := run.post(payNowBody)
	if w.Code != http.StatusOK || payNowAnswer(t, w)["state"] != "paid" {
		t.Fatalf("answer %d %s, want 200 paid", w.Code, w.Body.String())
	}
	if len(mock.recurringPayments) != 1 {
		t.Fatalf("recurring payments created: %d, want 1", len(mock.recurringPayments))
	}
	got := mock.recurringPayments[0]
	if got.customerID != "cst_wh" || got.mandateID != "mdt_saved" || got.amountCents != 2420 || got.description != "Pulse Analytics business month" {
		t.Errorf("charged %s/%s %d %q, want cst_wh/mdt_saved 2420 \"Pulse Analytics business month\"", got.customerID, got.mandateID, got.amountCents, got.description)
	}
	if got.metadata["org_id"] != "org-paynow" || got.metadata["type"] != billing.PaymentTypeDunningCure || got.metadata["source"] != billing.PayNowSource {
		t.Errorf("metadata %v, want the team, dunning_cure, pay_now", got.metadata)
	}
	if run.store.claims != 1 || len(run.store.records) != 1 || run.store.records[0] != "tr_paynow" {
		t.Errorf("claims %d, records %v; want one claim and tr_paynow recorded", run.store.claims, run.store.records)
	}
	if !claimedFirst {
		t.Error("Mollie was asked to charge before the Pay now was claimed on the row")
	}
	if len(run.webhook.payments) != 1 || run.webhook.payments[0].ID != "tr_paynow" || run.webhook.payments[0].Status != "paid" {
		t.Errorf("handed to the webhook's code: %v, want tr_paynow paid", run.webhook.payments)
	}
	if mock.firstPaymentCount != 0 {
		t.Errorf("a checkout was opened (%d) for a paid Pay now", mock.firstPaymentCount)
	}
	if len(run.store.auditActions) != 1 || run.store.auditActions[0] != "billing_pay_now_started" ||
		run.store.audits[0]["result"] != "paid" || run.store.audits[0]["open_amount_cents"] != int64(2420) {
		t.Errorf("audit %v %v, want one billing_pay_now_started row: 2420, paid", run.store.auditActions, run.store.audits)
	}
	for _, a := range run.store.audits {
		for k := range a {
			if strings.Contains(k, "mandate") || strings.Contains(k, "card") {
				t.Errorf("the audit row names %q", k)
			}
		}
	}
	if d := payNowCount(metrics.PayNowPaid) - paidBefore; d != 1 {
		t.Errorf("paid counted %v, want 1", d)
	}
}

// TestPayNowDeclinedOpensTheCheckout: the saved card is declined within the wait. The Pay now is forgotten on the row,
// so the checkout may ask for the open amount, and the card change's checkout for the open amount opens (Mollie's page,
// to pay with another card): the answer says failed with its address.
//
// MUTATION CHECK: skip EndPayNow, and the checkout asks for no amount (a Pay now in flight); answer failed without
// opening the checkout, and there is no checkout_url.
func TestPayNowDeclinedOpensTheCheckout(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	now := time.Now().UTC()
	run := newPayNowRun(payNowTeam(now), now)
	mock := payNowMollie("failed")
	billing.SetMollieClientForTest(mock)
	failedBefore := payNowCount(metrics.PayNowFailed)

	w := run.post(payNowBody)
	body := payNowAnswer(t, w)
	if w.Code != http.StatusOK || body["state"] != "failed" || body["checkout_url"] != "https://checkout.example/x" {
		t.Fatalf("answer %d %s, want 200 failed with the checkout's address", w.Code, w.Body.String())
	}
	if len(run.store.ends) != 1 || run.store.ends[0] != "tr_paynow" {
		t.Errorf("Pay now forgotten: %v, want tr_paynow", run.store.ends)
	}
	if mock.firstPaymentCount != 1 || mock.firstPaymentAmountCents != 2420 || mock.firstPaymentMetadata["type"] != billing.PaymentTypeDunningCure {
		t.Errorf("checkouts %d asking %d as %q, want one asking 2420 as dunning_cure", mock.firstPaymentCount, mock.firstPaymentAmountCents, mock.firstPaymentMetadata["type"])
	}
	if mock.firstPaymentMetadata["source"] != "" {
		t.Errorf("the checkout is typed as a Pay now (%v): it is the card change's", mock.firstPaymentMetadata)
	}
	if run.store.methodUpdate != "tr_mock" {
		t.Errorf("payment method update recorded %q, want the checkout tr_mock", run.store.methodUpdate)
	}
	if len(run.webhook.payments) != 0 {
		t.Errorf("a declined Pay now was handed to the webhook's code: %v", run.webhook.payments)
	}
	if row := run.store.rowNow(); row.PayNowPaymentID != "" || row.PayNowStartedAt != nil {
		t.Errorf("the row still holds the Pay now: %q %v", row.PayNowPaymentID, row.PayNowStartedAt)
	}
	if len(run.store.audits) != 1 || run.store.audits[0]["result"] != "failed" || run.store.audits[0]["checkout_amount_cents"] != int64(2420) {
		t.Errorf("audit %v, want one row: failed, checkout 2420", run.store.audits)
	}
	if d := payNowCount(metrics.PayNowFailed) - failedBefore; d != 1 {
		t.Errorf("failed counted %v, want 1", d)
	}
}

// TestPayNowDirectDebitIsProcessing: a direct debit takes days. Mollie has not settled it by the end of the wait, so the
// answer says processing, the row keeps the payment (the Billing page says a payment is being processed, and nothing
// else asks for the open amount), and no checkout opens. The wait is bounded: a handful of reads, never past it.
//
// MUTATION CHECK: wait without a bound (drop the waitUntil check), and the test never ends; answer failed for a
// pending payment, and the checkout opens.
func TestPayNowDirectDebitIsProcessing(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	now := time.Now().UTC()
	row := payNowTeam(now)
	run := newPayNowRun(row, now)
	mock := payNowMollie("pending")
	mock.getMandate = func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
		return billing.MollieMandate{ID: mandateID, Method: "directdebit", Status: "valid"}, nil
	}
	reads := 0
	read := mock.getPayment
	mock.getPayment = func(ctx context.Context, id string) (*mollie.Payment, error) { reads++; return read(ctx, id) }
	billing.SetMollieClientForTest(mock)

	w := run.post(payNowBody)
	if w.Code != http.StatusOK || payNowAnswer(t, w)["state"] != "processing" {
		t.Fatalf("answer %d %s, want 200 processing", w.Code, w.Body.String())
	}
	if got := run.store.rowNow(); got.PayNowPaymentID != "tr_paynow" || got.PayNowStartedAt == nil {
		t.Errorf("row %q %v, want tr_paynow named", got.PayNowPaymentID, got.PayNowStartedAt)
	}
	if mock.firstPaymentCount != 0 || len(run.webhook.payments) != 0 {
		t.Errorf("checkouts %d, webhook %v: want neither", mock.firstPaymentCount, run.webhook.payments)
	}
	if want := int(payNowWait/payNowPoll) + 1; reads < 2 || reads > want {
		t.Errorf("read the payment back %d times, want 2 to %d", reads, want)
	}
	if waited := run.clock().Sub(now); waited > payNowWait+payNowPoll {
		t.Errorf("waited %v, longer than the wait %v", waited, payNowWait)
	}
}

// TestPayNowWithoutAValidSavedMethodOpensTheCheckout: with no saved payment method that Mollie states valid (none,
// revoked with the subscription: 410, unknown: 404, pending, invalid), nothing is charged: the card change's checkout
// for the open amount opens straight away, and nothing is claimed. Only the team's saved mandate is ever read
// (ruling R171).
//
// MUTATION CHECK: charge a mandate whatever its status (drop PayNowMandateUsable's status check), and the pending and
// invalid cases charge it.
func TestPayNowWithoutAValidSavedMethodOpensTheCheckout(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	gone := func(status int) func(context.Context, string, string) (billing.MollieMandate, error) {
		return func(context.Context, string, string) (billing.MollieMandate, error) {
			return billing.MollieMandate{}, &mollie.BaseError{Status: status, Title: http.StatusText(status)}
		}
	}
	state := func(status string) func(context.Context, string, string) (billing.MollieMandate, error) {
		return func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
			return billing.MollieMandate{ID: mandateID, Method: "creditcard", Status: status}, nil
		}
	}
	for _, tc := range []struct {
		name    string
		saved   string
		mandate func(context.Context, string, string) (billing.MollieMandate, error)
	}{
		{"no saved method", "", nil},
		{"revoked with the subscription (410)", "mdt_saved", gone(http.StatusGone)},
		{"unknown (404)", "mdt_saved", gone(http.StatusNotFound)},
		{"pending", "mdt_saved", state("pending")},
		{"invalid", "mdt_saved", state("invalid")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			row := payNowTeam(now)
			row.BillingMandateID = tc.saved
			run := newPayNowRun(row, now)
			mock := payNowMollie("paid")
			var asked []string
			mock.getMandate = func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
				asked = append(asked, mandateID)
				return tc.mandate(ctx, customerID, mandateID)
			}
			billing.SetMollieClientForTest(mock)
			before := payNowCount(metrics.PayNowCheckout)

			w := run.post(payNowBody)
			body := payNowAnswer(t, w)
			if w.Code != http.StatusOK || body["state"] != "checkout" || body["checkout_url"] != "https://checkout.example/x" {
				t.Fatalf("answer %d %s, want 200 checkout with its address", w.Code, w.Body.String())
			}
			if len(mock.recurringPayments) != 0 || run.store.claims != 0 {
				t.Errorf("charged %d, claimed %d: want nothing", len(mock.recurringPayments), run.store.claims)
			}
			if mock.firstPaymentCount != 1 || mock.firstPaymentAmountCents != 2420 {
				t.Errorf("checkouts %d asking %d, want one asking 2420", mock.firstPaymentCount, mock.firstPaymentAmountCents)
			}
			for _, m := range asked {
				if m != "mdt_saved" {
					t.Errorf("read mandate %q, want only the saved one", m)
				}
			}
			if d := payNowCount(metrics.PayNowCheckout) - before; d != 1 {
				t.Errorf("checkout counted %v, want 1", d)
			}
		})
	}
}

// TestPayNowRefused: nothing is charged and nothing opens when nothing is owed, the team is leaving, the open amount is
// not known or not the one the page showed, or a payment of the open amount is at Mollie or may be (a try, a Pay now,
// the card change's checkout, an upgrade charge, Mollie's own retry of the failed renewal: the row, then Mollie's list by
// the billing pass's rule). A 409 the dashboard can word, by its code. A live subscription no longer refuses
// (billing_pay_now_override_test.go).
//
// MUTATION CHECK: drop OpenAmountPaymentInFlight from PayNowRefusalFor, and the in-flight cases ask Mollie (the claim's
// compare-and-set still refuses them, a second layer); drop the OpenAmountPaymentsHeld check, and the cases Mollie holds
// charge; drop the amount comparison, and the changed amount charges.
func TestPayNowRefused(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	held := func(id, typ, status string) func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) {
		return func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) {
			return []billing.MolliePaymentSummary{{ID: id, Status: status, Metadata: map[string]string{"org_id": "org-paynow", "type": typ}}}, nil
		}
	}
	for _, tc := range []struct {
		name     string
		row      func(*database.OrganizationBilling, time.Time)
		mollie   func(*mockMollie)
		body     string
		unbooked string
		code     string
	}{
		{"active", func(ob *database.OrganizationBilling, _ time.Time) {
			ob.SubscriptionStatus, ob.PaymentFailedAt = billingstate.StatusActive, nil
		}, nil, "", "", billing.PayNowNotPastDue},
		{"past due without a failure", func(ob *database.OrganizationBilling, _ time.Time) { ob.PaymentFailedAt = nil }, nil, "", "", billing.PayNowNotPastDue},
		{"cancelling", func(ob *database.OrganizationBilling, _ time.Time) { ob.CancelAtPeriodEnd = true }, nil, "", "", billing.PayNowCancelling},
		{"no subscription", func(ob *database.OrganizationBilling, _ time.Time) { ob.BillingSubscriptionID = "" }, nil, "", "", billing.PayNowNoOpenAmount},
		{"a Pay now at Mollie", func(ob *database.OrganizationBilling, now time.Time) {
			at := now.Add(-3 * time.Hour)
			ob.PayNowStartedAt, ob.PayNowPaymentID = &at, "tr_earlier"
		}, nil, "", "", billing.PayNowInProgress},
		{"a Pay now claimed inside its lease", func(ob *database.OrganizationBilling, now time.Time) {
			at := now.Add(-10 * time.Minute)
			ob.PayNowStartedAt = &at
		}, nil, "", "", billing.PayNowInProgress},
		{"a renewal try at Mollie", func(ob *database.OrganizationBilling, _ time.Time) {
			ob.RenewalRetries, ob.RenewalRetryPaymentID = 1, "tr_try"
		}, nil, "", "", billing.PayNowInProgress},
		{"a renewal try claimed", func(ob *database.OrganizationBilling, now time.Time) {
			at := now.Add(-time.Minute)
			ob.RenewalRetries, ob.RenewalRetryClaimedAt, ob.RenewalRetryAt = 1, &at, &at
		}, nil, "", "", billing.PayNowInProgress},
		{"Mollie holds the card change's checkout open", nil, func(m *mockMollie) { m.listCustomerPayments = held("tr_cure", "dunning_cure", "open") }, "", "", billing.PayNowInProgress},
		{"Mollie holds a try pending", nil, func(m *mockMollie) { m.listCustomerPayments = held("tr_try", "renewal_retry", "pending") }, "", "", billing.PayNowInProgress},
		{"Mollie holds an upgrade charge paid and not booked", nil, func(m *mockMollie) {
			m.listCustomerPayments = held("tr_up", "proration_upgrade", "paid")
		}, "", "tr_up", billing.PayNowInProgress},
		{"Mollie's own retry recorded on the row", func(ob *database.OrganizationBilling, _ time.Time) {
			ob.MollieRetryPaymentID = "tr_mollie_retry"
		}, nil, "", "", billing.PayNowInProgress},
		{"Mollie holds its own retry pending", nil, func(m *mockMollie) {
			m.listCustomerPayments = func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) {
				return []billing.MolliePaymentSummary{{ID: "tr_mollie_retry", Status: "pending", SubscriptionID: "sub_wh", Metadata: map[string]string{}}}, nil
			}
		}, "", "", billing.PayNowInProgress},
		{"the subscription states no amount", nil, func(m *mockMollie) {
			m.getSubscription = func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
				return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "canceled"}, nil
			}
		}, "", "", billing.PayNowNoOpenAmount},
		{"Mollie does not know the subscription (404)", nil, func(m *mockMollie) {
			m.getSubscription = func(context.Context, string, string) (billing.MollieSchedule, error) {
				return billing.MollieSchedule{}, &mollie.BaseError{Status: http.StatusNotFound}
			}
		}, "", "", billing.PayNowNoOpenAmount},
		{"the page showed another amount", nil, nil, `{"amount_cents":1210,"currency":"EUR"}`, "", billing.PayNowAmountChanged},
		{"the page showed another currency", nil, nil, `{"amount_cents":2420,"currency":"USD"}`, "", billing.PayNowAmountChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			row := payNowTeam(now)
			if tc.row != nil {
				tc.row(&row, now)
			}
			run := newPayNowRun(row, now)
			if tc.unbooked != "" {
				run.store.unbooked[tc.unbooked] = true
			}
			mock := payNowMollie("paid")
			if tc.mollie != nil {
				tc.mollie(mock)
			}
			// A refusal the row decides (tc.row set) is made before Mollie is asked anything.
			reads := 0
			read := mock.getSubscription
			mock.getSubscription = func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
				reads++
				return read(ctx, customerID, subscriptionID)
			}
			billing.SetMollieClientForTest(mock)
			body := tc.body
			if body == "" {
				body = payNowBody
			}
			before := payNowCount(metrics.PayNowRefused)

			w := run.post(body)
			got := payNowAnswer(t, w)
			if w.Code != http.StatusConflict || got["code"] != tc.code || got["error"] == "" {
				t.Fatalf("answer %d %s, want 409 %s", w.Code, w.Body.String(), tc.code)
			}
			if len(mock.recurringPayments) != 0 || mock.firstPaymentCount != 0 || run.store.claims != 0 {
				t.Errorf("charged %d, checkouts %d, claims %d: want nothing", len(mock.recurringPayments), mock.firstPaymentCount, run.store.claims)
			}
			if len(run.store.audits) != 0 {
				t.Errorf("a refusal wrote an audit row: %v", run.store.audits)
			}
			if asked := reads > 0; asked != (tc.row == nil) {
				t.Errorf("asked Mollie for the subscription = %v, want %v: the row's refusals come first", asked, tc.row == nil)
			}
			if tc.code == billing.PayNowAmountChanged {
				open, _ := got["open_amount"].(map[string]interface{})
				if open["amount_cents"] != float64(2420) || open["currency"] != "EUR" {
					t.Errorf("open_amount %v, want 2420 EUR", got["open_amount"])
				}
			}
			if d := payNowCount(metrics.PayNowRefused) - before; d != 1 {
				t.Errorf("refused counted %v, want 1", d)
			}
		})
	}
}

// TestPayNowNoBillingRowIsNotPastDue: a team with no billing row owes nothing.
func TestPayNowNoBillingRowIsNotPastDue(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	now := time.Now().UTC()
	run := newPayNowRun(database.OrganizationBilling{}, now)
	run.store.none = true
	billing.SetMollieClientForTest(payNowMollie("paid"))
	if w := run.post(payNowBody); w.Code != http.StatusConflict || payNowAnswer(t, w)["code"] != billing.PayNowNotPastDue {
		t.Fatalf("answer %d %s, want 409 not_past_due", w.Code, w.Body.String())
	}
}

// TestPayNowAfterAStaleClaimCharges: a Pay now claimed more than an hour ago with no payment named (Mollie answered its
// create unclearly) no longer holds a new one back once Mollie's list shows nothing of it: the new one charges.
//
// MUTATION CHECK: let any claim hold forever (PayNowInFlight ignoring the lease), and this one is refused.
func TestPayNowAfterAStaleClaimCharges(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	now := time.Now().UTC()
	row := payNowTeam(now)
	stale := now.Add(-61 * time.Minute)
	row.PayNowStartedAt = &stale
	run := newPayNowRun(row, now)
	mock := payNowMollie("paid")
	billing.SetMollieClientForTest(mock)

	if w := run.post(payNowBody); w.Code != http.StatusOK || payNowAnswer(t, w)["state"] != "paid" {
		t.Fatalf("answer %d %s, want 200 paid", w.Code, w.Body.String())
	}
	if len(mock.recurringPayments) != 1 || run.store.claims != 1 {
		t.Errorf("charged %d, claimed %d: want one each", len(mock.recurringPayments), run.store.claims)
	}
}

// TestPayNowDoubleClickChargesOnce: two clicks at once. The billing lock lets one through at a time; the first claims,
// charges and records before it lets go, so the second finds the Pay now on the row and is refused. One payment.
//
// MUTATION CHECK: record the payment after the lock is released (or not claim before Mollie is asked), and both
// clicks charge.
func TestPayNowDoubleClickChargesOnce(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	now := time.Now().UTC()
	run := newPayNowRun(payNowTeam(now), now)
	mock := payNowMollie("pending")
	var mu sync.Mutex
	inner := mock.createRecurringPayment
	mock.createRecurringPayment = func(ctx context.Context, customerID, mandateID string, amountCents int64, description, webhookURL string, metadata map[string]string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return inner(ctx, customerID, mandateID, amountCents, description, webhookURL, metadata)
	}
	billing.SetMollieClientForTest(mock)

	codes := make(chan *httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); codes <- run.post(payNowBody) }()
	}
	wg.Wait()
	close(codes)
	var states []string
	for w := range codes {
		body := payNowAnswer(t, w)
		if s, ok := body["state"].(string); ok {
			states = append(states, s)
		} else {
			states = append(states, body["code"].(string))
		}
	}
	mu.Lock()
	charged := len(mock.recurringPayments)
	mu.Unlock()
	if charged != 1 || run.store.claims != 1 {
		t.Fatalf("charged %d, claimed %d (answers %v): want one each", charged, run.store.claims, states)
	}
	if !(payNowHas(states, "processing") && payNowHas(states, billing.PayNowInProgress)) {
		t.Errorf("answers %v, want one processing and one payment_in_progress", states)
	}
}

func payNowHas(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// TestPayNowCreateAnswers: what Mollie answers to the charge decides the claim. A final refusal (422: a mandate or an
// amount it will not charge) created nothing: the claim is given back and the checkout opens. A refusal that says
// nothing of the team (401) created nothing either: the claim is given back, 502. No clear answer (a 5xx, a timeout):
// the payment may exist, so the claim is kept, 502 mollie_unclear, and a click inside its lease is refused.
//
// MUTATION CHECK: give the claim back on a 5xx, and the second click charges again; keep it on a 422, and the claim
// holds and no checkout opens.
func TestPayNowCreateAnswers(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	for _, tc := range []struct {
		name      string
		err       error
		code      int
		answer    string // state or code
		kept      bool
		checkouts int
	}{
		{"a final refusal (422) opens the checkout", &mollie.BaseError{Status: http.StatusUnprocessableEntity}, http.StatusOK, payNowStateCheckout, false, 1},
		{"a key refused (401)", &mollie.BaseError{Status: http.StatusUnauthorized}, http.StatusBadGateway, payNowMollieUnavailable, false, 0},
		{"a 5xx keeps the claim", &mollie.BaseError{Status: http.StatusBadGateway}, http.StatusBadGateway, payNowMollieUnclear, true, 0},
		{"no answer keeps the claim", errors.New("context deadline exceeded"), http.StatusBadGateway, payNowMollieUnclear, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			run := newPayNowRun(payNowTeam(now), now)
			mock := payNowMollie("paid")
			mock.createRecurringPayment = func(context.Context, string, string, int64, string, string, map[string]string) (string, error) {
				return "", tc.err
			}
			billing.SetMollieClientForTest(mock)

			w := run.post(payNowBody)
			body := payNowAnswer(t, w)
			got, _ := body["state"].(string)
			if got == "" {
				got, _ = body["code"].(string)
			}
			if w.Code != tc.code || got != tc.answer {
				t.Fatalf("answer %d %s, want %d %s", w.Code, w.Body.String(), tc.code, tc.answer)
			}
			row := run.store.rowNow()
			if kept := row.PayNowStartedAt != nil; kept != tc.kept {
				t.Errorf("claim kept = %v, want %v", kept, tc.kept)
			}
			if mock.firstPaymentCount != tc.checkouts {
				t.Errorf("checkouts %d, want %d", mock.firstPaymentCount, tc.checkouts)
			}
			if !tc.kept {
				return
			}
			// A second click inside the claim's lease is refused, and charges nothing.
			mock.createRecurringPayment = nil
			if w := run.post(payNowBody); w.Code != http.StatusConflict || payNowAnswer(t, w)["code"] != billing.PayNowInProgress {
				t.Errorf("second click: %d %s, want 409 payment_in_progress", w.Code, w.Body.String())
			}
			if len(mock.recurringPayments) != 1 {
				t.Errorf("Mollie asked to charge %d times, want the first only", len(mock.recurringPayments))
			}
		})
	}
}

// TestPayNowMollieUnreadable: Mollie not answering a read (the subscription, the payments, the saved mandate) charges
// nothing and claims nothing: 502 mollie_unavailable, try again.
func TestPayNowMollieUnreadable(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	down := errors.New("connection reset by peer")
	for _, tc := range []struct {
		name string
		set  func(*mockMollie)
	}{
		{"the subscription", func(m *mockMollie) {
			m.getSubscription = func(context.Context, string, string) (billing.MollieSchedule, error) {
				return billing.MollieSchedule{}, down
			}
		}},
		{"the payments", func(m *mockMollie) {
			m.listCustomerPayments = func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) { return nil, down }
		}},
		{"the saved mandate", func(m *mockMollie) {
			m.getMandate = func(context.Context, string, string) (billing.MollieMandate, error) {
				return billing.MollieMandate{}, &mollie.BaseError{Status: http.StatusServiceUnavailable}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			run := newPayNowRun(payNowTeam(now), now)
			mock := payNowMollie("paid")
			tc.set(mock)
			billing.SetMollieClientForTest(mock)
			w := run.post(payNowBody)
			if w.Code != http.StatusBadGateway || payNowAnswer(t, w)["code"] != payNowMollieUnavailable {
				t.Fatalf("answer %d %s, want 502 mollie_unavailable", w.Code, w.Body.String())
			}
			if len(mock.recurringPayments) != 0 || mock.firstPaymentCount != 0 || run.store.claims != 0 {
				t.Errorf("charged %d, checkouts %d, claims %d: want nothing", len(mock.recurringPayments), mock.firstPaymentCount, run.store.claims)
			}
		})
	}
}

// TestPayNowBadBody: the request must name the open amount the page shows.
func TestPayNowBadBody(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	for _, body := range []string{`{}`, `{"amount_cents":0,"currency":"EUR"}`, `{"amount_cents":2420}`, `{"currency":"EUR"}`, `not json`} {
		now := time.Now().UTC()
		run := newPayNowRun(payNowTeam(now), now)
		mock := payNowMollie("paid")
		billing.SetMollieClientForTest(mock)
		if w := run.post(body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", body, w.Code, w.Body.String())
		}
		if len(mock.recurringPayments) != 0 {
			t.Errorf("%s: charged", body)
		}
	}
}

// TestPayNowPaidAppliedByTheWebhookLeavesItsAnswer: when the payment webhook's code cannot apply a paid Pay now at once,
// the answer still says paid (the money is taken; Mollie sends the webhook until it is applied).
func TestPayNowPaidAppliedByTheWebhookLeavesItsAnswer(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	now := time.Now().UTC()
	run := newPayNowRun(payNowTeam(now), now)
	run.webhook.err = errors.New("lock timeout")
	billing.SetMollieClientForTest(payNowMollie("paid"))
	if w := run.post(payNowBody); w.Code != http.StatusOK || payNowAnswer(t, w)["state"] != "paid" {
		t.Fatalf("answer %d %s, want 200 paid", w.Code, w.Body.String())
	}
}

// TestCardChangeCheckoutForAPayNowInFlight (no database): the card-change checkout asks a past-due team for no amount
// while its Pay now is at Mollie or claimed inside its lease, or while the row records Mollie's own retry of the failed
// renewal (migration 322), and for the open amount once the claim's lease is over.
//
// MUTATION CHECK: drop the PayNowInFlight check from cardChangeCheckoutFor, and the first two cases ask for 2420; drop
// the MollieRetryInProgress check, and "Mollie's own retry recorded" asks for 2420.
func TestCardChangeCheckoutForAPayNowInFlight(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	now := time.Now().UTC()
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	for _, tc := range []struct {
		name      string
		set       func(*database.OrganizationBilling)
		wantCents int64
	}{
		{"a Pay now at Mollie", func(ob *database.OrganizationBilling) {
			ob.PayNowStartedAt, ob.PayNowPaymentID = at(-2*time.Hour), "tr_paynow"
		}, 0},
		{"a Pay now claimed inside its lease", func(ob *database.OrganizationBilling) { ob.PayNowStartedAt = at(-5 * time.Minute) }, 0},
		{"a Pay now claimed after its lease", func(ob *database.OrganizationBilling) { ob.PayNowStartedAt = at(-2 * time.Hour) }, 2420},
		{"Mollie's own retry recorded", func(ob *database.OrganizationBilling) { ob.MollieRetryPaymentID = "tr_mollie_retry" }, 0},
		{"no Pay now", nil, 2420},
	} {
		t.Run(tc.name, func(t *testing.T) {
			billing.SetMollieClientForTest(&mockMollie{getSubscription: endedSubscription})
			ob := payNowTeam(now)
			if tc.set != nil {
				tc.set(&ob)
			}
			got, err := cardChangeCheckoutFor(context.Background(), &ob)
			if err != nil {
				t.Fatalf("checkout: %v", err)
			}
			if got.amountCents != tc.wantCents {
				t.Errorf("checkout asks %d cents, want %d", got.amountCents, tc.wantCents)
			}
		})
	}
}

// TestPayNowViewOf (no database): what the Billing read says of a past-due team's open amount and its Pay now, from the
// row alone.
//
// MUTATION CHECK: report next_try_at while a try is at Mollie (drop RenewalTryInFlight from NextRenewalTry), and the
// "a try at Mollie" case has one; let pay_now_available ignore the open amount, and the "amount not known" case is
// available.
func TestPayNowViewOf(t *testing.T) {
	now := time.Now().UTC()
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	for _, tc := range []struct {
		name       string
		set        func(*database.OrganizationBilling)
		shown      bool
		amount     bool
		nextTry    bool
		processing bool
		available  bool
	}{
		{"past due, nothing ahead", nil, true, true, false, false, true},
		{"a try ahead", func(ob *database.OrganizationBilling) { ob.RenewalRetries, ob.RenewalRetryAt = 1, at(22*time.Hour) }, true, true, true, false, true},
		{"a try at Mollie", func(ob *database.OrganizationBilling) {
			ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID = 1, at(time.Hour), "tr_try"
		}, true, true, false, true, false},
		{"the tries used", func(ob *database.OrganizationBilling) { ob.RenewalRetries = billing.RenewalRetryLimit }, true, true, false, false, true},
		{"a Pay now at Mollie", func(ob *database.OrganizationBilling) {
			ob.PayNowStartedAt, ob.PayNowPaymentID = at(-time.Minute), "tr_paynow"
		}, true, true, false, true, false},
		{"a Pay now claimed, no payment named", func(ob *database.OrganizationBilling) { ob.PayNowStartedAt = at(-time.Minute) }, true, true, false, false, false},
		{"Mollie's own retry recorded", func(ob *database.OrganizationBilling) { ob.MollieRetryPaymentID = "tr_mollie_retry" }, true, true, false, true, false},
		{"the amount not known", func(ob *database.OrganizationBilling) { ob.OpenAmountCents, ob.OpenAmountCurrency = nil, "" }, true, false, false, false, false},
		{"cancelling", func(ob *database.OrganizationBilling) { ob.CancelAtPeriodEnd = true }, true, true, false, false, false},
		{"active", func(ob *database.OrganizationBilling) {
			ob.SubscriptionStatus, ob.PaymentFailedAt = billingstate.StatusActive, nil
		}, false, false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ob := payNowTeam(now)
			if tc.set != nil {
				tc.set(&ob)
			}
			v, shown := payNowViewOf(&ob, 14, now)
			if shown != tc.shown {
				t.Fatalf("shown = %v, want %v", shown, tc.shown)
			}
			if !shown {
				return
			}
			if (v.OpenAmount != nil) != tc.amount || (v.NextTryAt != nil) != tc.nextTry || v.PaymentProcessing != tc.processing || v.Available != tc.available {
				t.Errorf("amount %v, next try %v, processing %v, available %v; want %v, %v, %v, %v",
					v.OpenAmount, v.NextTryAt, v.PaymentProcessing, v.Available, tc.amount, tc.nextTry, tc.processing, tc.available)
			}
			if want := ob.PaymentFailedAt.AddDate(0, 0, 14); !v.DunningEndsAt.Equal(want) {
				t.Errorf("dunning ends %v, want %v", v.DunningEndsAt, want)
			}
		})
	}
}

// TestGetSubscriptionHandler_PayNowFields: the Billing read carries the open amount, the next try, when the team moves to
// the free plan, whether a payment is being processed and whether Pay now is available, for a past-due team only, and
// asks Mollie nothing for them.
func TestGetSubscriptionHandler_PayNowFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	billing.SetMollieClientForTest(&mockMollie{getSubscription: func(context.Context, string, string) (billing.MollieSchedule, error) {
		t.Error("the Billing read asked Mollie for the subscription")
		return billing.MollieSchedule{}, errors.New("not asked")
	}})
	now := time.Now().UTC()
	next := now.Add(20 * time.Hour).Truncate(time.Second)
	read := func(ob database.OrganizationBilling) map[string]interface{} {
		db := &mockSubscriptionStore{getOrganizationBilling: func(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
			row := ob
			return &row, nil
		}}
		router := gin.New()
		router.Use(func(c *gin.Context) { c.Set("organizationID", "org-paynow"); c.Next() })
		router.GET("/subscription", GetSubscriptionHandler(db, 14))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/subscription", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("read: %d %s", w.Code, w.Body.String())
		}
		var resp map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	ob := payNowTeam(now)
	ob.RenewalRetries, ob.RenewalRetryAt = 1, &next
	resp := read(ob)
	open, _ := resp["open_amount"].(map[string]interface{})
	if open["amount_cents"] != float64(2420) || open["currency"] != "EUR" {
		t.Errorf("open_amount %v, want 2420 EUR", resp["open_amount"])
	}
	if resp["next_try_at"] != next.Format(time.RFC3339) {
		t.Errorf("next_try_at %v, want %s", resp["next_try_at"], next.Format(time.RFC3339))
	}
	if want := ob.PaymentFailedAt.AddDate(0, 0, 14).UTC().Format(time.RFC3339); resp["dunning_ends_at"] != want {
		t.Errorf("dunning_ends_at %v, want %s", resp["dunning_ends_at"], want)
	}
	if resp["payment_processing"] != false || resp["pay_now_available"] != true {
		t.Errorf("payment_processing %v, pay_now_available %v; want false, true", resp["payment_processing"], resp["pay_now_available"])
	}
	if resp["payment_failed_at"] == nil {
		t.Error("payment_failed_at is missing")
	}

	processing := payNowTeam(now)
	started := now.Add(-time.Minute)
	processing.PayNowStartedAt, processing.PayNowPaymentID = &started, "tr_paynow"
	resp = read(processing)
	if resp["payment_processing"] != true || resp["pay_now_available"] != false {
		t.Errorf("a Pay now at Mollie: payment_processing %v, pay_now_available %v; want true, false", resp["payment_processing"], resp["pay_now_available"])
	}
	if _, ok := resp["next_try_at"]; ok {
		t.Errorf("next_try_at %v with no try scheduled", resp["next_try_at"])
	}

	// Mollie's own retry of the failed renewal, recorded by a Pay now or the reconciler (migration 322): a payment being
	// processed, no Pay now offered.
	retrying := payNowTeam(now)
	retrying.MollieRetryPaymentID = "tr_mollie_retry"
	resp = read(retrying)
	if resp["payment_processing"] != true || resp["pay_now_available"] != false {
		t.Errorf("Mollie's own retry: payment_processing %v, pay_now_available %v; want true, false", resp["payment_processing"], resp["pay_now_available"])
	}

	unknown := payNowTeam(now)
	unknown.OpenAmountCents, unknown.OpenAmountCurrency = nil, ""
	resp = read(unknown)
	if v, ok := resp["open_amount"]; !ok || v != nil {
		t.Errorf("open_amount %v (present %v), want null", v, ok)
	}

	active := payNowTeam(now)
	active.SubscriptionStatus, active.PaymentFailedAt = billingstate.StatusActive, nil
	resp = read(active)
	for _, k := range []string{"open_amount", "next_try_at", "dunning_ends_at", "payment_processing", "pay_now_available"} {
		if _, ok := resp[k]; ok {
			t.Errorf("an active team's read carries %s", k)
		}
	}
}

// payNowCounter is a counter's value, read the way counterValue reads one, without a *testing.T.
func payNowCounter(c prometheus.Counter) float64 {
	m := &dto.Metric{}
	if err := c.(prometheus.Metric).Write(m); err != nil {
		return -1
	}
	return m.GetCounter().GetValue()
}

// TestPayNowDirectDebitNearTheDeadlineOpensTheCheckout: a direct debit takes days to settle. Started too close to the
// end of the dunning window (less than billing.DirectDebitSettleMargin before it), it could be paid after the team moved
// to the free plan, so Mollie's checkout opens instead and nothing is charged on the mandate; earlier, the direct debit
// is charged. A card is charged whatever the day: it answers within seconds.
//
// MUTATION CHECK: drop the PayNowDirectDebitTooLate check, and the late direct debit is charged.
func TestPayNowDirectDebitNearTheDeadlineOpensTheCheckout(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	for _, tc := range []struct {
		name    string
		method  string
		failed  time.Duration
		charged bool
	}{
		{"a direct debit on day 5", "directdebit", 5 * 24 * time.Hour, true},
		{"a direct debit on day 7", "directdebit", 7 * 24 * time.Hour, false},
		{"a card on day 12", "creditcard", 12 * 24 * time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			row := payNowTeam(now)
			failed := now.Add(-tc.failed).Truncate(time.Microsecond)
			row.PaymentFailedAt = &failed
			run := newPayNowRun(row, now)
			mock := payNowMollie("pending")
			mock.getMandate = func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
				return billing.MollieMandate{ID: mandateID, Method: tc.method, Status: "valid"}, nil
			}
			billing.SetMollieClientForTest(mock)

			w := run.post(payNowBody)
			body := payNowAnswer(t, w)
			if charged := len(mock.recurringPayments) == 1; charged != tc.charged {
				t.Fatalf("charged = %v (answer %d %s), want %v", charged, w.Code, w.Body.String(), tc.charged)
			}
			if !tc.charged && (body["state"] != "checkout" || body["checkout_url"] == nil || mock.firstPaymentAmountCents != 2420) {
				t.Errorf("answer %s, checkout asking %d; want the checkout for 2420", w.Body.String(), mock.firstPaymentAmountCents)
			}
		})
	}
}
