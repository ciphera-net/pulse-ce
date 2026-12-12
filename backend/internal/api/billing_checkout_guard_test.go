//go:build !community

package api

// Duplicate-checkout guard (ruled B1, §3.12 of the 25-08 overhaul plan):
// between "clicked pay" and the first-payment webhook, the org row still reads
// never-subscribed, so the subscription guard is blind. These tests exercise
// the pending-checkout marker (migration 159) end to end against a real DB
// and a mocked Mollie: the marker is Mollie-adjudicated, never clock-guessed.
//
// Test names carry "Billing" ON PURPOSE — .woodpecker/test.yml selects
// ./internal/api DB-backed tests with -run 'Billing'.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

func checkoutGuardRouter(db *database.Client, orgID string) *gin.Engine {
	return checkoutGuardRouterFor(db, orgID, &config.Config{FrontendURL: "https://pulse.test", PulseAppURL: "https://pulse.test"})
}

// checkoutGuardRouterFor is checkoutGuardRouter with the caller's config, for a test whose subject
// is something the config decides.
func checkoutGuardRouterFor(db *database.Client, orgID string, cfg *config.Config) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", "user-guard")
		c.Set("organizationID", orgID)
		c.Next()
	})
	router.POST("/checkout", CreateCheckoutHandler(db, cfg))
	return router
}

func postCheckout(t *testing.T, router *gin.Engine, planID, interval string, limit int64) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{
		"plan_id": %q, "interval": %q, "limit": %d, "country": "BE",
		"billing_email": "guard@example.com", "business_name": "Guard BV",
		"address": "Teststraat 1", "city": "Brussel", "postal_code": "1000"
	}`, planID, interval, limit)
	req := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// seedCheckoutOrg inserts a never-subscribed billing row (empty ids, status ”)
// so the pre-existing live-subscription guard stays out of the way.
func seedCheckoutOrg(t *testing.T, db *database.Client, orgID string) {
	t.Helper()
	ctx := context.Background()
	_, err := db.GetDB().ExecContext(ctx, `
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id, billing_interval,
			 pageview_limit, subscription_status, created_at, updated_at)
		VALUES ($1, 'cst_guard', '', 'free', '', 5000, '', NOW(), NOW())`, orgID)
	if err != nil {
		t.Fatalf("seed checkout org: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM audit_logs WHERE organization_id = $1`, orgID)
	})
}

func pendingPayment(status string, metadata map[string]interface{}, checkoutHref string) *mollie.Payment {
	p := &mollie.Payment{Status: status, Metadata: metadata}
	if checkoutHref != "" {
		p.Links = mollie.PaymentLinks{Checkout: &mollie.URL{Href: checkoutHref}}
	}
	return p
}

func withMollie(t *testing.T, m *mockMollie) {
	t.Helper()
	billing.SetMollieClientForTest(m)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
}

func armMarker(t *testing.T, db *database.Client, orgID, paymentID string) {
	t.Helper()
	if err := db.SetCheckoutPending(context.Background(), orgID, paymentID); err != nil {
		t.Fatalf("arm marker: %v", err)
	}
}

func markerState(t *testing.T, db *database.Client, orgID string) string {
	t.Helper()
	id, _, err := db.GetCheckoutPending(context.Background(), orgID)
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	return id
}

func TestBillingCheckoutGuard_FreshCheckoutArmsTheMarker(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	withMollie(t, &mockMollie{})

	w := postCheckout(t, checkoutGuardRouter(db, orgID), "business", "month", 10000)
	if w.Code != http.StatusOK {
		t.Fatalf("fresh checkout = %d (%s), want 200", w.Code, w.Body.String())
	}
	// The mockMollie mints payment id tr_mock — the previously-discarded id
	// must now be the armed marker.
	if got := markerState(t, db, orgID); got != "tr_mock" {
		t.Errorf("marker after checkout = %q, want tr_mock", got)
	}
}

