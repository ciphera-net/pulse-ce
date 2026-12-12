package api

import (
	"strings"
	"sync/atomic"
)

// Test-traffic exclusion — the write-time safety net that keeps synthetic
// verification / E2E traffic out of the dataset that staging shares with
// production. A configured allowlist of domains is marked IsTest at ingest and
// DROPPED before the INSERT (internal/eventbuffer). Empty allowlist ⇒ the whole
// mechanism is inert (the production default): no event is ever flagged.
//
// The set is stored in an atomic.Pointer so it can be configured once at
// startup and read lock-free on the hot ingest path.

var testTrafficDomains atomic.Pointer[map[string]struct{}]

// SetTestTrafficDomains installs the allowlist of test-traffic domains. Call
// once at startup with cfg.TestTrafficDomains split on commas. Domains are
// lowercased and trimmed; blanks are ignored.
func SetTestTrafficDomains(domains []string) {
	set := make(map[string]struct{}, len(domains))
	for _, d := range domains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d != "" {
			set[d] = struct{}{}
		}
	}
	testTrafficDomains.Store(&set)
}

// isTestTrafficDomain reports whether events for domain must be treated as test
// traffic and dropped before persistence. It is false for every domain until
// SetTestTrafficDomains installs a non-empty allowlist.
func isTestTrafficDomain(domain string) bool {
	set := testTrafficDomains.Load()
	if set == nil || len(*set) == 0 {
		return false
	}
	_, ok := (*set)[strings.ToLower(strings.TrimSpace(domain))]
	return ok
}
