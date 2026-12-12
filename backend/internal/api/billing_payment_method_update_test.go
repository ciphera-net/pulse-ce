//go:build !community

package api

// Back from Mollie, the Billing page asks GET /api/billing/payment-method-update before it says anything: Mollie sends
// every outcome but an explicit cancel to the same return address (copy deck §10.8.8), so the address alone proves
// nothing. These tests are DB-backed and named *Billing* so CI's `-run 'Billing'` selection runs them against
// Postgres.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
)

// getPaymentMethodUpdate drives PaymentMethodUpdateStatusHandler for one team and returns the status and the state.
func getPaymentMethodUpdate(t *testing.T, db *database.Client, orgID string) (int, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("organizationID", orgID)
		c.Next()
	})
	router.GET("/payment-method-update", PaymentMethodUpdateStatusHandler(db))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/payment-method-update", nil))
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var body struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body.State
}

func readPaymentMethodUpdate(t *testing.T, db *database.Client, orgID string) *database.PaymentMethodUpdate {
	t.Helper()
	u, err := db.GetPaymentMethodUpdate(context.Background(), orgID)
	if err != nil {
		t.Fatalf("GetPaymentMethodUpdate: %v", err)
	}
	return u
}

// Starting an update records its payment before the checkout's address goes out, and the next one replaces it.
//
// MUTATION CHECK: dropping the RecordPaymentMethodUpdate call fails the recorded-payment assertion.
func TestBillingUpdatePaymentMethod_RecordsTheCheckout(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(20*24*time.Hour)))
	if u := readPaymentMethodUpdate(t, db, orgID); u != nil {
		t.Fatalf("fixture: an update recorded before any was started: %+v", u)
	}

	first := "tr_pmu_" + uuid.NewString()[:8]
	billing.SetMollieClientForTest(&mockMollie{firstPaymentID: &first})
	if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	u := readPaymentMethodUpdate(t, db, orgID)
	if u == nil || u.PaymentID != first || time.Since(u.StartedAt) > time.Minute || u.Stored {
		t.Fatalf("recorded = %+v, want payment %s started just now, not stored", u, first)
	}

	second := "tr_pmu_" + uuid.NewString()[:8]
	billing.SetMollieClientForTest(&mockMollie{firstPaymentID: &second})
	if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusOK {
		t.Fatalf("second update: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	if again := readPaymentMethodUpdate(t, db, orgID); again == nil || again.PaymentID != second || again.StartedAt.Before(u.StartedAt) {
		t.Errorf("after a second update the record is %+v, want payment %s, started no earlier than %v", again, second, u.StartedAt)
	}
}

// A checkout that cannot be recorded is not handed out: the page could never confirm it.
func TestBillingUpdatePaymentMethod_UnrecordedCheckoutIsNotHandedOut(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(20*24*time.Hour)))

	empty := "" // a payment id the record refuses (CHECK <> '')
	billing.SetMollieClientForTest(&mockMollie{firstPaymentID: &empty})
	w := postUpdatePaymentMethod(db, orgID)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500 (body %s)", w.Code, w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if _, ok := body["url"]; ok {
		t.Errorf("an unrecorded checkout's address was handed out: %s", w.Body.String())
	}
}

