//go:build !community

package jobs

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The takeover of a failed renewal that Mollie leaves unretried while its subscription stays active (migration 330),
// through the reconciler and the billing pass, without a database: the in-memory store and the Mollie fake of
// billing_renewal_retry_test.go, whose shared log shows the order of claim, cancellation and join. The SQL is tested in
// billing_renewal_retry_db_test.go and internal/database.

// takeoverWorld is a team whose direct-debit renewal failed at renewalDeclinedAt while Mollie's subscription stayed
// active, with no try of Pulse's: Mollie lists the failed renewal and nothing since.
func takeoverWorld() *renewalWorld {
	failed := renewalDeclinedAt
	w := newRenewalWorld(&database.OrganizationBilling{
		OrganizationID: "org-1", BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1", BillingMandateID: "mdt_sepa",
		BillingCountry: "BE", PlanID: "business", BillingInterval: "month", PageviewLimit: 100000,
		SubscriptionStatus: billingstate.StatusPastDue, PaymentFailedAt: &failed,
	})
	w.mollie.sched = billing.MollieSchedule{Status: "active", AmountCents: 1500, Currency: "EUR"}
	w.mollie.payments = []billing.MolliePaymentSummary{{ID: "tr_renewal", Status: "failed", SubscriptionID: "sub_1",
		MandateID: "mdt_sepa", Method: "directdebit", CreatedAt: renewalDeclinedAt.Add(-4 * time.Second), Metadata: map[string]string{}}}
	w.mollie.mandates["mdt_sepa"] = billing.MollieMandate{ID: "mdt_sepa", Method: "directdebit", Status: "valid"}
	return w
}

// reconcile is the reconciler's hourly read of the team: its subscription as the Mollie fake states it now, then the
// renewal tries' part.
func (w *renewalWorld) reconcile(t *testing.T, now time.Time) {
	t.Helper()
	sched, err := w.mollie.GetSubscription(context.Background(), "cst_1", "sub_1")
	if err != nil {
		t.Fatalf("read the subscription: %v", err)
	}
	w.reconcileWith(sched, now)
}

func (w *renewalWorld) reconcileWith(sched billing.MollieSchedule, now time.Time) {
	reconcileRenewalRetries(context.Background(), w.store, w.mollie, database.ReconcileSubject{OrganizationID: "org-1",
		BillingCustomerID: "cst_1", SubscriptionID: "sub_1", SubscriptionStatus: billingstate.StatusPastDue}, sched, now)
}

