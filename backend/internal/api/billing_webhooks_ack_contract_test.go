//go:build !community

package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

func ackCount(t *testing.T, door string) float64 {
	t.Helper()
	c, err := metrics.BillingWebhookAcks.GetMetricWithLabelValues(door)
	if err != nil {
		t.Fatalf("GetMetricWithLabelValues(%q): %v", door, err)
	}
	return counterValue(t, c.(prometheus.Counter))
}

// TestBillingWebhookAckContract_EveryTwoHundredIsAttributable is the design's D4
// three-door test.
//
// The rule: every 2xx returned to a payment provider must leave through exactly one
// of three doors — a completed claim, a duplicate the ledger already recorded, or a
// member of the CLOSED safe-ignore list. Doors 1 and 2 are the same observable fact
// (the ledger holds a done row) and are collapsed.
//
// 🔴 Why this is checked from the OUTSIDE rather than by reading the code: the
// 15-08-2026 incident was a handler that returned 200 while persisting nothing, and
// a test that asks the handler what it did would have believed it. recordAck reads
// the claim LEDGER — the durable record — so a handler that is wrong about itself is
// caught. And because `unattributed` is a warmed counter that must stay at zero, the
// next quietly-acking path cannot be added without either declaring a safe-ignore
// reason (a visible, reviewable act) or lighting up a counter this test asserts on.
func TestBillingWebhookAckContract_EveryTwoHundredIsAttributable(t *testing.T) {
	db := webhookTestDB(t)
	router := newWebhookRouter(db)

	// Every branch the dispatch table can route, plus the envelope's own ack paths.
	cases := []struct {
		name     string
		payment  func(orgID, paymentID string) *mollie.Payment
		seedRow  bool
		wantCode int
		wantDoor string
	}{
		{
			name: "paid first payment — completed claim",
			payment: func(orgID, paymentID string) *mollie.Payment {
				p := paidFirstPayment(orgID, paymentID)
				paidAt := time.Now().UTC()
				p.PaidAt = &paidAt
				return p
			},
			seedRow: true, wantCode: http.StatusOK, wantDoor: ackLedgerDone,
		},
		{
			name: "paid renewal — completed claim",
			payment: func(orgID, paymentID string) *mollie.Payment {
				return paidRenewalPayment(orgID, paymentID, "sub_wh", time.Now().UTC())
			},
			seedRow: true, wantCode: http.StatusOK, wantDoor: ackLedgerDone,
		},
		{
			name: "canceled payment — safe ignore",
			payment: func(orgID, paymentID string) *mollie.Payment {
				p := &mollie.Payment{ID: paymentID, Status: "canceled",
					Amount:   &mollie.Amount{Currency: "EUR", Value: "8.47"},
					Metadata: map[string]interface{}{"org_id": orgID}}
				p.CustomerID = "cst_wh"
				return p
			},
			seedRow: true, wantCode: http.StatusOK, wantDoor: ackSafeIgnore,
		},
		{
			name: "non-subscription failure — safe ignore",
			payment: func(orgID, paymentID string) *mollie.Payment {
				p := &mollie.Payment{ID: paymentID, Status: "failed",
					Amount:   &mollie.Amount{Currency: "EUR", Value: "8.47"},
					Metadata: map[string]interface{}{"org_id": orgID}}
				p.CustomerID = "cst_wh"
				return p
			},
			seedRow: true, wantCode: http.StatusOK, wantDoor: ackSafeIgnore,
		},
		{
			name: "paid payment matching no handler — safe ignore",
			payment: func(orgID, paymentID string) *mollie.Payment {
				// paid, but no subscription id, not a first sequence, no type metadata.
				p := &mollie.Payment{ID: paymentID, Status: "paid",
					Amount:   &mollie.Amount{Currency: "EUR", Value: "8.47"},
					Metadata: map[string]interface{}{"org_id": orgID}}
				p.CustomerID = "cst_wh"
				return p
			},
			seedRow: true, wantCode: http.StatusOK, wantDoor: ackSafeIgnore,
		},
		{
			name: "unhandled payment status — safe ignore",
			payment: func(orgID, paymentID string) *mollie.Payment {
				p := &mollie.Payment{ID: paymentID, Status: "open",
					Amount:   &mollie.Amount{Currency: "EUR", Value: "8.47"},
					Metadata: map[string]interface{}{"org_id": orgID}}
				p.CustomerID = "cst_wh"
				return p
			},
			seedRow: true, wantCode: http.StatusOK, wantDoor: ackSafeIgnore,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			if tc.seedRow {
				seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 10000,
					billing.ChargeDateFromTime(time.Now().AddDate(0, 0, 7)))
			}
			paymentID := "tr_ack_" + orgID

			mock := &mockMollie{
				getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
					return tc.payment(orgID, paymentID), nil
				},
				getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
					return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active",
						NextChargeOn: billing.ChargeDateFromTime(time.Now().AddDate(0, 1, 0))}, nil
				},
			}
			billing.SetMollieClientForTest(mock)
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

			beforeDoor := ackCount(t, tc.wantDoor)
			beforeUnattributed := ackCount(t, ackUnattributed)

			w := postWebhook(router, paymentID)
			if w.Code != tc.wantCode {
				t.Fatalf("code = %d, want %d (body %s)", w.Code, tc.wantCode, w.Body.String())
			}
			if got := ackCount(t, tc.wantDoor); got != beforeDoor+1 {
				t.Errorf("door %q count = %v, want %v — this 2xx was not attributed to the door it should have left by",
					tc.wantDoor, got, beforeDoor+1)
			}
			if got := ackCount(t, ackUnattributed); got != beforeUnattributed {
				t.Errorf("unattributed rose to %v — a 2xx was returned with no durable record and no declared safe-ignore reason", got)
			}
		})
	}
}

