//go:build !community

package jobs

import (
	"strings"
	"testing"
)

// 🔴 THE ONE THAT MATTERS MOST, and it matters more here than for the nudge.
//
// The dedup key IS the exactly-once guarantee: pulse-backend runs two replicas
// and a message can be asked for more than once (a journey asking twice), so
// what stops the second send is Iris's UNIQUE INDEX on (product, dedup_key).
//
// That only holds while the key is stable. Two ways to break it, and this type
// is exposed to BOTH where the nudge is exposed to one:
//
//  1. Anything time-varying (a date, an age) mints a fresh key on every ask and
//     produces one email per ask, forever.
//  2. Anything per-SITE fires again for every new site the workspace ever adds,
//     so a customer with five sites gets five "your FIRST data arrived" emails.
//     The nudge cannot have this bug because a site-less org has no site to
//     scope by; this type carries a SiteID in its payload and in its link, which
//     is exactly what makes reaching for it in the key a live temptation.
func TestLifecycleFirstDataDedupKeyIsStableOverTime(t *testing.T) {
	const org = "6cade315-b901-4e3e-a7e4-71ffc610ebb2"
	first := lifecycleFirstDataDedupKey(org)
	if got := lifecycleFirstDataDedupKey(org); got != first {
		t.Fatalf("dedup key is not stable: %q then %q", first, got)
	}
	if want := "lifecycle_first_data:" + org; first != want {
		t.Errorf("dedup key = %q, want %q", first, want)
	}
	// Nothing that varies with time may appear in it. A year is the cheapest
	// canary: any date-derived component contains one.
	for _, y := range []string{"2026", "2027"} {
		if strings.Contains(first, y) {
			t.Errorf("dedup key contains what looks like a date (%q): %q", y, first)
		}
	}
	// And no step suffix: there is no sequence here, this fires once in a
	// workspace's life. A ":s1" would imply a second message that does not
	// exist and would change the key if anyone ever "corrected" the number.
	if strings.Contains(first, ":s") {
		t.Errorf("dedup key carries a step suffix but this type has no sequence: %q", first)
	}
}

func TestLifecycleFirstDataDedupKeyIsPerOrganisationNotPerSite(t *testing.T) {
	if lifecycleFirstDataDedupKey("org-a") == lifecycleFirstDataDedupKey("org-b") {
		t.Error("two workspaces share a dedup key — one of them would never be told")
	}
	// The signature takes an org and nothing else, so a site id cannot leak in
	// by accident. This asserts the SHAPE rather than the behaviour, because
	// the behaviour it protects (one email per workspace, not per site) is
	// invisible until a real multi-site workspace exists.
	const org = "6cade315-b901-4e3e-a7e4-71ffc610ebb2"
	if got := lifecycleFirstDataDedupKey(org); strings.Count(got, ":") != 1 {
		t.Errorf("dedup key has more than one component, which is how a site id gets in: %q", got)
	}
}
