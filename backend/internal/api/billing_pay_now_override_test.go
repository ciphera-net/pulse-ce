//go:build !community

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
)

// A Pay now while Mollie's subscription is still live after the failed renewal (Mollie retries a direct debit itself):
// the Pay now ends Mollie's own retries first (ruling R239). No database: the route runs against payNowFakeStore and
// mockMollie, whose calls are logged in order so "cancel before charge" and "read again after the cancel" are
// observable. The same against Postgres, with the webhook settling Mollie's retry, is TestBillingPayNow_MollieRetry*.

// overrideRun is a Pay now of payNowTeam whose subscription Mollie still charges: sub_wh live (EUR 24.20, fixed to the
// saved card) until it is cancelled, then canceled; the team's payments read in turn (lists[i] for the i-th read, the
// last one repeated); every Mollie call the decision makes logged in order.
type overrideRun struct {
	*payNowRun
	mock     *mockMollie
	log      []string
	cancels  int
	canceled bool
}

func newOverrideRun(t *testing.T, row database.OrganizationBilling, now time.Time, lists ...[]billing.MolliePaymentSummary) *overrideRun {
	t.Helper()
	r := &overrideRun{payNowRun: newPayNowRun(row, now), mock: payNowMollie("paid")}
	if len(lists) == 0 {
		lists = [][]billing.MolliePaymentSummary{nil}
	}
	reads := 0
	r.mock.getSubscription = func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
		status := "active"
		if r.canceled {
			status = "canceled"
		}
		return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: status, AmountCents: 2420, Currency: "EUR", MandateID: "mdt_saved"}, nil
	}
	r.mock.cancelSubscription = func(ctx context.Context, customerID, subscriptionID string) error {
		r.cancels++
		r.log = append(r.log, "cancel:"+customerID+"/"+subscriptionID)
		r.canceled = true
		return nil
	}
	r.mock.listCustomerPayments = func(ctx context.Context, customerID string, since time.Time) ([]billing.MolliePaymentSummary, error) {
		r.log = append(r.log, "list")
		i := reads
		if i >= len(lists) {
			i = len(lists) - 1
		}
		reads++
		return lists[i], nil
	}
	mandate := r.mock.getMandate
	r.mock.getMandate = func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
		r.log = append(r.log, "mandate")
		return mandate(ctx, customerID, mandateID)
	}
	create := r.mock.createRecurringPayment
	r.mock.createRecurringPayment = func(ctx context.Context, customerID, mandateID string, amountCents int64, description, webhookURL string, metadata map[string]string) (string, error) {
		r.log = append(r.log, "charge")
		return create(ctx, customerID, mandateID, amountCents, description, webhookURL, metadata)
	}
	r.mock.onFirstPayment = func() { r.log = append(r.log, "checkout") }
	billing.SetMollieClientForTest(r.mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	return r
}

// mollieRetry is Mollie's own retry of payNowTeam's failed renewal as Mollie lists it: a payment of sub_wh, made after
// the failure, with no metadata of Pulse's.
func mollieRetry(id, status string, failedAt time.Time) billing.MolliePaymentSummary {
	p := billing.MolliePaymentSummary{ID: id, Status: status, SubscriptionID: "sub_wh", MandateID: "mdt_saved", Method: "directdebit",
		CreatedAt: failedAt.Add(time.Hour), Metadata: map[string]string{}}
	if status == "paid" {
		p.PaidAt = failedAt.Add(2 * time.Hour)
	}
	return p
}

// logIndex is where e first stands in log, -1 when it does not.
func logIndex(log []string, e string) int {
	for i, v := range log {
		if v == e {
			return i
		}
	}
	return -1
}