func TestBillingCheckoutGuard_PaidPendingRefusesSecondCheckout(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	armMarker(t, db, orgID, "tr_settling")
	withMollie(t, &mockMollie{
		getPayment: func(_ context.Context, id string) (*mollie.Payment, error) {
			return pendingPayment("paid", nil, ""), nil
		},
	})

	w := postCheckout(t, checkoutGuardRouter(db, orgID), "business", "month", 10000)
	if w.Code != http.StatusConflict {
		t.Fatalf("checkout while paid-pending = %d (%s), want 409", w.Code, w.Body.String())
	}
	var resp map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["code"] != "checkout_in_flight" {
		t.Errorf("409 code = %q, want checkout_in_flight", resp["code"])
	}
	if got := markerState(t, db, orgID); got != "tr_settling" {
		t.Errorf("marker = %q, want untouched tr_settling", got)
	}
}

func TestBillingCheckoutGuard_OpenSameIntentReusesTheSession(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	armMarker(t, db, orgID, "tr_open_same")
	withMollie(t, &mockMollie{
		getPayment: func(_ context.Context, id string) (*mollie.Payment, error) {
			// Minted for the same plan triple from Belgium without a VAT id, as postCheckout asks.
			return pendingPayment("open",
				map[string]interface{}{"plan_id": "business", "interval": "month", "limit": "10000", "country": "BE", "vat_id": ""},
				"https://checkout.example/pending-session"), nil
		},
	})

	w := postCheckout(t, checkoutGuardRouter(db, orgID), "business", "month", 10000)
	if w.Code != http.StatusOK {
		t.Fatalf("same-intent reuse = %d (%s), want 200", w.Code, w.Body.String())
	}
	var resp map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	// The SAME session comes back — not the mock's fresh checkout URL — so an
	// abandoned-and-returned customer can never mint a second payable payment.
	if resp["url"] != "https://checkout.example/pending-session" {
		t.Errorf("url = %q, want the pending session's own checkout link", resp["url"])
	}
	if got := markerState(t, db, orgID); got != "tr_open_same" {
		t.Errorf("marker = %q, want untouched tr_open_same", got)
	}
}

func TestBillingCheckoutGuard_OpenDifferentIntentCancelsThenProceeds(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	armMarker(t, db, orgID, "tr_open_other")
	canceled := ""
	withMollie(t, &mockMollie{
		getPayment: func(_ context.Context, id string) (*mollie.Payment, error) {
			return pendingPayment("open",
				map[string]interface{}{"plan_id": "business", "interval": "month", "limit": "10000"},
				"https://checkout.example/pending-session"), nil
		},
		cancelPayment: func(_ context.Context, id string) error {
			canceled = id
			return nil
		},
	})

	w := postCheckout(t, checkoutGuardRouter(db, orgID), "business", "year", 100000)
	if w.Code != http.StatusOK {
		t.Fatalf("different-intent checkout = %d (%s), want 200", w.Code, w.Body.String())
	}
	if canceled != "tr_open_other" {
		t.Errorf("canceled payment = %q, want tr_open_other (two live checkouts must never coexist)", canceled)
	}
	if got := markerState(t, db, orgID); got != "tr_mock" {
		t.Errorf("marker = %q, want re-armed tr_mock", got)
	}
}

func TestBillingCheckoutGuard_OpenNotCancelableRefuses(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	armMarker(t, db, orgID, "tr_open_stuck")
	withMollie(t, &mockMollie{
		getPayment: func(_ context.Context, id string) (*mollie.Payment, error) {
			return pendingPayment("open",
				map[string]interface{}{"plan_id": "business", "interval": "month", "limit": "10000"},
				"https://checkout.example/pending-session"), nil
		},
		cancelPayment: func(_ context.Context, id string) error {
			return fmt.Errorf("mollie cancel payment: 422 not cancelable")
		},
	})

	w := postCheckout(t, checkoutGuardRouter(db, orgID), "business", "year", 100000)
	if w.Code != http.StatusConflict {
		t.Fatalf("uncancelable open pending = %d (%s), want 409", w.Code, w.Body.String())
	}
}

