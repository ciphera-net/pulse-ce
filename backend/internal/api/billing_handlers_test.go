//go:build !community

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// 🔴 PULSE-94 Phase 7: TestGetSubscriptionHandler_NoOrg_Returns403 and
// TestCreateCheckoutHandler_NoOrg_Returns403 used to sit here, mounting the
// now-deleted RequireOrganization() ahead of the handler to prove a 403 with
// no organizationID in context. That gate is gone: production now relies
// entirely on RequireTeam (team_resolution.go), whose own "no team → 403
// TEAM_REQUIRED" behaviour is pinned by team_resolution_test.go. Neither
// billing handler ever checked organizationID itself, so there is nothing
// left for a handler-level test to assert here.

func TestCreateCheckoutHandler_InvalidPlanID_Returns400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", "user-1")
		c.Set("organizationID", "org-1")
		c.Next()
	})
	router.POST("/checkout", CreateCheckoutHandler(database.NewTestClient(), nil))

	body := `{"plan_id":"invalid","interval":"month","limit":10000}`
	req := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid plan_id, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateCheckoutHandler_InvalidLimit_Returns400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", "user-1")
		c.Set("organizationID", "org-1")
		c.Next()
	})
	router.POST("/checkout", CreateCheckoutHandler(database.NewTestClient(), nil))

	body := `{"plan_id":"solo","interval":"month","limit":0}`
	req := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid limit, got %d: %s", w.Code, w.Body.String())
	}
}

// 🔴 The billing email is removed (rulings R138, R141, 07-12-2026). A checkout without billing_email is accepted,
// and so is one from a dashboard loaded before the change, which still sends the key (an address, or something that is
// not one): the key is ignored. All three reach the step after validation (no config here: 503 "billing is not
// configured"). Before the change the first answered 400 "Invalid request body" and the third 400 "billing_email must
// be a valid email address".
//
// MUST FAIL ON: billing_email required again, or validated again.
func TestCreateCheckoutHandler_TakesNoBillingEmail(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fields := `"plan_id":"business","interval":"month","limit":10000,"country":"BE","business_name":"Acme NV",` +
		`"address":"Rue 1","city":"Brussels","postal_code":"1000"`
	for name, body := range map[string]string{
		"without billing_email":                        "{" + fields + "}",
		"an older dashboard's billing_email":           "{" + fields + `,"billing_email":"billing@example.com"}`,
		"an older dashboard's malformed billing_email": "{" + fields + `,"billing_email":"not an address"}`,
	} {
		t.Run(name, func(t *testing.T) {
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set("userID", "user-1")
				c.Set("organizationID", "org-1")
				c.Next()
			})
			router.POST("/checkout", CreateCheckoutHandler(database.NewTestClient(), nil))
			req := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "billing is not configured") {
				t.Errorf("%d %s, want 503 billing is not configured: the request must pass validation", w.Code, w.Body.String())
			}
		})
	}
}

// The settings PATCH ignores billing_email, which a dashboard loaded before the change still sends (R138): an empty
// one is no longer refused, and an address is no longer written. The test client has no database, so the write that
// used to follow would have answered 500; both answer 200 now.
//
// MUST FAIL ON: billing_email validated or written again.
func TestUpdateBillingSettingsHandler_IgnoresBillingEmail(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, body := range map[string]string{
		"an empty billing_email": `{"billing_email":""}`,
		"a billing_email":        `{"billing_email":"billing@example.com"}`,
	} {
		t.Run(name, func(t *testing.T) {
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set("userID", "user-1")
				c.Set("organizationID", "org-1")
				c.Next()
			})
			router.PATCH("/settings", UpdateBillingSettingsHandler(database.NewTestClient()))
			req := httptest.NewRequest(http.MethodPatch, "/settings", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
				t.Errorf("%d %s, want 200 ok: the key changes nothing and is refused by nothing", w.Code, w.Body.String())
			}
		})
	}
}

type mockSubscriptionStore struct {
	getOrganizationBilling   func(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
	updateOrgSubscription    func(ctx context.Context, orgID, customerID, subscriptionID, status, planID, interval string, limit int64, nextChargeOn billing.ChargeDate) error
	countSitesByOrganization func(ctx context.Context, orgID string) (int, error)
	getOrgPageviewUsage      func(ctx context.Context, orgID string, periodStart, periodEnd time.Time) (int64, error)
	// billingOffer is the agreed offer GetBillingOffer answers with (nil: none).
	billingOffer *database.BillingOffer
}

func (m *mockSubscriptionStore) GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
	if m.getOrganizationBilling != nil {
		return m.getOrganizationBilling(ctx, orgID)
	}
	return nil, nil
}

