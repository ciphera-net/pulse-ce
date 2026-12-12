//go:build community && !paid

package ceauth

import "testing"

// TestCommunityFreeMountsNoEmailRoute: the free Community Edition sends no email (ruled 10-12-2026), so none
// of the flows that work through an emailed link is mounted, and each answers the router's 404. Read from the router
// Mount builds, so a route registered anywhere in the package is seen.
//
// MUTATION CHECK: register any of them in emailchange_free.go's mountEmailRoutes (or in Mount) and it fails.
func TestCommunityFreeMountsNoEmailRoute(t *testing.T) {
	got := mountedRoutes(t)
	for _, route := range emailLinkRoutes {
		if got[route] {
			t.Errorf("%s is mounted in the free edition, which sends no email", route)
		}
	}
}