func TestBillingCheckoutGuard_TerminalPendingClearsAndProceeds(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	armMarker(t, db, orgID, "tr_expired")
	withMollie(t, &mockMollie{
		getPayment: func(_ context.Context, id string) (*mollie.Payment, error) {
			return pendingPayment("expired", nil, ""), nil
		},
	})

	w := postCheckout(t, checkoutGuardRouter(db, orgID), "business", "month", 10000)
	if w.Code != http.StatusOK {
		t.Fatalf("checkout after expired pending = %d (%s), want 200", w.Code, w.Body.String())
	}
	if got := markerState(t, db, orgID); got != "tr_mock" {
		t.Errorf("marker = %q, want re-armed tr_mock", got)
	}
}

func TestBillingCheckoutGuard_VanishedPendingClearsAndProceeds(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	armMarker(t, db, orgID, "tr_gone")
	withMollie(t, &mockMollie{
		getPayment: func(_ context.Context, id string) (*mollie.Payment, error) {
			return nil, fmt.Errorf("mollie get payment: %w", &mollie.BaseError{Status: 404, Title: "Not Found"})
		},
	})

	w := postCheckout(t, checkoutGuardRouter(db, orgID), "business", "month", 10000)
	if w.Code != http.StatusOK {
		t.Fatalf("checkout after vanished pending = %d (%s), want 200", w.Code, w.Body.String())
	}
}

func TestBillingCheckoutGuard_MollieUnreachableFailsClosed(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	armMarker(t, db, orgID, "tr_unknowable")
	withMollie(t, &mockMollie{
		getPayment: func(_ context.Context, id string) (*mollie.Payment, error) {
			return nil, fmt.Errorf("mollie get payment: connection refused")
		},
	})

	w := postCheckout(t, checkoutGuardRouter(db, orgID), "business", "month", 10000)
	// Without Mollie's answer we cannot rule out a payment mid-settlement:
	// guessing wrong is a double charge, so the guard fails closed (503),
	// mirroring the VIES fail-closed precedent in the same handler.
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("checkout with Mollie unreachable = %d (%s), want 503", w.Code, w.Body.String())
	}
	if got := markerState(t, db, orgID); got != "tr_unknowable" {
		t.Errorf("marker = %q, want untouched tr_unknowable", got)
	}
}

// ---------- Per-caller return URLs (ruled E1) ----------

