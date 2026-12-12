package database

import (
	"testing"
	"time"
)

// TestOrganizationBillingUsageAnchor: the event meter counts from the open amount's anchor while one is stored, else
// from the last payment, and with neither (or no row) from nothing (the calendar month).
//
// MUTATION CHECK: return LastPaymentAt whatever is stored, and the second case answers the payment.
func TestOrganizationBillingUsageAnchor(t *testing.T) {
	paid := time.Date(2026, time.December, 9, 20, 42, 31, 0, time.UTC)
	anchor := time.Date(2026, time.December, 8, 4, 35, 29, 0, time.UTC)
	for _, tc := range []struct {
		name string
		row  *OrganizationBilling
		want *time.Time
	}{
		{"no row", nil, nil},
		{"an open amount set the meter's anchor", &OrganizationBilling{LastPaymentAt: &paid, UsageAnchorAt: &anchor}, &anchor},
		{"no anchor: the last payment, as before", &OrganizationBilling{LastPaymentAt: &paid}, &paid},
		{"no payment at all", &OrganizationBilling{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.row.UsageAnchor()
			if (got == nil) != (tc.want == nil) || (got != nil && !got.Equal(*tc.want)) {
				t.Fatalf("UsageAnchor() = %v, want %v", got, tc.want)
			}
		})
	}
}