// TestPayNowEndsMollieRetriesThenCharges: Mollie's subscription is live after the failed renewal and holds nothing of
// the team in progress. The Pay now reads everything it may refuse on first (the payments, the saved mandate), cancels
// the live subscription (Mollie's own retries end; a merchant cancellation keeps the mandate), reads the payments again,
// and only then charges the saved card, as for a subscription Mollie has ended: paid, the plan restored by the webhook's
// code. "mollie_retrying" is never answered.
//
// MUTATION CHECK: skip endMollieRetries (the old refusal removed and nothing in its place), and nothing is cancelled
// before the charge; cancel after the charge, and the order fails; skip the read after the cancel, and the log has one
// list.
func TestPayNowEndsMollieRetriesThenCharges(t *testing.T) {
	now := time.Now().UTC()
	run := newOverrideRun(t, payNowTeam(now), now)

	w := run.post(payNowBody)
	if w.Code != http.StatusOK || payNowAnswer(t, w)["state"] != "paid" {
		t.Fatalf("answer %d %s, want 200 paid", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "mollie_retrying") {
		t.Errorf("answered %s", w.Body.String())
	}
	if run.cancels != 1 || logIndex(run.log, "cancel:cst_wh/sub_wh") < 0 {
		t.Fatalf("cancels %d (log %v), want sub_wh cancelled once", run.cancels, run.log)
	}
	want := []string{"list", "mandate", "cancel:cst_wh/sub_wh", "list", "charge"}
	if strings.Join(run.log, " ") != strings.Join(want, " ") {
		t.Errorf("Mollie calls %v, want %v: every refusal read before the cancel, the payments read again after it, the charge last", run.log, want)
	}
	if len(run.mock.recurringPayments) != 1 {
		t.Fatalf("charges %d, want 1", len(run.mock.recurringPayments))
	}
	got := run.mock.recurringPayments[0]
	if got.mandateID != "mdt_saved" || got.amountCents != 2420 || !billing.IsPayNow(got.metadata) {
		t.Errorf("charged %s %d %v, want 2420 on mdt_saved as a Pay now", got.mandateID, got.amountCents, got.metadata)
	}
	if len(run.store.retries) != 0 {
		t.Errorf("a retry of Mollie's recorded (%v) with none held", run.store.retries)
	}
	if len(run.webhook.payments) != 1 || run.webhook.payments[0].Status != "paid" {
		t.Errorf("handed to the webhook's code: %v, want the paid Pay now", run.webhook.payments)
	}
}

// TestPayNowNeverOverridesARetryInProgress: Mollie holds its own retry of the failed renewal (a payment of sub_wh) open,
// pending or authorized, or paid and not booked yet. Nothing is cancelled and nothing charged: the retry is recorded on
// the row for the failure read, the answer is payment_in_progress, and the Billing read then says a payment is being
// processed and offers no Pay now. A paid retry already booked holds nothing (the control): that Pay now cancels and
// charges.
//
// MUTATION CHECK: leave Mollie's retries out of OpenAmountPaymentsHeld, and the in-progress cases cancel and charge;
// skip RecordMollieRetryPayment, and the read does not say processing.
func TestPayNowNeverOverridesARetryInProgress(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   string
		booked   bool
		refusing bool
	}{
		{"pending (a direct debit settling)", "pending", false, true},
		{"open", "open", false, true},
		{"authorized", "authorized", false, true},
		{"paid, not booked yet", "paid", false, true},
		{"paid and booked", "paid", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			row := payNowTeam(now)
			run := newOverrideRun(t, row, now, []billing.MolliePaymentSummary{mollieRetry("tr_mollie_retry", tc.status, *row.PaymentFailedAt)})
			if !tc.booked && tc.status == "paid" {
				run.store.unbooked["tr_mollie_retry"] = true
			}

			w := run.post(payNowBody)
			if !tc.refusing {
				if w.Code != http.StatusOK || run.cancels != 1 || len(run.mock.recurringPayments) != 1 {
					t.Fatalf("answer %d %s, cancels %d, charges %d; want the Pay now to go ahead", w.Code, w.Body.String(), run.cancels,
						len(run.mock.recurringPayments))
				}
				return
			}
			if w.Code != http.StatusConflict || payNowAnswer(t, w)["code"] != billing.PayNowInProgress {
				t.Fatalf("answer %d %s, want 409 payment_in_progress", w.Code, w.Body.String())
			}
			if run.cancels != 0 || len(run.mock.recurringPayments) != 0 || run.mock.firstPaymentCount != 0 || run.store.claims != 0 {
				t.Errorf("cancels %d, charges %d, checkouts %d, claims %d: want nothing", run.cancels, len(run.mock.recurringPayments),
					run.mock.firstPaymentCount, run.store.claims)
			}
			if len(run.store.retries) != 1 || run.store.retries[0] != "tr_mollie_retry" {
				t.Fatalf("recorded %v, want Mollie's retry tr_mollie_retry", run.store.retries)
			}
			if len(run.store.audits) != 0 {
				t.Errorf("an audit row for a Pay now that charged nothing: %v", run.store.audits)
			}
			after := run.store.rowNow()
			v, shown := payNowViewOf(&after, 14, now)
			if !shown || !v.PaymentProcessing || v.Available {
				t.Errorf("the Billing read after: processing %v, available %v; want a payment being processed, no Pay now", v.PaymentProcessing, v.Available)
			}
			// A second press is refused from the row, before Mollie is asked anything.
			reads := len(run.log)
			if w := run.post(payNowBody); w.Code != http.StatusConflict || payNowAnswer(t, w)["code"] != billing.PayNowInProgress {
				t.Errorf("second press: %d %s, want 409 payment_in_progress", w.Code, w.Body.String())
			}
			if len(run.log) != reads {
				t.Errorf("the second press asked Mollie %v", run.log[reads:])
			}
		})
	}
}