func hasEntry(log []string, prefix string) bool {
	for _, e := range log {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}

// TestRenewalTakeoverThroughTheReconciler: inside the two days the reconciler leaves Mollie's active subscription
// alone, without even taking the lock; two days on, with no newer charge at Mollie, it claims the takeover, ends the
// subscription with Pay now's cancellation and lets the team join with none of its five tries used, the first at once,
// under the team's billing lock, and counts taken_over once. The failure stays, so the day-14 move to the free plan is
// unchanged. The next hours change nothing (the subscription has ended and the team is on the tries, and even a stale
// read of an active subscription takes nothing over again), and the billing pass makes the first try at once, on the
// failed renewal's own mandate.
//
// MUTATION CHECK: call JoinRenewalRetries before the claim (no takeover recorded), and the team joins with two tries
// used; drop the cancellation, and Mollie's subscription stays active and the log shows no cancel.
func TestRenewalTakeoverThroughTheReconciler(t *testing.T) {
	w := takeoverWorld()
	taken := renewalRetryCount(t, metrics.RenewalRetryTakenOver)
	scheduled := renewalRetryCount(t, metrics.RenewalRetryScheduled)

	w.reconcile(t, renewalDeclinedAt.Add(47*time.Hour))
	if len(w.log) != 0 || billing.RenewalRetriesJoined(w.ob) || w.ob.RenewalTakeoverAt != nil {
		t.Fatalf("47 hours after the failure: log %v, takeover %v; want Mollie's subscription left alone", w.log, w.ob.RenewalTakeoverAt)
	}

	at := renewalDeclinedAt.Add(49 * time.Hour)
	w.reconcile(t, at)
	if want := "lock:org-1 takeover:org-1 cancel:sub_1 start:org-1:0 unlock:org-1"; strings.Join(w.log, " ") != want {
		t.Fatalf("log = %q, want %q: claimed, cancelled, then joined, under the team's billing lock", strings.Join(w.log, " "), want)
	}
	ob := w.ob
	if ob.RenewalTakeoverAt == nil || !ob.RenewalTakeoverAt.Equal(at) || ob.RenewalRetries != 0 || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(at) {
		t.Fatalf("after the takeover: takeover %v, tries %d, due %v; want the takeover at %v, none used, the first at once",
			ob.RenewalTakeoverAt, ob.RenewalRetries, ob.RenewalRetryAt, at)
	}
	if !ob.PaymentFailedAt.Equal(renewalDeclinedAt) || !billing.DunningDeadline(*ob.PaymentFailedAt, 0).Equal(renewalDeclinedAt.AddDate(0, 0, 14)) {
		t.Errorf("the failure moved to %v: the day-14 move to the free plan must still count from %v", ob.PaymentFailedAt, renewalDeclinedAt)
	}
	if next, ok := billing.NextRenewalTry(ob); !ok || !next.Equal(at) {
		t.Errorf("the Billing page's next try = %v, %v; want the takeover's first, %v", next, ok, at)
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryTakenOver) - taken; d != 1 {
		t.Errorf("taken_over counted %v, want 1", d)
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryScheduled) - scheduled; d != 1 {
		t.Errorf("scheduled counted %v, want 1", d)
	}

	w.log = nil
	w.reconcile(t, at.Add(time.Hour)) // the subscription Pulse ended
	w.reconcileWith(billing.MollieSchedule{SubscriptionID: "sub_1", Status: "active"}, at.Add(2*time.Hour))
	if hasEntry(w.log, "takeover:") || hasEntry(w.log, "cancel") || hasEntry(w.log, "start:") {
		t.Errorf("later passes acted again: %v", w.log)
	}
	if ob.RenewalRetries != 0 || !ob.RenewalRetryAt.Equal(at) || !ob.RenewalTakeoverAt.Equal(at) {
		t.Errorf("later passes changed the tries: %d, due %v, takeover %v", ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalTakeoverAt)
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryTakenOver) - taken; d != 1 {
		t.Errorf("taken_over counted %v after the later passes, want 1", d)
	}

	w.pass(at.Add(time.Hour))
	if len(w.mollie.charges) != 1 || w.mollie.charges[0].metadata["try"] != "1" || w.mollie.charges[0].mandateID != "mdt_sepa" ||
		w.mollie.charges[0].metadata["renewal_payment_id"] != "tr_renewal" {
		t.Errorf("tries %+v; want one, try 1 of 5 of the failed renewal, on its own direct-debit mandate", w.mollie.charges)
	}
}

// TestRenewalTakeoverWaitsTwoDaysFromMolliesNewestRetry: each charge Mollie makes of the subscription starts the two
// days again. Mollie retried 30 hours after the failure and then went quiet: the reconciler waits 47 hours after that
// retry, and takes the renewal over 49 hours after it, counted from then. A retry made within the last two days leaves
// the renewal to Mollie however old the failure is.
//
// MUTATION CHECK: keep the clock at the failure in takeOverRenewal (ignore billing.MollieQuietSince), and the renewal
// Mollie retried within the last two days is taken over.
func TestRenewalTakeoverWaitsTwoDaysFromMolliesNewestRetry(t *testing.T) {
	retried := renewalDeclinedAt.Add(30 * time.Hour)
	retry := billing.MolliePaymentSummary{ID: "tr_mollie_retry", Status: "failed", SubscriptionID: "sub_1", MandateID: "mdt_sepa",
		Method: "directdebit", CreatedAt: retried, Metadata: map[string]string{}}

	t.Run("retried once, then quiet for two days", func(t *testing.T) {
		w := takeoverWorld()
		w.mollie.payments = append(w.mollie.payments, retry)
		for _, at := range []time.Time{renewalDeclinedAt.Add(49 * time.Hour), retried.Add(47 * time.Hour)} {
			w.reconcile(t, at)
			if hasEntry(w.log, "takeover:") || hasEntry(w.log, "cancel") || billing.RenewalRetriesJoined(w.ob) {
				t.Fatalf("at %v, %v after Mollie's retry: log %v; want the renewal left to Mollie", at, at.Sub(retried), w.log)
			}
		}
		at := retried.Add(49 * time.Hour)
		w.reconcile(t, at)
		if !hasEntry(w.log, "cancel:sub_1") || w.ob.RenewalTakeoverAt == nil || !w.ob.RenewalTakeoverAt.Equal(at) ||
			w.ob.RenewalRetries != 0 || w.ob.RenewalRetryAt == nil || !w.ob.RenewalRetryAt.Equal(at) {
			t.Fatalf("two days after Mollie's retry: log %v, takeover %v, tries %d, due %v; want taken over at %v, none used, the first at once",
				w.log, w.ob.RenewalTakeoverAt, w.ob.RenewalRetries, w.ob.RenewalRetryAt, at)
		}
	})

	t.Run("retried within the last two days", func(t *testing.T) {
		w := takeoverWorld()
		late := retry
		late.CreatedAt = renewalDeclinedAt.Add(100 * time.Hour)
		w.mollie.payments = append(w.mollie.payments, late)
		w.reconcile(t, late.CreatedAt.Add(20*time.Hour))
		if hasEntry(w.log, "takeover:") || hasEntry(w.log, "cancel") || billing.RenewalRetriesJoined(w.ob) || w.mollie.sched.Status != "active" {
			t.Errorf("five days after the failure, 20 hours after Mollie's retry: log %v; want the renewal left to Mollie", w.log)
		}
	})
}

// TestRenewalTakeoverWaitsWhileAPaymentIsInProgress: a payment of the team Mollie holds in progress holds the takeover
// back however long Mollie has been quiet: its own retry still pending, or a card-change checkout still open. Nothing is
// claimed, cancelled or joined.
//
// MUTATION CHECK: drop the OpenAmountPaymentsHeld condition from takeOverRenewal, and both are taken over.
func TestRenewalTakeoverWaitsWhileAPaymentIsInProgress(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payment billing.MolliePaymentSummary
	}{
		{"Mollie's retry is pending", billing.MolliePaymentSummary{ID: "tr_mollie_retry", Status: "pending", SubscriptionID: "sub_1",
			MandateID: "mdt_sepa", Method: "directdebit", CreatedAt: renewalDeclinedAt.Add(30 * time.Hour), Metadata: map[string]string{}}},
		{"a card-change checkout is open", billing.MolliePaymentSummary{ID: "tr_checkout", Status: "open",
			CreatedAt: renewalDeclinedAt.Add(48 * time.Hour), Metadata: map[string]string{"org_id": "org-1", "type": billing.PaymentTypeDunningCure}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := takeoverWorld()
			w.mollie.payments = append(w.mollie.payments, tc.payment)
			w.reconcile(t, renewalDeclinedAt.Add(5*24*time.Hour))
			if hasEntry(w.log, "takeover:") || hasEntry(w.log, "cancel") || hasEntry(w.log, "start:") ||
				billing.RenewalRetriesJoined(w.ob) || w.ob.RenewalTakeoverAt != nil || w.mollie.sched.Status != "active" {
				t.Errorf("log %v, takeover %v, subscription %s; want nothing taken over while a payment is in progress",
					w.log, w.ob.RenewalTakeoverAt, w.mollie.sched.Status)
			}
		})
	}
}

