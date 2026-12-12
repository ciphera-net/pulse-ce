//go:build community && !paid

package config

import (
	"strings"
	"testing"
)

// TestCommunityFreeRefusesPaidSettings: the free Community Edition stops at boot when given a setting of a paid
// feature (email, the AI analyst, uptime and page speed monitoring, Search Console and Bing, growth and scheduled
// reports: plan, D12, §15 and the pre-launch batch of 10-12-2026), and names it, as it does a Cloud-only setting; a
// setting it does not know stays a quiet nothing. The browser runner's address is not one of them (D15: the free
// edition uses the runner for the page picture and the install check), and neither is the GA4 import's own Google
// client (the import stays free).
//
// MUTATION CHECK: drop a name from paidOnlySettings, or the refusal in applyCommunity, and its case fails.
func TestCommunityFreeRefusesPaidSettings(t *testing.T) {
	for key, value := range map[string]string{
		"AI_BASE_URL":                   "http://ollama:11434/v1",
		"AI_MODEL":                      "llama3.1",
		"AI_API_KEY":                    "sk-x",
		"INFOMANIAK_AI_TOKEN":           "t",
		"BARRY_MODEL":                   "m",
		"ANALYST_WATCH_NOT_BEFORE":      "2026-12-01T00:00:00Z",
		"UPTIME_CHECK_RETENTION_DAYS":   "30",
		"MONITORING_DEFAULT_MODE":       "live",
		"PERFORMANCE_REPORT_NOT_BEFORE": "2026-12-01T00:00:00Z",
		"PERFORMANCE_REPORT_MODE":       "live",
		// * Email, every setting of every provider (ruled 10-12-2026: the free edition sends none).
		"EMAIL_PROVIDER":       "smtp",
		"EMAIL_FROM":           "pulse@example.com",
		"EMAIL_REPLY_TO":       "help@example.com",
		"SMTP_HOST":            "smtp.example.com",
		"SMTP_PORT":            "587",
		"SMTP_USERNAME":        "u",
		"SMTP_PASSWORD":        "p",
		"SMTP_SECURITY":        "starttls",
		"LETTERMINT_API_TOKEN": "lm_token",
		"LETTERMINT_ROUTE":     "outgoing",
		"RESEND_API_KEY":       "re_key",
		"ALERT_EMAILS":         "ops@example.com",
		// * The start dates of the jobs that send.
		"INSTALL_SILENT_NOTIFY_NOT_BEFORE":  "2026-12-01T00:00:00Z",
		"PAGE_DECAY_WATCH_NOT_BEFORE":       "2026-12-01T00:00:00Z",
		"REJECTED_EVENTS_NOTIFY_NOT_BEFORE": "2026-12-01T00:00:00Z",
		"WEEKLY_SUMMARY_NOT_BEFORE":         "2026-12-01T00:00:00Z",
		"MONTHLY_SUMMARY_NOT_BEFORE":        "2026-12-01T00:00:00Z",
		"YEARLY_SUMMARY_NOT_BEFORE":         "2026-12-01T00:00:00Z",
		"DAILY_SUMMARY_NOT_BEFORE":          "2026-12-01T00:00:00Z",
		"SITE_MOMENTS_NOT_BEFORE":           "2026-12-01T00:00:00Z",
		// * Search Console's Google client.
		"GOOGLE_CLIENT_ID":     "id.apps.googleusercontent.com",
		"GOOGLE_CLIENT_SECRET": "secret",
	} {
		t.Run(key, func(t *testing.T) {
			communityEnv(t)
			t.Setenv(key, value)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "paid self-hosted edition") {
				t.Errorf("Load() = %v, want an error naming %s and the paid self-hosted edition", err, key)
			}
		})
	}
	communityEnv(t)
	t.Setenv("LIGHTHOUSE_RUNNER_URL", "http://runner:8080")
	t.Setenv("GA4_GOOGLE_CLIENT_ID", "ga4.apps.googleusercontent.com")
	t.Setenv("GA4_GOOGLE_CLIENT_SECRET", "ga4-secret")
	if _, err := Load(); err != nil {
		t.Errorf("Load() with the browser runner's address and the GA4 import's client = %v, want both accepted", err)
	}
}

// TestCommunityFreeRefusalNamesEmailAndSearch: the refusal tells the operator which features the free edition lacks,
// email and Search Console and Bing among them, so a person who set EMAIL_PROVIDER learns why it stopped the boot.
func TestCommunityFreeRefusalNamesEmailAndSearch(t *testing.T) {
	communityEnv(t)
	t.Setenv("EMAIL_PROVIDER", "smtp")
	t.Setenv("RESEND_API_KEY", "re_key")
	_, err := Load()
	if err == nil {
		t.Fatal("Load() accepted EMAIL_PROVIDER and RESEND_API_KEY in the free edition")
	}
	const want = "FATAL: EMAIL_PROVIDER, RESEND_API_KEY configure features of the paid self-hosted edition (email, the " +
		"AI analyst, uptime and page speed monitoring, the CDN, Search Console and Bing, growth and scheduled reports), " +
		"which this free edition does not have; remove them"
	if err.Error() != want {
		t.Errorf("Load() = %q\nwant      %q", err, want)
	}
}
