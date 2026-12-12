//go:build !community

package api

// VIES correctness batch (ruled P2, F-A3/F-A10/F-A33). Test names carry
// "Billing" on purpose — .woodpecker/test.yml selects ./internal/api DB-backed
// tests with -run 'Billing'. VIES itself is stubbed via
// billing.SetVATValidatorForTest; hitting the live EU service from tests would
// make the outage paths untestable and the suite flaky.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

func viesStub(t *testing.T, valid bool, err error) *int {
	t.Helper()
	calls := 0
	billing.SetVATValidatorForTest(func(cc, vn string) (bool, string, error) {
		calls++
		return valid, "Stub NV", err
	})
	t.Cleanup(func() { billing.SetVATValidatorForTest(nil) })
	return &calls
}

func vatCheckoutRouter(db *database.Client, orgID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{FrontendURL: "https://pulse.test", PulseAppURL: "https://pulse.test"}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", "user-vat")
		c.Set("organizationID", orgID)
		c.Next()
	})
	router.POST("/checkout", CreateCheckoutHandler(db, cfg))
	router.POST("/estimate-change", EstimateChangePlanHandler(db, cfg))
	router.PATCH("/settings", UpdateBillingSettingsHandler(db))
	return router
}

func postJSON(t *testing.T, router *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

const vatCheckoutBody = `{
	"plan_id": "business", "interval": "month", "limit": 10000, "country": "NL",
	"vat_id": "NL999999999B01",
	"billing_email": "vat@example.com", "business_name": "VAT BV",
	"address": "Straat 1", "city": "Amsterdam", "postal_code": "1000AA"
}`

// ---------- F-A33: validate BEFORE persist ----------

func TestBillingCheckoutInvalidVAT_RefusesAndPersistsNothing(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	viesStub(t, false, nil) // VIES answers: definitively invalid
	withMollie(t, &mockMollie{})

	w := postJSON(t, vatCheckoutRouter(db, orgID), http.MethodPost, "/checkout", vatCheckoutBody)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid VAT checkout = %d (%s), want 400", w.Code, w.Body.String())
	}
	// NOTHING persisted: the old order wrote the profile (VAT id included)
	// first and validated second, so the invalid id was stored anyway — and
	// both refund paths treat any non-empty STORED id as validated.
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.VatID != "" {
		t.Errorf("stored vat_id = %q after a REFUSED checkout, want empty (validate-before-persist)", ob.VatID)
	}
}

func TestBillingCheckoutVIESOutage_FailsClosedPersistsNothing(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	viesStub(t, false, fmt.Errorf("vies: connection refused"))
	withMollie(t, &mockMollie{})

	w := postJSON(t, vatCheckoutRouter(db, orgID), http.MethodPost, "/checkout", vatCheckoutBody)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("VIES-outage checkout = %d (%s), want 503", w.Code, w.Body.String())
	}
	ob, _ := db.GetOrganizationBilling(ctx, orgID)
	if ob != nil && ob.VatID != "" {
		t.Errorf("stored vat_id = %q after a fail-closed checkout, want empty", ob.VatID)
	}
}