// TestPayNowARetryMadeBeforeTheCancelIsWaitedOn: Mollie makes its retry between the Pay now's first read of the payments
// and the cancellation. The read after the cancellation finds it: nothing is charged, the retry is recorded and the answer
// is payment_in_progress, so the retry and the Pay now are never both paid.
//
// MUTATION CHECK: skip the read after the cancellation (endMollieRetries returning nil at once), and the Pay now charges.
func TestPayNowARetryMadeBeforeTheCancelIsWaitedOn(t *testing.T) {
	now := time.Now().UTC()
	row := payNowTeam(now)
	run := newOverrideRun(t, row, now, nil, []billing.MolliePaymentSummary{mollieRetry("tr_mollie_retry", "pending", *row.PaymentFailedAt)})

	w := run.post(payNowBody)
	if w.Code != http.StatusConflict || payNowAnswer(t, w)["code"] != billing.PayNowInProgress {
		t.Fatalf("answer %d %s, want 409 payment_in_progress", w.Code, w.Body.String())
	}
	if run.cancels != 1 || len(run.mock.recurringPayments) != 0 || run.mock.firstPaymentCount != 0 || run.store.claims != 0 {
		t.Errorf("cancels %d, charges %d, checkouts %d, claims %d; want the cancellation only", run.cancels,
			len(run.mock.recurringPayments), run.mock.firstPaymentCount, run.store.claims)
	}
	if len(run.store.retries) != 1 || run.store.retries[0] != "tr_mollie_retry" {
		t.Errorf("recorded %v, want tr_mollie_retry", run.store.retries)
	}
}

