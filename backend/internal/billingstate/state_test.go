package billingstate

import "testing"

// MUTATION CHECKS (08-11-2026): dropping `subscriptionID == ""` makes the paying row a grant; dropping IsActiveLike
// makes the ended grant one; dropping hasGrantEnd makes the plan with no end date one.
func TestIsGrant(t *testing.T) {
	cases := []struct {
		name, plan, status, subscription string
		hasGrantEnd                      bool
		want                             bool
	}{
		{"a grant", "pioneer", StatusActive, "", true, true},
		{"a grant on the legacy trialing status", "business", StatusTrialing, "", true, true},
		{"paying, an old grant date left on the row", "business", StatusActive, "sub_live", true, false},
		{"a grant that ended: free and canceled, date kept", "free", StatusCanceled, "", true, false},
		{"a paid plan that was canceled, with a date", "business", StatusCanceled, "", true, false},
		{"past due, with a date", "business", StatusPastDue, "", true, false},
		{"a paid plan with no end date", "business", StatusActive, "", false, false},
		{"the free tier", "free", StatusNever, "", false, false},
		{"no plan, with a date", "", StatusActive, "", true, false},
	}
	for _, c := range cases {
		if got := IsGrant(c.plan, c.status, c.subscription, c.hasGrantEnd); got != c.want {
			t.Errorf("%s: IsGrant = %v, want %v", c.name, got, c.want)
		}
	}
}