func (m *mockSubscriptionStore) UpdateOrgSubscription(ctx context.Context, orgID, customerID, subscriptionID, status, planID, interval string, limit int64, nextChargeOn billing.ChargeDate) error {
	if m.updateOrgSubscription != nil {
		return m.updateOrgSubscription(ctx, orgID, customerID, subscriptionID, status, planID, interval, limit, nextChargeOn)
	}
	return nil
}

func (m *mockSubscriptionStore) CountSitesByOrganizationID(ctx context.Context, orgID string) (int, error) {
	if m.countSitesByOrganization != nil {
		return m.countSitesByOrganization(ctx, orgID)
	}
	return 0, nil
}

func (m *mockSubscriptionStore) GetOrgPageviewUsage(ctx context.Context, orgID string, periodStart, periodEnd time.Time) (int64, error) {
	if m.getOrgPageviewUsage != nil {
		return m.getOrgPageviewUsage(ctx, orgID, periodStart, periodEnd)
	}
	return 0, nil
}

// GetOrgPageviewUsageRouted/ListAllSiteIDsByOrganizationID (PULSE-236 Track H) satisfy
// SubscriptionStore so this mock keeps compiling against it. No test in this file installs a
// database.CHReadModeResolver (that global lives in package database, a separate test binary
// from this one entirely), so getOrgPageviewUsage (billing_usage_router.go) always reaches
// routeRead with no resolver and falls straight to pgLeaf — GetOrgPageviewUsageRouted below
// reproduces that by delegating to GetOrgPageviewUsage and ignoring chArm, exactly as
// GetOrgPageviewUsage's own existing mock field already does.
func (m *mockSubscriptionStore) GetOrgPageviewUsageRouted(ctx context.Context, orgID string, start, end time.Time, _ func(context.Context) (int64, error)) (int64, error) {
	return m.GetOrgPageviewUsage(ctx, orgID, start, end)
}

// GetBillingOffer reads the one agreed offer a test sets (billingOffer), matched by id; none otherwise.
func (m *mockSubscriptionStore) GetBillingOffer(_ context.Context, offerID string) (*database.BillingOffer, error) {
	if m.billingOffer != nil && m.billingOffer.ID == offerID {
		o := *m.billingOffer
		return &o, nil
	}
	return nil, nil
}

func (m *mockSubscriptionStore) ListAllSiteIDsByOrganizationID(context.Context, string) ([]string, error) {
	return nil, nil
}

func TestGetSubscriptionHandler_NoBillingRow_Returns200Free(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := &mockSubscriptionStore{
		getOrganizationBilling: func(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
			return nil, nil
		},
	}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", "user-1")
		c.Set("organizationID", "org-1")
		c.Next()
	})
	router.GET("/subscription", GetSubscriptionHandler(db, billing.DefaultDunningDays))

	req := httptest.NewRequest(http.MethodGet, "/subscription", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]interface{}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["plan_id"] != "free" {
		t.Errorf("plan_id = %v, want free", resp["plan_id"])
	}
	if _, ok := resp["sites_count"]; !ok {
		t.Error("response missing sites_count")
	}
	if _, ok := resp["pageview_usage"]; !ok {
		t.Error("response missing pageview_usage")
	}
	// The free plan's allowance is 10,000 events since 07-11-2026; the event_* names carry the same numbers as the
	// pageview_* ones until the dashboard reads them.
	if resp["event_limit"] != float64(billing.FreeEventLimit) || resp["event_limit"] != resp["pageview_limit"] {
		t.Errorf("event_limit = %v, pageview_limit = %v, want both %d", resp["event_limit"], resp["pageview_limit"], billing.FreeEventLimit)
	}
	if resp["event_hard_ceiling"] != resp["pageview_hard_ceiling"] || resp["event_usage"] != resp["pageview_usage"] {
		t.Errorf("event_* and pageview_* differ: %v", resp)
	}
}

