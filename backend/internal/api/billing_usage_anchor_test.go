//go:build !community

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
)

// After a paid open amount the event meter counts from the renewal (ruling R244, migration 326): the readers of the
// meter's window, the team's Billing read and Warden's team usage, count from the row's UsageAnchor, which is the
// stored anchor while there is one and the last payment otherwise. The usage checker's half is in
// internal/usagechecker; the webhook that stores the anchor is billing_usage_anchor_db_test.go.

// TestGetSubscriptionHandler_CountsFromTheMetersAnchor: the Billing read's event_usage is counted over the window from
// the stored anchor, never from the payment after it. The control, a row with no anchor, counts from its payment.
//
// MUTATION CHECK: hand UsageWindow orgBilling.LastPaymentAt again, and the paid-late row counts from its payment.
func TestGetSubscriptionHandler_CountsFromTheMetersAnchor(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Now().UTC()
	paidAt := now.Add(-2 * time.Hour).Truncate(time.Second)
	anchor := now.Add(-38 * time.Hour).Truncate(time.Second)
	for _, tc := range []struct {
		name      string
		anchor    *time.Time
		wantStart time.Time
	}{
		{"paid late: from the renewal", &anchor, anchor},
		{"no anchor: from the payment, as before", nil, paidAt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotStart, gotEnd time.Time
			db := &mockSubscriptionStore{
				getOrganizationBilling: func(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
					return &database.OrganizationBilling{OrganizationID: orgID, PlanID: "business", BillingInterval: "month",
						PageviewLimit: 100000, SubscriptionStatus: "active", BillingSubscriptionID: "sub_new",
						NextChargeOn: billing.ChargeDateFromTime(anchor.AddDate(0, 1, 0)), LastPaymentAt: &paidAt, UsageAnchorAt: tc.anchor}, nil
				},
				getOrgPageviewUsage: func(ctx context.Context, orgID string, start, end time.Time) (int64, error) {
					gotStart, gotEnd = start, end
					return 581, nil
				},
			}
			router := gin.New()
			router.Use(func(c *gin.Context) { c.Set("organizationID", "org-1"); c.Next() })
			router.GET("/subscription", GetSubscriptionHandler(db, billing.DefaultDunningDays))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/subscription", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
			}
			if !gotStart.Equal(tc.wantStart) || !gotEnd.Equal(tc.wantStart.AddDate(0, 1, 0)) {
				t.Errorf("counted [%v, %v), want [%v, %v)", gotStart, gotEnd, tc.wantStart, tc.wantStart.AddDate(0, 1, 0))
			}
			var resp map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp["event_usage"] != float64(581) {
				t.Errorf("event_usage = %v (%v), want 581", resp["event_usage"], err)
			}
		})
	}
}

// TestAdminOrgUsage_CountsFromTheMetersAnchor: Warden's team page and team list read the same window: the team page
// counts from the anchor, and the list uses the usage checker's measurement of that window (and not one from the
// payment).
//
// MUTATION CHECK: hand UsageWindow b.LastPaymentAt again in entitlementAndWindow, and the window starts at the payment.
func TestAdminOrgUsage_CountsFromTheMetersAnchor(t *testing.T) {
	paidAt := time.Date(2026, time.December, 9, 20, 42, 31, 0, time.UTC)
	anchor := time.Date(2026, time.December, 8, 4, 35, 29, 0, time.UTC)
	monthEnd := time.Date(2027, time.January, 8, 4, 35, 29, 0, time.UTC)
	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	row := &database.OrganizationBilling{OrganizationID: "late", PlanID: "business", PageviewLimit: 100000,
		SubscriptionStatus: "active", BillingSubscriptionID: "sub_new", LastPaymentAt: &paidAt, UsageAnchorAt: &anchor}

	store := &fakeUsageStore{counts: map[string]int64{"late": 581}}
	u := resolveAdminOrgUsage(context.Background(), store, "late", row, now)
	if u.UsageWindowStart != "2026-12-08T04:35:29Z" || u.UsageWindowEnd != "2027-01-08T04:35:29Z" || !u.UsageWindowAnchor {
		t.Fatalf("team page window %s..%s anchored=%v, want 2026-12-08T04:35:29Z..2027-01-08T04:35:29Z anchored",
			u.UsageWindowStart, u.UsageWindowEnd, u.UsageWindowAnchor)
	}
	if w := store.windows["late"]; !w[0].Equal(anchor) || !w[1].Equal(monthEnd) || u.EventUsage == nil || *u.EventUsage != 581 {
		t.Fatalf("counted %v over [%v, %v), want 581 over the renewal's month", u.EventUsage, w[0], w[1])
	}

	// The list: the checker's measurement of the renewal's month is this window's; one from the payment is not.
	renewalMonth := &database.WorkspaceUsage{WindowStart: anchor, WindowEnd: monthEnd, Pageviews: 581, PlanLimit: 100000,
		MeasuredAt: now.Add(-time.Hour)}
	if l := storedAdminOrgUsage(row, renewalMonth, now); l.EventUsage == nil || *l.EventUsage != 581 {
		t.Fatalf("the list did not use the measurement of the renewal's month: %+v", l)
	}
	fromPayment := &database.WorkspaceUsage{WindowStart: paidAt, WindowEnd: paidAt.AddDate(0, 1, 0), Pageviews: 3, PlanLimit: 100000,
		MeasuredAt: now.Add(-time.Hour)}
	if l := storedAdminOrgUsage(row, fromPayment, now); l.EventUsage != nil {
		t.Fatalf("the list used a measurement from the payment, which is not the team's window: %+v", l)
	}
}