// What the page is told about the update it returns from. "updated" only when the webhook stored the method, read
// from the claim ledger without asking Mollie; Mollie's own status otherwise; "none" with nothing recorded.
//
// MUTATION CHECKS (07-11-2026, by hand, against a disposable Postgres 16 with every migration applied): answering
// "updated" for a paid payment without the ledger fails "paid, the webhook still to come" and "paid, the webhook
// being retried"; dropping the status = 'done' condition fails the same two; mapping failed to pending fails the three
// failed cases; answering a state on a Mollie error fails "Mollie down".
func TestBillingPaymentMethodUpdateStatus_SaysOnlyWhatItRead(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	type ledger struct{ event, status string }
	for _, tc := range []struct {
		name      string
		recorded  bool
		ledger    []ledger
		otherDone bool   // a done claim exists, for another payment of the team
		mollie    string // the payment's status at Mollie; "" means Mollie must not be asked
		mollieErr bool
		wantCode  int
		wantState string
	}{
		{name: "nothing recorded", wantCode: http.StatusOK, wantState: "none"},
		{name: "a card change stored", recorded: true, ledger: []ledger{{billingstate.EventMandateUpdate, "done"}}, wantCode: http.StatusOK, wantState: "updated"},
		{name: "an open amount paid and stored", recorded: true, ledger: []ledger{{billingstate.EventDunningCure, "done"}}, wantCode: http.StatusOK, wantState: "updated"},
		{name: "paid, the webhook still to come", recorded: true, mollie: "paid", wantCode: http.StatusOK, wantState: "pending"},
		{name: "paid, the webhook being retried", recorded: true, ledger: []ledger{{billingstate.EventMandateUpdate, "failed"}}, mollie: "paid", wantCode: http.StatusOK, wantState: "pending"},
		{name: "paid, the webhook storing it now", recorded: true, ledger: []ledger{{billingstate.EventMandateUpdate, "processing"}}, mollie: "paid", wantCode: http.StatusOK, wantState: "pending"},
		{name: "another payment's claim is done", recorded: true, otherDone: true, mollie: "open", wantCode: http.StatusOK, wantState: "pending"},
		{name: "still open at Mollie", recorded: true, mollie: "open", wantCode: http.StatusOK, wantState: "pending"},
		{name: "failed at Mollie", recorded: true, mollie: "failed", wantCode: http.StatusOK, wantState: "failed"},
		{name: "expired at Mollie", recorded: true, mollie: "expired", wantCode: http.StatusOK, wantState: "failed"},
		{name: "cancelled at Mollie", recorded: true, mollie: "canceled", wantCode: http.StatusOK, wantState: "failed"},
		{name: "Mollie down", recorded: true, mollieErr: true, wantCode: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(20*24*time.Hour)))
			paymentID := "tr_pmu_" + uuid.NewString()[:8]
			if tc.recorded {
				if err := db.RecordPaymentMethodUpdate(ctx, orgID, paymentID); err != nil {
					t.Fatalf("RecordPaymentMethodUpdate: %v", err)
				}
			}
			claims := tc.ledger
			ids := make([]string, len(claims))
			for i := range claims {
				ids[i] = paymentID
			}
			if tc.otherDone {
				claims = append(claims, ledger{billingstate.EventMandateUpdate, "done"})
				ids = append(ids, "tr_pmu_other_"+uuid.NewString()[:8])
			}
			for i, l := range claims {
				if _, err := db.GetDB().ExecContext(ctx, `
					INSERT INTO billing_webhook_events (payment_id, event_type, org_id, status, completed_at)
					VALUES ($1, $2, $3, $4, CASE WHEN $4 = 'done' THEN NOW() END)`, ids[i], l.event, orgID, l.status); err != nil {
					t.Fatalf("seed claim: %v", err)
				}
			}

			asked := 0
			billing.SetMollieClientForTest(&mockMollie{getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
				asked++
				if id != paymentID {
					t.Errorf("Mollie asked about %s, want the recorded %s", id, paymentID)
				}
				if tc.mollieErr {
					return nil, errors.New("connection reset by peer")
				}
				return &mollie.Payment{ID: id, Status: tc.mollie}, nil
			}})

			code, state := getPaymentMethodUpdate(t, db, orgID)
			if code != tc.wantCode || (tc.wantCode == http.StatusOK && state != tc.wantState) {
				t.Errorf("answer = %d %q, want %d %q", code, state, tc.wantCode, tc.wantState)
			}
			if tc.mollie == "" && !tc.mollieErr && asked != 0 {
				t.Errorf("Mollie asked %d times, want none: the answer comes from Pulse's own records", asked)
			}
		})
	}
}
