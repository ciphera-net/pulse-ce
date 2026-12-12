//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// fakeOfferReader answers GetBillingOffer from one stored offer, or with an error.
type fakeOfferReader struct {
	offer *database.BillingOffer
	err   error
}

func (f fakeOfferReader) GetBillingOffer(_ context.Context, offerID string) (*database.BillingOffer, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.offer != nil && f.offer.ID == offerID {
		o := *f.offer
		return &o, nil
	}
	return nil, nil
}

// The checkout summary of an offer reads calculate-vat with offer_id: the estimate is the offer's first price, split
// exactly as the checkout charges it, and it refuses what the checkout refuses.
func TestBillingCalculateVAT_PricesAnOpenOffer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const team = "11111111-1111-4111-8111-111111111111"
	const offerID = "22222222-2222-4222-8222-222222222222"
	list := int64(29000)
	open := database.BillingOffer{
		ID: offerID, OrganizationID: team, PlanID: "business", EventLimit: 250000, Interval: "year",
		FirstPriceCents: 25000, RenewalPriceCents: 29000, ListPriceCents: &list,
		AcceptBy: billingstate.ChargeDateFromTime(time.Now().UTC().AddDate(0, 0, 10)), Status: billing.OfferStatusOpen,
	}
	call := func(reader offerReader, orgID, body string) *httptest.ResponseRecorder {
		r := gin.New()
		r.POST("/vat", func(c *gin.Context) {
			if orgID != "" {
				c.Set("organizationID", orgID)
			}
			c.Next()
		}, CalculateVATHandler(reader, &config.Config{}))
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/vat", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w
	}
	body := func(offer, country string, limit int64) string {
		return fmt.Sprintf(`{"plan_id":"business","interval":"year","limit":%d,"country":%q,"offer_id":%q}`, limit, country, offer)
	}
	type estimate struct {
		Base  string `json:"base_amount"`
		VAT   string `json:"vat_amount"`
		Total string `json:"total_amount"`
		Rate  int    `json:"vat_rate"`
	}
	read := func(t *testing.T, w *httptest.ResponseRecorder) estimate {
		t.Helper()
		var e estimate
		if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
			t.Fatalf("decode: %v (%s)", err, w.Body.String())
		}
		return e
	}
	reader := fakeOfferReader{offer: &open}

	// A Belgian consumer pays the offer's €250.00: €206.61 and €43.39 VAT, the checkout's own split.
	w := call(reader, team, body(offerID, "BE", 250000))
	if e := read(t, w); w.Code != http.StatusOK || e.Total != "250.00" || e.Base != "206.61" || e.VAT != "43.39" || e.Rate != 21 {
		t.Errorf("BE with the offer: %d %+v", w.Code, e)
	}
	// Outside the EU the price without VAT is charged, as at checkout.
	w = call(reader, team, body(offerID, "US", 250000))
	if e := read(t, w); w.Code != http.StatusOK || e.Total != "206.61" || e.VAT != "0.00" {
		t.Errorf("US with the offer: %d %+v", w.Code, e)
	}
	// Without offer_id the estimate stays the price list's.
	w = call(reader, team, body("", "BE", 250000))
	if e := read(t, w); w.Code != http.StatusOK || e.Total != "290.00" || e.Base != "239.67" {
		t.Errorf("BE at the list price: %d %+v", w.Code, e)
	}

	// Refusals: another team's offer reads as not found, a closed or expired one as closed, a size that is not the
	// offer's as a bad request, a malformed id as a bad request, a failed read as a server error.
	if w := call(reader, "33333333-3333-4333-8333-333333333333", body(offerID, "BE", 250000)); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "offer_not_found") {
		t.Errorf("another team's offer: %d %s", w.Code, w.Body.String())
	}
	if w := call(reader, team, body("44444444-4444-4444-8444-444444444444", "BE", 250000)); w.Code != http.StatusNotFound {
		t.Errorf("an unknown offer: %d %s", w.Code, w.Body.String())
	}
	withdrawn := open
	withdrawn.Status = billing.OfferStatusWithdrawn
	if w := call(fakeOfferReader{offer: &withdrawn}, team, body(offerID, "BE", 250000)); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "offer_closed") {
		t.Errorf("a withdrawn offer: %d %s", w.Code, w.Body.String())
	}
	expired := open
	expired.AcceptBy = billingstate.ChargeDateFromTime(time.Now().UTC().AddDate(0, 0, -1))
	if w := call(fakeOfferReader{offer: &expired}, team, body(offerID, "BE", 250000)); w.Code != http.StatusConflict {
		t.Errorf("an expired offer: %d %s", w.Code, w.Body.String())
	}
	if w := call(reader, team, body(offerID, "BE", 100000)); w.Code != http.StatusBadRequest {
		t.Errorf("a size that is not the offer's: %d %s", w.Code, w.Body.String())
	}
	if w := call(reader, team, body("not-a-uuid", "BE", 250000)); w.Code != http.StatusBadRequest {
		t.Errorf("a malformed offer id: %d %s", w.Code, w.Body.String())
	}
	if w := call(fakeOfferReader{err: errors.New("db down")}, team, body(offerID, "BE", 250000)); w.Code != http.StatusInternalServerError {
		t.Errorf("a failed read: %d %s", w.Code, w.Body.String())
	}
}