// TestRenewalTakeoverACancellationThatFails: a cancellation Mollie does not answer, or refuses, joins nothing and gives
// the claim back (counted deferred, or error for a refusal that says nothing of the team); the next pass, with Mollie
// answering, takes the renewal over, counted from then.
//
// MUTATION CHECK: drop the ReleaseRenewalTakeover call, and the takeover stays recorded on a team that joined nothing;
// join on a failed cancellation, and the team is on the tries while Mollie's subscription may still charge.
func TestRenewalTakeoverACancellationThatFails(t *testing.T) {
	w := takeoverWorld()
	deferred := renewalRetryCount(t, metrics.RenewalRetryDeferred)
	errs := renewalRetryCount(t, metrics.RenewalRetryError)
	taken := renewalRetryCount(t, metrics.RenewalRetryTakenOver)

	w.mollie.cancelErr = mollieAnswer(503)
	w.reconcile(t, renewalDeclinedAt.Add(49*time.Hour))
	if want := "lock:org-1 takeover:org-1 cancel failed:sub_1 release-takeover:org-1 unlock:org-1"; strings.Join(w.log, " ") != want {
		t.Fatalf("log = %q, want %q", strings.Join(w.log, " "), want)
	}
	if billing.RenewalRetriesJoined(w.ob) || w.ob.RenewalTakeoverAt != nil {
		t.Fatalf("after a cancellation Mollie did not answer: tries %d/%v, takeover %v; want nothing joined, the claim given back",
			w.ob.RenewalRetries, w.ob.RenewalRetryAt, w.ob.RenewalTakeoverAt)
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryDeferred) - deferred; d != 1 {
		t.Errorf("deferred counted %v, want 1", d)
	}

	w.mollie.cancelErr = mollieAnswer(401)
	w.reconcile(t, renewalDeclinedAt.Add(50*time.Hour))
	if billing.RenewalRetriesJoined(w.ob) || w.ob.RenewalTakeoverAt != nil {
		t.Fatalf("after a refused cancellation: tries %d/%v, takeover %v; want nothing joined", w.ob.RenewalRetries, w.ob.RenewalRetryAt, w.ob.RenewalTakeoverAt)
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryError) - errs; d != 1 {
		t.Errorf("error counted %v, want 1", d)
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryTakenOver) - taken; d != 0 {
		t.Errorf("taken_over counted %v for cancellations that failed, want 0", d)
	}

	w.mollie.cancelErr = nil
	at := renewalDeclinedAt.Add(51 * time.Hour)
	w.reconcile(t, at)
	if w.ob.RenewalTakeoverAt == nil || !w.ob.RenewalTakeoverAt.Equal(at) || w.ob.RenewalRetries != 0 || !w.ob.RenewalRetryAt.Equal(at) {
		t.Errorf("once Mollie answers: takeover %v, tries %d, due %v; want taken over at %v, none used, the first at once",
			w.ob.RenewalTakeoverAt, w.ob.RenewalRetries, w.ob.RenewalRetryAt, at)
	}
}