func TestBillingSettingsVAT_ValidatesBeforePersisting(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	router := vatCheckoutRouter(db, orgID)

	// Invalid → 400, nothing stored.
	viesStub(t, false, nil)
	if w := postJSON(t, router, http.MethodPatch, "/settings", `{"country":"NL","vat_id":"NL999999999B01"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid VAT settings = %d (%s), want 400", w.Code, w.Body.String())
	}
	if ob, _ := db.GetOrganizationBilling(ctx, orgID); ob != nil && ob.VatID != "" {
		t.Errorf("stored vat_id = %q after refused settings write, want empty", ob.VatID)
	}

	// VIES outage → 503, nothing stored.
	viesStub(t, false, fmt.Errorf("vies down"))
	if w := postJSON(t, router, http.MethodPatch, "/settings", `{"country":"NL","vat_id":"NL999999999B01"}`); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("VIES-outage settings = %d, want 503", w.Code)
	}

	// Valid → 200 and persisted; clearing needs no VIES.
	calls := viesStub(t, true, nil)
	if w := postJSON(t, router, http.MethodPatch, "/settings", `{"country":"NL","vat_id":"NL999999999B01"}`); w.Code != http.StatusOK {
		t.Fatalf("valid VAT settings = %d (%s), want 200", w.Code, w.Body.String())
	}
	if ob, _ := db.GetOrganizationBilling(ctx, orgID); ob == nil || ob.VatID != "NL999999999B01" {
		t.Fatalf("valid vat_id not persisted")
	}
	callsBeforeClear := *calls
	if w := postJSON(t, router, http.MethodPatch, "/settings", `{"vat_id":""}`); w.Code != http.StatusOK {
		t.Fatalf("clearing vat = %d, want 200", w.Code)
	}
	if *calls != callsBeforeClear {
		t.Error("clearing a VAT id must not call VIES")
	}
	if ob, _ := db.GetOrganizationBilling(ctx, orgID); ob == nil || ob.VatID != "" {
		t.Errorf("vat_id not cleared")
	}
}

// ---------- F-A10: in-place flows fail closed ----------

func TestBillingEstimateVIESOutage_FailsClosed(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 10000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	// Give the org a stored (checkout-validated) VAT id + NL country.
	if _, err := db.GetDB().ExecContext(ctx,
		`UPDATE organization_billing SET billing_country='NL', vat_id='NL999999999B01' WHERE organization_id=$1`, orgID); err != nil {
		t.Fatalf("seed vat: %v", err)
	}
	viesStub(t, false, fmt.Errorf("vies down"))
	withMollie(t, &mockMollie{})

	w := postJSON(t, vatCheckoutRouter(db, orgID), http.MethodPost, "/estimate-change",
		`{"plan_id":"business","interval":"month","limit":50000}`)
	// The discarded error used to quote this customer domestic 21% — the wrong
	// price that /change-plan would then mint for the life of the plan.
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("estimate during VIES outage = %d (%s), want 503", w.Code, w.Body.String())
	}
}

// ---------- F-A3: webhooks never call VIES; the stored id is trusted ----------

func TestBillingWebhookRenewal_ReverseChargeSurvivesVIESOutage(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	// Deliberately a RETIRED plan (solo has had no catalog price since 11-09-2026):
	// a legacy row renews on the amount Mollie actually charged, never on the
	// catalog, which is exactly the production case of the one remaining solo org.
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 10000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	if _, err := db.GetDB().ExecContext(ctx,
		`UPDATE organization_billing SET billing_country='NL', vat_id='NL999999999B01' WHERE organization_id=$1`, orgID); err != nil {
		t.Fatalf("seed vat: %v", err)
	}
	// VIES is DOWN for the whole webhook. The old scenarioFor called it inside
	// the advisory lock and read the discarded error as "invalid" — silently
	// rebooking this reverse-charge customer's invoice as domestic 21%.
	calls := viesStub(t, false, fmt.Errorf("vies down"))

	paymentID := "tr_rcnl_" + orgID
	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			p := &mollie.Payment{
				ID:       paymentID,
				Status:   "paid",
				Amount:   &mollie.Amount{Currency: "EUR", Value: "7.00"},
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
		t.Fatalf("renewal during VIES outage = %d (%s), want 200 — the money is captured; booking must not block on VIES", w.Code, w.Body.String())
	}
	mirror, err := db.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil || mirror == nil {
		t.Fatalf("mirror lookup: %v", err)
	}
	if mirror.VATScenario != "eu_reverse_charge" {
		t.Errorf("mirror scenario = %q, want eu_reverse_charge — domestic here is the F-A3 silent rebooking", mirror.VATScenario)
	}
	// Reverse charge books zero VAT: the whole captured amount is net.
	if mirror.VATCents != 0 || mirror.AmountCents != mirror.TotalCents {
		t.Errorf("mirror net/VAT/total = %d/%d/%d, want VAT 0 and net == total under reverse charge", mirror.AmountCents, mirror.VATCents, mirror.TotalCents)
	}
	if *calls != 0 {
		t.Errorf("the webhook called VIES %d times, want 0 — scenario derivation must be OFFLINE", *calls)
	}
}