// TestPayNowTheCancelNotDoneChargesNothing: a cancellation Mollie refused or did not answer may have left the
// subscription live, and its retries with it: nothing is charged, nothing claimed, no checkout, 502 mollie_unavailable
// (try again). A subscription Mollie ended in between ("has been cancelled") counts as cancelled: the Pay now goes on.
//
// MUTATION CHECK: ignore the cancellation's error, and the 503, timeout and 401 cases charge; treat "already cancelled"
// as an error, and that case is refused.
func TestPayNowTheCancelNotDoneChargesNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		charged bool
	}{
		{"Mollie answered 503", &mollie.BaseError{Status: http.StatusServiceUnavailable, Title: "Service Unavailable"}, false},
		{"no answer", errors.New("mollie cancel subscription: context deadline exceeded"), false},
		{"a key Mollie refused (401)", &mollie.BaseError{Status: http.StatusUnauthorized, Title: "Unauthorized"}, false},
		{"Mollie ended it in between", errors.New("mollie cancel subscription: 422 Unprocessable Entity: The subscription has been cancelled"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			run := newOverrideRun(t, payNowTeam(now), now)
			run.mock.cancelSubscription = func(ctx context.Context, customerID, subscriptionID string) error {
				run.cancels++
				run.log = append(run.log, "cancel:"+customerID+"/"+subscriptionID)
				return tc.err
			}

			w := run.post(payNowBody)
			if tc.charged {
				if w.Code != http.StatusOK || len(run.mock.recurringPayments) != 1 {
					t.Fatalf("answer %d %s, charges %d; want the Pay now to go on", w.Code, w.Body.String(), len(run.mock.recurringPayments))
				}
				return
			}
			if w.Code != http.StatusBadGateway || payNowAnswer(t, w)["code"] != payNowMollieUnavailable {
				t.Fatalf("answer %d %s, want 502 mollie_unavailable", w.Code, w.Body.String())
			}
			if len(run.mock.recurringPayments) != 0 || run.mock.firstPaymentCount != 0 || run.store.claims != 0 {
				t.Errorf("charges %d, checkouts %d, claims %d: want nothing", len(run.mock.recurringPayments), run.mock.firstPaymentCount, run.store.claims)
			}
			if n := strings.Count(strings.Join(run.log, " "), "list"); n != 1 {
				t.Errorf("the payments read %d times (log %v), want once: nothing after a cancellation not done", n, run.log)
			}
		})
	}
}

// TestPayNowTheReadAfterTheCancelFailsChargesNothing: the subscription is cancelled, and the payments cannot be read
// again: Mollie may have made a retry just before. Nothing is charged (502 mollie_unavailable); the next press finds the
// subscription ended and reads the payments again before it charges.
//
// MUTATION CHECK: charge when the read after the cancellation fails, and this charges.
func TestPayNowTheReadAfterTheCancelFailsChargesNothing(t *testing.T) {
	now := time.Now().UTC()
	run := newOverrideRun(t, payNowTeam(now), now)
	list := run.mock.listCustomerPayments
	run.mock.listCustomerPayments = func(ctx context.Context, customerID string, since time.Time) ([]billing.MolliePaymentSummary, error) {
		if run.canceled {
			run.log = append(run.log, "list failed")
			return nil, errors.New("connection reset by peer")
		}
		return list(ctx, customerID, since)
	}

	w := run.post(payNowBody)
	if w.Code != http.StatusBadGateway || payNowAnswer(t, w)["code"] != payNowMollieUnavailable {
		t.Fatalf("answer %d %s, want 502 mollie_unavailable", w.Code, w.Body.String())
	}
	if run.cancels != 1 || len(run.mock.recurringPayments) != 0 || run.mock.firstPaymentCount != 0 || run.store.claims != 0 {
		t.Errorf("cancels %d, charges %d, checkouts %d, claims %d; want the cancellation only", run.cancels,
			len(run.mock.recurringPayments), run.mock.firstPaymentCount, run.store.claims)
	}

	// The next press: the subscription is ended now, the payments readable, nothing held: it charges, cancelling nothing.
	run.mock.listCustomerPayments = list
	if w := run.post(payNowBody); w.Code != http.StatusOK || payNowAnswer(t, w)["state"] != "paid" {
		t.Fatalf("next press: %d %s, want 200 paid", w.Code, w.Body.String())
	}
	if run.cancels != 1 || len(run.mock.recurringPayments) != 1 {
		t.Errorf("cancels %d, charges %d; want no second cancellation and one charge", run.cancels, len(run.mock.recurringPayments))
	}
}

