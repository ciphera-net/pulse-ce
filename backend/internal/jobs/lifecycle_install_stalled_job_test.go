//go:build !community

package jobs

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// 🔑 PER SITE, and this is the one place in the lifecycle family where a site
// id in the dedup key is CORRECT rather than the bug it would be elsewhere.
// The message is about one site being wrong; a workspace with three sites and
// two bad snippets should hear about both. first-data is the opposite case,
// where a per-site key would re-fire on every new site a workspace ever added.
func TestLifecycleInstallStalledDedupKeyIsPerSite(t *testing.T) {
	const a = "b3f1c0de-0000-4000-8000-00000000000a"
	const b = "b3f1c0de-0000-4000-8000-00000000000b"

	k := lifecycleInstallStalledDedupKey(a)
	if k != lifecycleInstallStalledDedupKey(a) {
		t.Fatal("dedup key is not stable")
	}
	if want := "lifecycle_install_stalled:" + a; k != want {
		t.Errorf("dedup key = %q, want %q", k, want)
	}
	if k == lifecycleInstallStalledDedupKey(b) {
		t.Error("two sites share a dedup key — a workspace with two bad installs " +
			"would only ever hear about one of them")
	}
	// Nothing time-varying: the same site is judged on every ask, so a key
	// carrying a date would send one email per ask.
	for _, y := range []string{"2026", "2027"} {
		if strings.Contains(k, y) {
			t.Errorf("dedup key contains what looks like a date (%q): %q", y, k)
		}
	}
}

// 🔴 first_event_at IS NULL IS NOT "NOTHING ARRIVED" (audit D4). Each case here is a different message, or none,
// and the one production case that started this is the "every event quarantined" row: 87 events from a headless
// browser, a verified site, and an email that said the snippet was missing.
func TestClassifyInstallTraffic(t *testing.T) {
	cases := []struct {
		name       string
		verified   bool
		dropped    map[string]int64
		wantClass  installTraffic
		wantReason string
	}{
		{"nothing reached ingest", false, nil, installTrafficNone, ""},
		{"an empty drop map is nothing too", false, map[string]int64{}, installTrafficNone, ""},
		{"every event quarantined (the D4 site)", true, map[string]int64{"quarantined": 87}, installTrafficFiltered, "automated"},
		{"every event excluded by a page rule", true, map[string]int64{"page_rule_exclude": 4}, installTrafficFiltered, "page_rules"},
		{"mixed filters are not one named class", true, map[string]int64{"quarantined": 80, "page_rule_exclude": 5}, installTrafficFiltered, "other"},
		// * The bot filter (Cerberus v2) counts its request-rule drops under bot_<rule> instead of quarantining:
		// * every one of them, alone or with the previous filter's quarantine, is still "automated".
		{"every event filtered by the bot filter's request rules", true, map[string]int64{"bot_datacenter": 40, "bot_known_bot": 7}, installTrafficFiltered, "automated"},
		{"the old quarantine and the new filter together", true, map[string]int64{"quarantined": 3, "bot_automation": 9}, installTrafficFiltered, "automated"},
		{"the bot filter and a page rule are not one named class", true, map[string]int64{"bot_datacenter": 40, "page_rule_exclude": 2}, installTrafficFiltered, "other"},
		{"test traffic alone is unnamed", true, map[string]int64{"test_traffic": 3}, installTrafficFiltered, "other"},
		// A retired event returns before auto-verify, so this site is NOT verified, and the drop alone is
		// what says something reached Pulse.
		{"a drop without verification still means it arrived", false, map[string]int64{"retired_event": 2}, installTrafficFiltered, "other"},
		{"over the workspace's ceiling", true, map[string]int64{"over_hard_ceiling": 1305}, installTrafficRefused, ""},
		{"a refusal outranks a filter", true, map[string]int64{"quarantined": 87, "over_hard_ceiling": 1}, installTrafficRefused, ""},
		{"a site rate limit is a refusal", true, map[string]int64{"site_rate_limit": 9}, installTrafficRefused, ""},
		{"a session rate limit is a refusal", true, map[string]int64{"session_rate_limit": 9}, installTrafficRefused, ""},
		{"zero counts are not drops", false, map[string]int64{"quarantined": 0}, installTrafficNone, ""},
		{"verified with nothing stored and nothing dropped", true, nil, installTrafficUnexplained, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotClass, gotReason := classifyInstallTraffic(database.StalledInstall{Verified: c.verified, Dropped: c.dropped})
			if gotClass != c.wantClass || gotReason != c.wantReason {
				t.Errorf("classify = (%q, %q), want (%q, %q)", gotClass, gotReason, c.wantClass, c.wantReason)
			}
		})
	}
}

// The payload's filter class is a customer-facing vocabulary. site_ingest_drops' reason slugs are operator-only
// (migration 166), so none of them may ever come out of the classifier.
func TestClassifyInstallTrafficNeverEmitsADropSlug(t *testing.T) {
	for _, r := range metrics.IngestDropReasons {
		_, reason := classifyInstallTraffic(database.StalledInstall{Verified: true, Dropped: map[string]int64{r: 1}})
		if reason == r {
			t.Errorf("the classifier passed the internal slug %q through as a filter class", r)
		}
		switch reason {
		case "", "automated", "page_rules", "other":
		default:
			t.Errorf("drop %q produced filter class %q, outside the payload's vocabulary", r, reason)
		}
	}
}
