package notifications

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// 04-11-2026: the uptime and pagespeed payloads carry the site's domain, so the
// email can say "example.com is down" to a person with several sites. Iris
// declares the key as `domain` with additionalProperties false, so a wrong key
// name is a 422 at the outbox, and an empty value must be left off the wire
// rather than sent as "" (ValidatePayload's field count would refuse it, and
// the email would name no site anyway).
func TestSiteDomainOnUptimeAndPagespeedPayloads(t *testing.T) {
	expires := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		typ          NotificationType
		with, absent any
	}{
		{UptimeMonitorDown,
			UptimeMonitorDownPayload{MonitorID: "m", SiteID: "s", StatusCode: 503, Domain: "example.com"},
			UptimeMonitorDownPayload{MonitorID: "m", SiteID: "s", StatusCode: 503}},
		{UptimeMonitorRecovered,
			UptimeMonitorRecoveredPayload{MonitorID: "m", SiteID: "s", DowntimeSeconds: 90, Domain: "example.com"},
			UptimeMonitorRecoveredPayload{MonitorID: "m", SiteID: "s", DowntimeSeconds: 90}},
		{UptimeSSLExpiring,
			UptimeSSLExpiringPayload{MonitorID: "m", SiteID: "s", ExpiresAt: expires, Domain: "example.com"},
			UptimeSSLExpiringPayload{MonitorID: "m", SiteID: "s", ExpiresAt: expires}},
		{SitePagespeedDrop,
			SitePagespeedDropPayload{SiteID: "s", CategorySlug: "performance", ScoreBefore: 92, ScoreAfter: 48, Domain: "example.com"},
			SitePagespeedDropPayload{SiteID: "s", CategorySlug: "performance", ScoreBefore: 92, ScoreAfter: 48}},
		{SitePagespeedRecovered,
			SitePagespeedRecoveredPayload{SiteID: "s", CategorySlug: "performance", ScoreBefore: 42, ScoreAfter: 91, Domain: "example.com"},
			SitePagespeedRecoveredPayload{SiteID: "s", CategorySlug: "performance", ScoreBefore: 42, ScoreAfter: 91}},
	}
	for _, tc := range cases {
		t.Run(string(tc.typ), func(t *testing.T) {
			with, _ := json.Marshal(tc.with)
			if !strings.Contains(string(with), `"domain":"example.com"`) {
				t.Fatalf("payload with a domain = %s, want the key \"domain\"", with)
			}
			if err := ValidatePayload(tc.typ, with); err != nil {
				t.Fatalf("ValidatePayload(with domain) = %v, want nil", err)
			}

			absent, _ := json.Marshal(tc.absent)
			if strings.Contains(string(absent), `"domain"`) {
				t.Fatalf("payload without a domain = %s, want no \"domain\" key (omitempty)", absent)
			}
			if err := ValidatePayload(tc.typ, absent); err != nil {
				t.Fatalf("ValidatePayload(without domain) = %v, want nil", err)
			}
		})
	}
}