// TestPayNowEndsMollieRetriesThenOpensTheCheckout: with no saved payment method Mollie states valid (revoked, pending),
// or a direct debit too close to the move to the free plan, the Pay now opens Mollie's checkout for the open amount, as
// for an ended subscription, and cancels the live subscription first: a checkout paid while Mollie still retries could be
// paid twice.
//
// MUTATION CHECK: open the checkout before endMollieRetries, and the order fails (and a live subscription is left
// retrying beside the checkout).
func TestPayNowEndsMollieRetriesThenOpensTheCheckout(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mandate  func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error)
		failedAt time.Duration
	}{
		{"the saved card revoked (410)", func(context.Context, string, string) (billing.MollieMandate, error) {
			return billing.MollieMandate{}, &mollie.BaseError{Status: http.StatusGone, Title: "Gone"}
		}, 26 * time.Hour},
		{"the saved mandate pending", func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
			return billing.MollieMandate{ID: mandateID, Method: "creditcard", Status: "pending"}, nil
		}, 26 * time.Hour},
		{"a direct debit on day 7", func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
			return billing.MollieMandate{ID: mandateID, Method: "directdebit", Status: "valid"}, nil
		}, 7 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			row := payNowTeam(now)
			failed := now.Add(-tc.failedAt).Truncate(time.Microsecond)
			row.PaymentFailedAt = &failed
			run := newOverrideRun(t, row, now)
			mandate := tc.mandate
			run.mock.getMandate = func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
				run.log = append(run.log, "mandate")
				return mandate(ctx, customerID, mandateID)
			}

			w := run.post(payNowBody)
			body := payNowAnswer(t, w)
			if w.Code != http.StatusOK || body["state"] != "checkout" || body["checkout_url"] != "https://checkout.example/x" {
				t.Fatalf("answer %d %s, want 200 checkout", w.Code, w.Body.String())
			}
			if run.mock.firstPaymentCount != 1 || run.mock.firstPaymentAmountCents != 2420 || run.mock.firstPaymentMetadata["type"] != billing.PaymentTypeDunningCure {
				t.Errorf("checkouts %d asking %d as %q, want one asking 2420 as dunning_cure", run.mock.firstPaymentCount,
					run.mock.firstPaymentAmountCents, run.mock.firstPaymentMetadata["type"])
			}
			cancel, checkout := logIndex(run.log, "cancel:cst_wh/sub_wh"), logIndex(run.log, "checkout")
			if cancel < 0 || checkout < cancel {
				t.Errorf("Mollie calls %v, want the subscription cancelled before the checkout opens", run.log)
			}
			if len(run.mock.recurringPayments) != 0 {
				t.Errorf("charged %d on a mandate that cannot be charged", len(run.mock.recurringPayments))
			}
		})
	}
}

// TestPayNowLiveSubscriptionRefusalsCancelNothing: every refusal is decided before Mollie's subscription is cancelled. A
// page showing another amount, one of Pulse's payments held at Mollie (the card change's checkout left open), the
// payments or the saved mandate unreadable: nothing is cancelled, so Mollie's own retries stay as they were.
//
// MUTATION CHECK: cancel before the amount check (or before the first read of the payments, or of the mandate), and the
// matching case cancels.
func TestPayNowLiveSubscriptionRefusalsCancelNothing(t *testing.T) {
	down := errors.New("connection reset by peer")
	for _, tc := range []struct {
		name   string
		body   string
		set    func(*overrideRun)
		status int
		code   string
	}{
		{"the page showed another amount", `{"amount_cents":1210,"currency":"EUR"}`, nil, http.StatusConflict, billing.PayNowAmountChanged},
		{"the card change's checkout open at Mollie", "", func(r *overrideRun) {
			r.mock.listCustomerPayments = func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) {
				return []billing.MolliePaymentSummary{{ID: "tr_cure", Status: "open", Metadata: map[string]string{"org_id": "org-paynow", "type": "dunning_cure"}}}, nil
			}
		}, http.StatusConflict, billing.PayNowInProgress},
		{"the payments unreadable", "", func(r *overrideRun) {
			r.mock.listCustomerPayments = func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) { return nil, down }
		}, http.StatusBadGateway, payNowMollieUnavailable},
		{"the saved mandate unreadable", "", func(r *overrideRun) {
			r.mock.getMandate = func(context.Context, string, string) (billing.MollieMandate, error) {
				return billing.MollieMandate{}, &mollie.BaseError{Status: http.StatusServiceUnavailable}
			}
		}, http.StatusBadGateway, payNowMollieUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			run := newOverrideRun(t, payNowTeam(now), now)
			if tc.set != nil {
				tc.set(run)
			}
			body := tc.body
			if body == "" {
				body = payNowBody
			}
			w := run.post(body)
			if w.Code != tc.status || payNowAnswer(t, w)["code"] != tc.code {
				t.Fatalf("answer %d %s, want %d %s", w.Code, w.Body.String(), tc.status, tc.code)
			}
			if run.cancels != 0 || len(run.mock.recurringPayments) != 0 || run.mock.firstPaymentCount != 0 {
				t.Errorf("cancels %d, charges %d, checkouts %d: want nothing", run.cancels, len(run.mock.recurringPayments), run.mock.firstPaymentCount)
			}
			if len(run.store.retries) != 0 {
				t.Errorf("recorded %v as Mollie's retry: none of these is", run.store.retries)
			}
		})
	}
}