func TestGetSubscriptionHandler_WithBillingRow_ReturnsUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	nextChargeOn := billing.NewChargeDate(2026, time.March, 1)
	db := &mockSubscriptionStore{
		getOrganizationBilling: func(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
			return &database.OrganizationBilling{
				OrganizationID:  orgID,
				PlanID:          "solo",
				BillingInterval: "month",
				PageviewLimit:   10000,
				NextChargeOn:    nextChargeOn,
			}, nil
		},
		countSitesByOrganization: func(ctx context.Context, orgID string) (int, error) {
			return 1, nil
		},
		getOrgPageviewUsage: func(ctx context.Context, orgID string, start, end time.Time) (int64, error) {
			return 2500, nil
		},
	}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", "user-1")
		c.Set("organizationID", "org-1")
		c.Next()
	})
	router.GET("/subscription", GetSubscriptionHandler(db, billing.DefaultDunningDays))

	req := httptest.NewRequest(http.MethodGet, "/subscription", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]interface{}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["sites_count"].(float64) != 1 {
		t.Errorf("sites_count = %v, want 1", resp["sites_count"])
	}
	if resp["pageview_usage"].(float64) != 2500 {
		t.Errorf("pageview_usage = %v, want 2500", resp["pageview_usage"])
	}
	if resp["event_usage"] != resp["pageview_usage"] || resp["event_limit"] != resp["pageview_limit"] || resp["event_hard_ceiling"] != resp["pageview_hard_ceiling"] {
		t.Errorf("event_* and pageview_* differ: %v", resp)
	}
}

func TestGetSubscriptionHandler_HasPaymentMethod_RequiresMandate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	nextChargeOn := billing.NewChargeDate(2026, time.April, 1)

	// The predecessor of this test mocked payment_source_id — a Chargebee-era
	// column no Mollie-era write path populates, so it green-lit a field that
	// was permanently false in production (F-A19). The mandate is what the
	// activation path actually records, and what /switch now routes on.
	tests := []struct {
		name              string
		customerID        string
		mandateID         string
		wantPaymentMethod bool
	}{
		{"customer only, no mandate", "cst_123", "", false},
		{"customer and mandate", "cst_123", "mdt_456", true},
		{"no customer, no mandate", "", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := &mockSubscriptionStore{
				getOrganizationBilling: func(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
					return &database.OrganizationBilling{
						OrganizationID:    orgID,
						BillingCustomerID: tt.customerID,
						BillingMandateID:  tt.mandateID,
						PlanID:            "solo",
						BillingInterval:   "month",
						PageviewLimit:     10000,
						NextChargeOn:      nextChargeOn,
					}, nil
				},
				countSitesByOrganization: func(ctx context.Context, orgID string) (int, error) {
					return 0, nil
				},
				getOrgPageviewUsage: func(ctx context.Context, orgID string, start, end time.Time) (int64, error) {
					return 0, nil
				},
			}
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set("userID", "user-1")
				c.Set("organizationID", "org-1")
				c.Next()
			})
			router.GET("/subscription", GetSubscriptionHandler(db, billing.DefaultDunningDays))

			req := httptest.NewRequest(http.MethodGet, "/subscription", nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
			}
			var resp map[string]interface{}
			if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			got := resp["has_payment_method"].(bool)
			if got != tt.wantPaymentMethod {
				t.Errorf("has_payment_method = %v, want %v", got, tt.wantPaymentMethod)
			}
		})
	}
}

var _ SubscriptionStore = (*database.Client)(nil)

// ---------- Downgrade credit-note scenario pinning (§5) ----------

// TestPinnedDowngradeRefundScenario_PinsFromActualPaidInvoice asserts the downgrade
// credit note inherits the actual-paid invoice's VAT scenario + country (the row
// resolveActualPaidCents reads, keyed on last_payment_id) rather than the
// request-time scenario. The org is currently NL; the original invoice booked
// eu_reverse_charge — the pin must return eu_reverse_charge, not the request scenario.
func TestPinnedDowngradeRefundScenario_PinsFromActualPaidInvoice(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", "active", 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	lastPaymentID := "tr_lastpaid_" + orgID
	if _, err := db.GetDB().ExecContext(ctx,
		`UPDATE organization_billing SET billing_country='NL', vat_id='NL123456789B01', last_payment_id=$2 WHERE organization_id=$1`,
		orgID, lastPaymentID); err != nil {
		t.Fatalf("set org NL+vat+lastpayment: %v", err)
	}
	seedInvoiceMirror(t, db, orgID, lastPaymentID, "NL", "eu_reverse_charge")

	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	// The pin ignores the org's current details in favor of the original invoice's
	// eu_reverse_charge.
	scenario, country := pinnedDowngradeRefundScenario(ctx, db, ob)
	if scenario != billing.VATEU {
		t.Errorf("pinned scenario = %v, want eu_reverse_charge (from actual-paid invoice)", scenario)
	}
	if country != "NL" {
		t.Errorf("pinned country = %q, want NL", country)
	}
}

