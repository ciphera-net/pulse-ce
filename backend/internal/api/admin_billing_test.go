//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The operator's billing route. No database: the overview is billingoverview.BuildOverview's, tested there; this pins
// the route's answer, its auth and its mount.

type billingSource struct {
	fail bool
}

func (s *billingSource) ListBillingOverviewRows(context.Context) ([]database.BillingOverviewRow, error) {
	if s.fail {
		return nil, errors.New("database down")
	}
	next, _ := billingstate.ParseChargeDate("2099-01-10")
	return []database.BillingOverviewRow{{
		OrganizationID: "11111111-1111-4111-8111-111111111111", PlanID: "business", BillingInterval: "month",
		PageviewLimit: 50000, SubscriptionStatus: "active", SubscriptionID: "sub_1", NextChargeOn: next,
		BillingCountry: "BE", VatID: "BE0123456789",
	}}, nil
}
func (s *billingSource) ListBillingMoney(context.Context, time.Time, time.Time) ([]database.BillingMoneyRow, error) {
	return []database.BillingMoneyRow{{OrganizationID: "11111111-1111-4111-8111-111111111111", ProviderPaymentID: "tr_1",
		DocumentType: "invoice", Status: "paid", AmountCents: 1240, VATCents: 260, TotalCents: 1500, BookedAt: time.Now()}}, nil
}
func (s *billingSource) ListBillingChargebacks(context.Context, time.Time, time.Time) ([]database.BillingChargeback, error) {
	return nil, nil
}
func (s *billingSource) ListOpenRefundIntents(context.Context, time.Time) ([]database.OpenRefundIntent, error) {
	return nil, nil
}
func (s *billingSource) GetOrganizationsByIDs(context.Context, []string) (map[string]database.OrganizationDirectoryRow, error) {
	return map[string]database.OrganizationDirectoryRow{"11111111-1111-4111-8111-111111111111": {Name: "Harbour Notes"}}, nil
}

func billingRouter(src *billingSource) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret, InternalSecretID: "the-id-service-secret", BillingDunningDays: 14}
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin", RequireInternalCaller("admin", InternalCallerWarden))
	ga.GET("/billing", AdminBillingHandler(src, cfg))
	return r
}

func getBilling(r *gin.Engine, secret string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/internal/admin/billing", nil)
	if secret != "" {
		req.Header.Set("X-Internal-Secret", secret)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestAdminBilling_AnswersTheOverview: Warden's key reads the paying team with its name, price and next charge, this
// month's revenue without VAT, and the rules the page states; never the VAT number; a failed read is a 500 with a
// sentence, never a partial answer.
func TestAdminBilling_AnswersTheOverview(t *testing.T) {
	w := getBilling(billingRouter(&billingSource{}), testInternalSecret)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var got struct {
		Currency string `json:"currency"`
		Rules    struct {
			DunningDays int `json:"dunning_days"`
		} `json:"rules"`
		ThisMonth struct {
			Payments        int   `json:"payments"`
			RevenueNetCents int64 `json:"revenue_net_cents"`
		} `json:"this_month"`
		Counts struct {
			Paying int `json:"paying"`
		} `json:"counts"`
		Paying []struct {
			Name          *string `json:"name"`
			PriceNetCents *int64  `json:"price_net_cents"`
			NextChargeOn  *string `json:"next_charge_on"`
			State         string  `json:"state"`
		} `json:"paying"`
		Attention []json.RawMessage `json:"attention"`
		Scheduled []json.RawMessage `json:"scheduled"`
		Grants    []json.RawMessage `json:"grants"`
		Returned  []json.RawMessage `json:"returned"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Currency != "EUR" || got.Rules.DunningDays != 14 || got.Counts.Paying != 1 || len(got.Paying) != 1 {
		t.Fatalf("answer %s", w.Body.String())
	}
	p := got.Paying[0]
	if p.Name == nil || *p.Name != "Harbour Notes" || p.PriceNetCents == nil || *p.PriceNetCents != 1240 ||
		p.NextChargeOn == nil || *p.NextChargeOn != "2099-01-10" || p.State != "active" {
		t.Errorf("paying team %+v", p)
	}
	if got.ThisMonth.Payments != 1 || got.ThisMonth.RevenueNetCents != 1240 {
		t.Errorf("this month %+v, want one payment of 1240 without VAT", got.ThisMonth)
	}
	// The lists are lists even when empty: an absent list would read as "nothing", which is what an older Pulse sends.
	if got.Attention == nil || got.Scheduled == nil || got.Grants == nil || got.Returned == nil {
		t.Errorf("an empty list was sent as null: %s", w.Body.String())
	}
	if body := w.Body.String(); strings.Contains(body, "BE0123456789") || strings.Contains(body, "@") || strings.Contains(body, "email") {
		t.Errorf("the answer carries a VAT number or an address: %s", body)
	}

	w = getBilling(billingRouter(&billingSource{fail: true}), testInternalSecret)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "could not be read") || strings.Contains(w.Body.String(), "database down") {
		t.Errorf("failure: %d %s; want a 500 with the route's sentence and not the cause", w.Code, w.Body.String())
	}
}

// TestAdminBilling_IsWardensAlone: no key, 401; another caller's key (ciphera-id's), 403; Warden's, 200.
func TestAdminBilling_IsWardensAlone(t *testing.T) {
	r := billingRouter(&billingSource{})
	for _, c := range []struct {
		name   string
		secret string
		want   int
	}{{"no key", "", http.StatusUnauthorized}, {"a wrong key", "not-a-key", http.StatusUnauthorized},
		{"another caller's key", "the-id-service-secret", http.StatusForbidden}, {"Warden's key", testInternalSecret, http.StatusOK}} {
		if w := getBilling(r, c.secret); w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.want)
		}
	}
}

// TestAdminBilling_IsMountedOnlyOnTheInternalAdminSurface reads main.go: one mount, on internalAdmin, GET; a comment
// naming the handler does not count as a mount.
func TestAdminBilling_IsMountedOnlyOnTheInternalAdminSurface(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	code := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(src), "")
	code = regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(code, "")
	var mounts []string
	for _, line := range strings.Split(code, "\n") {
		if strings.Contains(line, "AdminBillingHandler") {
			mounts = append(mounts, strings.TrimSpace(line))
		}
	}
	if len(mounts) != 1 {
		t.Fatalf("AdminBillingHandler must be mounted exactly once, found %d: %v", len(mounts), mounts)
	}
	if !regexp.MustCompile(`^internalAdmin\.GET\("/billing", api\.AdminBillingHandler\(db, cfg\)\)$`).MatchString(mounts[0]) {
		t.Errorf("mounted outside internalAdmin, with the wrong verb or path, or without the deployment's billing settings:\n  %s", mounts[0])
	}
}