// TestPayNowEndedSubscriptionWithARetryStillSettling: Mollie's subscription is already ended (cancelled by an earlier Pay
// now, say) and a retry it made just before is still settling: the Pay now cancels nothing, charges nothing, records
// the retry and answers payment_in_progress.
//
// MUTATION CHECK: check Mollie's retries only while the subscription is live, and this charges.
func TestPayNowEndedSubscriptionWithARetryStillSettling(t *testing.T) {
	now := time.Now().UTC()
	row := payNowTeam(now)
	run := newOverrideRun(t, row, now, []billing.MolliePaymentSummary{mollieRetry("tr_mollie_retry", "pending", *row.PaymentFailedAt)})
	run.canceled = true

	w := run.post(payNowBody)
	if w.Code != http.StatusConflict || payNowAnswer(t, w)["code"] != billing.PayNowInProgress {
		t.Fatalf("answer %d %s, want 409 payment_in_progress", w.Code, w.Body.String())
	}
	if run.cancels != 0 || len(run.mock.recurringPayments) != 0 || run.store.claims != 0 {
		t.Errorf("cancels %d, charges %d, claims %d: want nothing", run.cancels, len(run.mock.recurringPayments), run.store.claims)
	}
	if len(run.store.retries) != 1 || run.store.retries[0] != "tr_mollie_retry" {
		t.Errorf("recorded %v, want tr_mollie_retry", run.store.retries)
	}
}

// TestPayNowMollieRetryNeverRecordedForAnotherFailure: the record of Mollie's retry is a compare-and-set on the failure
// the Pay now read, so a failure that ended (or changed) meanwhile is never given one. Kept by the fake as by
// database.RecordMollieRetryPayment, whose SQL TestBillingMollieRetryRecordAndEnd runs.
func TestPayNowMollieRetryNeverRecordedForAnotherFailure(t *testing.T) {
	now := time.Now().UTC()
	store := &payNowFakeStore{row: payNowTeam(now)}
	other := now.Add(-72 * time.Hour)
	if ok, err := store.RecordMollieRetryPayment(context.Background(), "org-paynow", other, "tr_mollie_retry"); err != nil || ok {
		t.Fatalf("recorded for another failure = %v (%v), want refused", ok, err)
	}
	if ok, _ := store.RecordMollieRetryPayment(context.Background(), "org-paynow", *store.row.PaymentFailedAt, "tr_mollie_retry"); !ok {
		t.Fatal("not recorded for the failure read")
	}
	if ok, _ := store.RecordMollieRetryPayment(context.Background(), "org-paynow", *store.row.PaymentFailedAt, "tr_mollie_retry"); ok {
		t.Error("recorded the same retry twice")
	}
}
