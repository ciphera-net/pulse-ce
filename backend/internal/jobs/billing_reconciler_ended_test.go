//go:build !community

package jobs

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestNoteEndedSubscription: an active team that is not cancelling, whose subscription Mollie has ended, is a
// divergence (its plan never renews); a past-due team's ended subscription is expected inside the failed-payment
// window, and a cancelling team's was cancelled at the click (billing audit 06-12-2026, F14).
func TestNoteEndedSubscription(t *testing.T) {
	read := func() float64 {
		t.Helper()
		var m dto.Metric
		if err := metrics.BillingStateDivergence.(prometheus.Metric).Write(&m); err != nil {
			t.Fatalf("read divergence counter: %v", err)
		}
		return m.GetCounter().GetValue()
	}
	for _, tc := range []struct {
		name       string
		local      string
		cancelling bool
		mollie     string
		want       float64
	}{
		{"active_team_cancelled_subscription", billingstate.StatusActive, false, "canceled", 1},
		{"active_team_completed_subscription", billingstate.StatusActive, false, "completed", 1},
		{"active_team_live_subscription", billingstate.StatusActive, false, "active", 0},
		{"active_team_suspended_subscription", billingstate.StatusActive, false, "suspended", 0},
		{"cancelling_team", billingstate.StatusActive, true, "canceled", 0},
		{"past_due_team", billingstate.StatusPastDue, false, "canceled", 0},
		{"cancelled_team", billingstate.StatusCanceled, false, "canceled", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := read()
			noteEndedSubscription(
				database.ReconcileSubject{OrganizationID: "org", SubscriptionID: "sub", SubscriptionStatus: tc.local, CancelAtPeriodEnd: tc.cancelling},
				billing.MollieSchedule{SubscriptionID: "sub", Status: tc.mollie},
			)
			if got := read() - before; got != tc.want {
				t.Errorf("divergence counted %v, want %v", got, tc.want)
			}
		})
	}
}