// TestRenewalTakeoverAPassThatStoppedAfterTheCancellation: the takeover is claimed before Mollie is asked, so a pass that
// stopped between the cancellation and the join leaves the next pass an ended subscription and the takeover's moment:
// the team joins counted from the takeover, the first try at once, never with the days since the failure used.
func TestRenewalTakeoverAPassThatStoppedAfterTheCancellation(t *testing.T) {
	w := takeoverWorld()
	takenAt := renewalDeclinedAt.Add(49 * time.Hour)
	w.ob.RenewalTakeoverAt = &takenAt
	w.mollie.sched.Status = "canceled"

	w.reconcile(t, takenAt.Add(3*time.Hour))
	if want := "lock:org-1 start:org-1:0 unlock:org-1"; strings.Join(w.log, " ") != want {
		t.Fatalf("log = %q, want %q: joined once, with none used", strings.Join(w.log, " "), want)
	}
	if !w.ob.RenewalRetryAt.Equal(takenAt) {
		t.Errorf("first try due %v, want at the takeover, %v", w.ob.RenewalRetryAt, takenAt)
	}
}

// TestRenewalTakeoverTriesCountFromIt: a taken-over team's fifth try, due four days after the takeover and six after
// the failure, is made on a card; the days of a team not taken over are over by then. A direct debit keeps the margin a
// Pay now keeps: the same try on the failed renewal's direct-debit mandate is not made, and the tries end, so nothing
// can still be settling when day 14 moves the team to the free plan.
//
// MUTATION CHECK: measure renewalRetryDaysOver from payment_failed_at alone, and the card's fifth try ends unmade; drop
// the RenewalTryDirectDebitTooLate check, and the direct debit is charged.
func TestRenewalTakeoverTriesCountFromIt(t *testing.T) {
	takenAt := renewalDeclinedAt.Add(49 * time.Hour)
	fifthDue := takenAt.Add(4*24*time.Hour + time.Hour)
	now := fifthDue.Add(time.Hour)
	fifth := func(takeover bool) func(*database.OrganizationBilling) {
		return func(ob *database.OrganizationBilling) {
			ob.RenewalRetries, ob.RenewalRetryAt = 4, &fifthDue
			if takeover {
				ob.RenewalTakeoverAt = &takenAt
			}
		}
	}

	if d := screenRenewalRetry(dueRenewalTry(fifth(true)), now); d.action != renewalRetryTry {
		t.Fatalf("taken over: %+v, want the fifth try made", d)
	}
	if d := screenRenewalRetry(dueRenewalTry(fifth(false)), now); d.action != renewalRetryEnd {
		t.Fatalf("not taken over: %+v, want the days for the tries over", d)
	}

	card := newRenewalWorld(dueRenewalTry(fifth(true)))
	card.pass(now)
	if len(card.mollie.charges) != 1 || card.mollie.charges[0].metadata["try"] != "5" {
		t.Errorf("card: tries %+v, want the fifth made", card.mollie.charges)
	}

	stopped := renewalRetryCount(t, metrics.RenewalRetryStopped)
	sepa := newRenewalWorld(dueRenewalTry(fifth(true)))
	sepa.mollie.payments[0].Method, sepa.mollie.payments[0].MandateID = "directdebit", "mdt_sepa"
	sepa.mollie.mandates["mdt_sepa"] = billing.MollieMandate{ID: "mdt_sepa", Method: "directdebit", Status: "valid"}
	sepa.pass(now)
	if len(sepa.mollie.charges) != 0 || sepa.ob.RenewalRetryAt != nil || !hasEntry(sepa.log, "end:") {
		t.Errorf("direct debit: tries %+v, due %v, log %v; want none made and the tries ended", sepa.mollie.charges, sepa.ob.RenewalRetryAt, sepa.log)
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryStopped) - stopped; d != 1 {
		t.Errorf("stopped counted %v, want 1", d)
	}
}