// TestPinnedDowngradeRefundScenario_FallsBackKeepsStoredVATScenario asserts that when
// no invoice mirror exists for last_payment_id, the pin recomputes the scenario from
// the org's stored (checkout-validated) VAT id — an NL org with a VAT id keeps
// eu_reverse_charge rather than downgrading to domestic — and returns the org's
// current country. No live VIES call is made.
func TestPinnedDowngradeRefundScenario_FallsBackKeepsStoredVATScenario(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", "active", 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	if _, err := db.GetDB().ExecContext(ctx,
		`UPDATE organization_billing SET billing_country='NL', vat_id='NL123456789B01', last_payment_id='tr_nomirror_'||$1 WHERE organization_id=$1`, orgID); err != nil {
		t.Fatalf("set org NL+vat+lastpayment: %v", err)
	}

	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	scenario, country := pinnedDowngradeRefundScenario(ctx, db, ob)
	if scenario != billing.VATEU {
		t.Errorf("fallback scenario = %v, want eu_reverse_charge (recomputed from stored VAT id)", scenario)
	}
	if country != "NL" {
		t.Errorf("fallback country = %q, want NL (org current)", country)
	}
}

// TestPinnedDowngradeRefundScenario_FallsBackToDomesticWhenNoVATID asserts the same
// no-mirror fallback degrades to domestic for an org with NO stored VAT id — the
// stored-VAT-id trust must not manufacture a reverse charge out of nothing.
func TestPinnedDowngradeRefundScenario_FallsBackToDomesticWhenNoVATID(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", "active", 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	if _, err := db.GetDB().ExecContext(ctx,
		`UPDATE organization_billing SET billing_country='FR', vat_id='', last_payment_id='tr_nomirror_'||$1 WHERE organization_id=$1`, orgID); err != nil {
		t.Fatalf("set org FR, no vat, lastpayment: %v", err)
	}

	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	scenario, country := pinnedDowngradeRefundScenario(ctx, db, ob)
	if scenario != billing.VATDomestic {
		t.Errorf("no-vat fallback scenario = %v, want domestic (no VAT id → no reverse charge)", scenario)
	}
	if country != "FR" {
		t.Errorf("fallback country = %q, want FR (org current)", country)
	}
}

// A team paying an agreed price gets agreed_price on its subscription, and first_period says whether it is still in the
// period the offer's first price paid for: true while its last payment is the one that accepted the offer.
func TestGetSubscriptionHandler_AgreedPriceFirstPeriod(t *testing.T) {
	gin.SetMode(gin.TestMode)
	list := int64(29000)
	offer := &database.BillingOffer{
		ID: "offer-1", OrganizationID: "org-1", PlanID: "business", EventLimit: 250000, Interval: "year",
		FirstPriceCents: 25000, RenewalPriceCents: 29000, ListPriceCents: &list, Status: billing.OfferStatusAccepted,
		AcceptedPaymentID: "tr_first",
	}
	for _, tc := range []struct {
		name        string
		lastPayment string
		want        bool
	}{
		{"paid with the offer's first price", "tr_first", true},
		{"renewed since", "tr_renewal", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &mockSubscriptionStore{
				getOrganizationBilling: func(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
					return &database.OrganizationBilling{
						OrganizationID: orgID, PlanID: "business", BillingInterval: "year", PageviewLimit: 250000,
						SubscriptionStatus: "active", AgreedOfferID: "offer-1", LastPaymentID: tc.lastPayment,
					}, nil
				},
				billingOffer: offer,
			}
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set("userID", "user-1")
				c.Set("organizationID", "org-1")
				c.Next()
			})
			router.GET("/subscription", GetSubscriptionHandler(db, billing.DefaultDunningDays))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/subscription", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			var resp struct {
				Agreed *struct {
					OfferID     string `json:"offer_id"`
					FirstPeriod bool   `json:"first_period"`
					First       struct {
						Price int64 `json:"price"`
					} `json:"first"`
					Renewal struct {
						Price int64 `json:"price"`
					} `json:"renewal"`
				} `json:"agreed_price"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Agreed == nil || resp.Agreed.OfferID != "offer-1" || resp.Agreed.First.Price != 25000 || resp.Agreed.Renewal.Price != 29000 {
				t.Fatalf("agreed_price = %+v", resp.Agreed)
			}
			if resp.Agreed.FirstPeriod != tc.want {
				t.Errorf("first_period = %v, want %v", resp.Agreed.FirstPeriod, tc.want)
			}
		})
	}
}