func postCheckoutReturnTo(t *testing.T, router *gin.Engine, returnTo string) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{
		"plan_id": "business", "interval": "month", "limit": 10000, "country": "BE",
		"billing_email": "guard@example.com", "business_name": "Guard BV",
		"address": "Teststraat 1", "city": "Brussel", "postal_code": "1000",
		"return_to": %q
	}`, returnTo)
	req := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestBillingCheckoutReturnTo_SwitchGetsSwitchURLs(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	m := &mockMollie{}
	withMollie(t, m)

	w := postCheckoutReturnTo(t, checkoutGuardRouter(db, orgID), "switch")
	if w.Code != http.StatusOK {
		t.Fatalf("switch checkout = %d (%s), want 200", w.Code, w.Body.String())
	}
	if m.firstPaymentRedirectURL != "https://pulse.test/switch?from=checkout" {
		t.Errorf("redirectURL = %q, want the /switch confirmation step", m.firstPaymentRedirectURL)
	}
	// 🔑 The cancel URL now carries the plan choice back with it. Going to
	// Mollie is a full document navigation, so the app unmounts and every
	// unsaved answer dies; a bare "?canceled=true" sent somebody who thought
	// better of it back to an empty form (finding #18). url.Values sorts the
	// keys, hence the alphabetical order here.
	wantCancel := "https://pulse.test/switch?canceled=true&interval=month&limit=10000&plan=business"
	if m.firstPaymentCancelURL != wantCancel {
		t.Errorf("cancelURL = %q, want %q", m.firstPaymentCancelURL, wantCancel)
	}
}

// A cancelled payment must not cost the customer their answers. The six
// billing fields are already persisted before checkout and are read back from
// the subscription, so only the plan choice has to travel in the URL — but it
// has to travel, or the wizard's own pendingPlan finds nothing and resets.
func TestBillingCheckoutCancelURL_CarriesThePlanChoiceHome(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	m := &mockMollie{}
	withMollie(t, m)

	w := postCheckout(t, checkoutGuardRouter(db, orgID), "business", "year", 250000)
	if w.Code != http.StatusOK {
		t.Fatalf("checkout = %d (%s), want 200", w.Code, w.Body.String())
	}
	want := "https://pulse.test/setup/plan?canceled=true&interval=year&limit=250000&plan=business"
	if m.firstPaymentCancelURL != want {
		t.Errorf("cancelURL = %q, want %q", m.firstPaymentCancelURL, want)
	}
	// The return carries the same choice, so the setup's payment return can name the plan and "Try again" keeps it.
	wantReturn := "https://pulse.test/setup/done?from=checkout&interval=year&limit=250000&plan=business"
	if m.firstPaymentRedirectURL != wantReturn {
		t.Errorf("redirectURL = %q, want %q", m.firstPaymentRedirectURL, wantReturn)
	}
}

func TestBillingCheckoutReturnTo_DefaultIsTheWizard(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	m := &mockMollie{}
	withMollie(t, m)

	w := postCheckout(t, checkoutGuardRouter(db, orgID), "business", "month", 10000)
	if w.Code != http.StatusOK {
		t.Fatalf("default checkout = %d (%s), want 200", w.Code, w.Body.String())
	}
	if want := "https://pulse.test/setup/done?from=checkout&interval=month&limit=10000&plan=business"; m.firstPaymentRedirectURL != want {
		t.Errorf("redirectURL = %q, want the wizard done page with the plan choice, %q", m.firstPaymentRedirectURL, want)
	}
}

// The webhookUrl a checkout hands Mollie, which Mollie keeps on the payment: the configured Mollie
// base when there is one, PULSE_APP_URL's origin otherwise.
func TestBillingCheckoutWebhookURL_FollowsTheMollieBase(t *testing.T) {
	for _, tc := range []struct{ name, base, want string }{
		{"unset follows PULSE_APP_URL", "", "https://pulse.test/api/webhooks/mollie"},
		{"set replaces PULSE_APP_URL", "https://hooks.pulse.test", "https://hooks.pulse.test/api/webhooks/mollie"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := webhookTestDB(t)
			orgID := webhookOrgID(t)
			seedCheckoutOrg(t, db, orgID)
			m := &mockMollie{}
			withMollie(t, m)

			cfg := &config.Config{FrontendURL: "https://pulse.test", PulseAppURL: "https://pulse.test", MollieWebhookBaseURL: tc.base}
			w := postCheckout(t, checkoutGuardRouterFor(db, orgID, cfg), "business", "month", 10000)
			if w.Code != http.StatusOK {
				t.Fatalf("checkout = %d (%s), want 200", w.Code, w.Body.String())
			}
			if m.firstPaymentWebhookURL != tc.want {
				t.Errorf("webhookURL = %q, want %q", m.firstPaymentWebhookURL, tc.want)
			}
		})
	}
}

func TestBillingCheckoutReturnTo_UnknownSurfaceRejected(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	withMollie(t, &mockMollie{})

	w := postCheckoutReturnTo(t, checkoutGuardRouter(db, orgID), "pricing")
	// Strictly rejected: a typo'd surface must fail loudly in CI/staging, not
	// silently send a paying customer back to the wrong page.
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unknown return_to = %d (%s), want 400", w.Code, w.Body.String())
	}
}

func TestBillingCheckoutGuard_OpenSamePlanDifferentSurfaceDoesNotReuse(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	armMarker(t, db, orgID, "tr_open_wizard")
	canceled := ""
	withMollie(t, &mockMollie{
		getPayment: func(_ context.Context, id string) (*mollie.Payment, error) {
			// Minted by the WIZARD (return_to "") for the same plan triple.
			return pendingPayment("open",
				map[string]interface{}{"plan_id": "business", "interval": "month", "limit": "10000", "return_to": ""},
				"https://checkout.example/wizard-session"), nil
		},
		cancelPayment: func(_ context.Context, id string) error {
			canceled = id
			return nil
		},
	})

	// The /switch caller must NOT be handed the wizard-minted session — its
	// baked-in redirect would land them in onboarding after paying.
	w := postCheckoutReturnTo(t, checkoutGuardRouter(db, orgID), "switch")
	if w.Code != http.StatusOK {
		t.Fatalf("cross-surface checkout = %d (%s), want 200", w.Code, w.Body.String())
	}
	if canceled != "tr_open_wizard" {
		t.Errorf("canceled = %q, want the wizard session revoked", canceled)
	}
	var resp map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["url"] != "https://checkout.example/x" {
		t.Errorf("url = %q, want a FRESH checkout session", resp["url"])
	}
}

// The VAT case decides the amount, so a pending payment minted for one VAT case
// is never handed to a checkout for another: a Belgian consumer's €9.00 session
// must not reach a buyer outside the EU, who pays €7.44, and a session minted
// with a validated EU VAT id must not reach a consumer, who pays the VAT.
func TestBillingCheckoutGuard_OpenSamePlanDifferentVATCaseDoesNotReuse(t *testing.T) {
	cases := []struct {
		name     string
		metadata map[string]interface{}
	}{
		{"minted outside the EU", map[string]interface{}{"plan_id": "business", "interval": "month", "limit": "10000", "country": "US", "vat_id": ""}},
		{"minted with an EU VAT id", map[string]interface{}{"plan_id": "business", "interval": "month", "limit": "10000", "country": "DE", "vat_id": "DE143454214"}},
		{"minted with no VAT case recorded", map[string]interface{}{"plan_id": "business", "interval": "month", "limit": "10000"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := webhookTestDB(t)
			orgID := webhookOrgID(t)
			seedCheckoutOrg(t, db, orgID)
			armMarker(t, db, orgID, "tr_open_other_vat")
			canceled := ""
			withMollie(t, &mockMollie{
				getPayment: func(_ context.Context, id string) (*mollie.Payment, error) {
					return pendingPayment("open", tc.metadata, "https://checkout.example/other-vat-session"), nil
				},
				cancelPayment: func(_ context.Context, id string) error {
					canceled = id
					return nil
				},
			})

			// postCheckout asks from Belgium without a VAT id: the same plan triple, another VAT case.
			w := postCheckout(t, checkoutGuardRouter(db, orgID), "business", "month", 10000)
			if w.Code != http.StatusOK {
				t.Fatalf("checkout for another VAT case = %d (%s), want 200", w.Code, w.Body.String())
			}
			if canceled != "tr_open_other_vat" {
				t.Errorf("canceled = %q, want the session minted for the other VAT case revoked", canceled)
			}
			var resp map[string]string
			_ = json.Unmarshal(w.Body.Bytes(), &resp)
			if resp["url"] == "https://checkout.example/other-vat-session" {
				t.Errorf("url = the session minted for the other VAT case, want a fresh checkout at this case's amount")
			}
			if got := markerState(t, db, orgID); got != "tr_mock" {
				t.Errorf("marker = %q, want re-armed tr_mock", got)
			}
		})
	}
}
