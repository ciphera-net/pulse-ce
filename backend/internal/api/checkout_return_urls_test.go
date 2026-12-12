//go:build !community

package api

import "testing"

// TestCheckoutReturnURLs_SetupCarriesTheChoice: the setup's checkout returns to /setup/done with the plan choice, so the
// payment return names the plan while it confirms and its "Try again" reopens the sheet with the same plan, interval
// and tier; the cancel address carries the same choice back to the sheet. /switch and Settings are unchanged.
func TestCheckoutReturnURLs_SetupCarriesTheChoice(t *testing.T) {
	cases := []struct {
		returnTo, wantRedirect, wantCancel string
	}{
		{"", "https://pulse.test/setup/done?from=checkout&interval=year&limit=250000&plan=business",
			"https://pulse.test/setup/plan?canceled=true&interval=year&limit=250000&plan=business"},
		{"unknown-surface", "https://pulse.test/setup/done?from=checkout&interval=year&limit=250000&plan=business",
			"https://pulse.test/setup/plan?canceled=true&interval=year&limit=250000&plan=business"},
		{"switch", "https://pulse.test/switch?from=checkout",
			"https://pulse.test/switch?canceled=true&interval=year&limit=250000&plan=business"},
		{"billing", "https://pulse.test/settings/organization/billing?from=checkout",
			"https://pulse.test/settings/organization/billing?canceled=true"},
	}
	for _, c := range cases {
		r, k := checkoutReturnURLs("https://pulse.test", c.returnTo, "business", "year", 250000)
		if r != c.wantRedirect || k != c.wantCancel {
			t.Errorf("returnTo %q: redirect %q cancel %q; want %q and %q", c.returnTo, r, k, c.wantRedirect, c.wantCancel)
		}
	}
}
