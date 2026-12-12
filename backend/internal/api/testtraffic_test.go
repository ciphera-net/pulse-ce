package api

import "testing"

func TestTestTrafficDomainsInertByDefault(t *testing.T) {
	// A fresh process (no SetTestTrafficDomains, or an empty allowlist) must
	// never flag anything — this is the production posture.
	SetTestTrafficDomains(nil)
	if isTestTrafficDomain("example.com") {
		t.Fatal("no domain should be test traffic when the allowlist is empty")
	}
	SetTestTrafficDomains([]string{"", "   "})
	if isTestTrafficDomain("example.com") {
		t.Fatal("blank allowlist entries must not enable the exclusion")
	}
}

func TestTestTrafficDomainMatch(t *testing.T) {
	SetTestTrafficDomains([]string{"Pulse-E2E.invalid", " probe.test "})
	defer SetTestTrafficDomains(nil) // restore inert state for other tests

	cases := []struct {
		domain string
		want   bool
	}{
		{"pulse-e2e.invalid", true}, // case-insensitive match
		{"PULSE-E2E.INVALID", true}, // input is normalized too
		{"  probe.test  ", true},    // trimmed
		{"example.com", false},      // a real domain is never test
		{"e2e.invalid", false},      // no partial/suffix matching
		{"pulse-e2e.invalid.evil.com", false},
	}
	for _, tc := range cases {
		if got := isTestTrafficDomain(tc.domain); got != tc.want {
			t.Fatalf("isTestTrafficDomain(%q) = %v, want %v", tc.domain, got, tc.want)
		}
	}
}