// TestBillingWebhookAckContract_EnvelopeAcksAreAttributed covers the two 2xx paths
// that never reach the dispatch table at all — they are still 2xx to a payment
// provider and must still be attributable.
func TestBillingWebhookAckContract_EnvelopeAcksAreAttributed(t *testing.T) {
	db := webhookTestDB(t)
	router := newWebhookRouter(db)

	t.Run("no payment id in the form", func(t *testing.T) {
		before := ackCount(t, ackSafeIgnore)
		beforeUn := ackCount(t, ackUnattributed)
		if w := postWebhook(router, ""); w.Code != http.StatusOK {
			t.Fatalf("code = %d, want 200", w.Code)
		}
		if got := ackCount(t, ackSafeIgnore); got != before+1 {
			t.Errorf("safe_ignore = %v, want %v", got, before+1)
		}
		if got := ackCount(t, ackUnattributed); got != beforeUn {
			t.Errorf("unattributed rose to %v", got)
		}
	})

	t.Run("payment not found at Mollie (test residue / not ours)", func(t *testing.T) {
		mock := &mockMollie{
			getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
				return nil, errMollieNotFoundForTest{}
			},
		}
		billing.SetMollieClientForTest(mock)
		t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

		before := ackCount(t, ackSafeIgnore)
		beforeUn := ackCount(t, ackUnattributed)
		if w := postWebhook(router, "tr_gone"); w.Code != http.StatusOK {
			t.Fatalf("code = %d, want 200", w.Code)
		}
		if got := ackCount(t, ackSafeIgnore); got != before+1 {
			t.Errorf("safe_ignore = %v, want %v", got, before+1)
		}
		if got := ackCount(t, ackUnattributed); got != beforeUn {
			t.Errorf("unattributed rose to %v", got)
		}
	})
}

// errMollieNotFoundForTest satisfies isMollieNotFound's detection.
type errMollieNotFoundForTest struct{}

func (errMollieNotFoundForTest) Error() string { return "404 Not Found: no such payment" }

// TestBillingWebhookAckContract_UnattributedIsReachable tests the DETECTOR, not the
// behaviour.
//
// Every other case here is a 2xx that genuinely is attributable, so all of them
// would still pass if recordAck simply answered "ledger_done" to everything — the
// detector would be broken and the suite green, which is the exact shape of false
// green this codebase has been burned by (a read cannot verify a write; a negative
// needs its positive). This drives recordAck with a payment that has NO ledger row
// and NO declared safe-ignore reason and requires it to say so.
//
// There is deliberately no production path that produces this. That is the point:
// the day one appears, this is the counter that names it.
func TestBillingWebhookAckContract_UnattributedIsReachable(t *testing.T) {
	db := webhookTestDB(t)
	deps := webhookDeps{db: db}

	before := ackCount(t, ackUnattributed)
	door := deps.recordAck(context.Background(), http.StatusOK, "tr_no_such_payment_anywhere", "")

	if door != ackUnattributed {
		t.Errorf("door = %q, want %q — a 2xx with no ledger row and no declared reason must be reported as unattributed, not assumed fine",
			door, ackUnattributed)
	}
	if got := ackCount(t, ackUnattributed); got != before+1 {
		t.Errorf("unattributed = %v, want %v — the counter the alert reads did not move", got, before+1)
	}
}

// TestBillingWebhookAckContract_NonSuccessIsNotCounted: a 500 is not an ack. Counting
// one would inflate the door totals and, worse, make `unattributed` fire on every
// legitimate retry request.
func TestBillingWebhookAckContract_NonSuccessIsNotCounted(t *testing.T) {
	db := webhookTestDB(t)
	deps := webhookDeps{db: db}

	before := map[string]float64{}
	for _, d := range webhookAckDoors {
		before[d] = ackCount(t, d)
	}
	if door := deps.recordAck(context.Background(), http.StatusInternalServerError, "tr_failed", ""); door != "" {
		t.Errorf("door = %q, want empty for a non-2xx", door)
	}
	for _, d := range webhookAckDoors {
		if got := ackCount(t, d); got != before[d] {
			t.Errorf("door %q moved on a 500: %v -> %v", d, before[d], got)
		}
	}
}

// TestBillingWebhookAckDoorsAreWarmed: `unattributed` must be scrapeable at 0 from
// process start. It fires for the first time on exactly the event it exists to
// catch, and a CounterVec cell born at 1 is never seen by an increase()>0 rule —
// which is how the alert would be silent on its one job.
func TestBillingWebhookAckDoorsAreWarmed(t *testing.T) {
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	seen := map[string]bool{}
	for _, mf := range mfs {
		if mf.GetName() != "pulse_billing_webhook_acks_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "door" {
					seen[l.GetValue()] = true
				}
			}
		}
	}
	for _, door := range webhookAckDoors {
		if !seen[door] {
			t.Errorf("door %q has no warmed series — the first occurrence would be invisible to increase()>0", door)
		}
	}
}
