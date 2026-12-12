package api

import "testing"

// TestFormatReferrerHostnameForms pins the F7 formatter half: a utm_source that is
// a HOSTNAME of a known platform must map to that platform's label, and an unknown
// hostname must pass through lowercased rather than being invented into a new
// spelling.
//
// The measured damage: utm_source=chatgpt.com hit the default capitalise branch
// and was stored as `Chatgpt.com` — a spelling that matches neither the channel
// classifier's IN ('ChatGPT', …) list nor its lowercase LIKE '%chatgpt.%' rules,
// so 67% of ChatGPT traffic filed as "Referral" and the AI channel row fell under
// the n>=5 floor and vanished from the shared dashboard.
//
// MUTATION CHECK: revert formatReferrer's hostname handling to the bare
// capitalise-first-letter default and the chatgpt.com / example.com cases fail.
func TestFormatReferrerHostnameForms(t *testing.T) {
	cases := map[string]string{
		// bare tokens keep their existing pretty labels
		"linkedin": "LinkedIn",
		"chatgpt":  "ChatGPT",
		"openai":   "ChatGPT",
		"you.com":  "You.com", // full-string match wins before hostname splitting
		// hostname forms of known platforms resolve to the same label as the token
		"chatgpt.com":    "ChatGPT",
		"ChatGPT.com":    "ChatGPT",
		"Chatgpt.com":    "ChatGPT",
		"perplexity.ai":  "Perplexity",
		"linkedin.com":   "LinkedIn",
		"www.reddit.com": "Reddit",
		// unknown hostnames pass through lowercased — never a new invented spelling
		"example.com":      "example.com",
		"Example.com":      "example.com",
		"news.example.org": "news.example.org",
		// utm_source is ATTACKER-CONTROLLED: the platform-label mapping engages
		// only for an exact name.tld host (after www.), never for a prefix — or
		// `?utm_source=google.evil.example` would store the clean "Google" label
		// and classify as Organic Search, indistinguishable from real traffic.
		"google.evil.example":   "google.evil.example",
		"chatgpt.com.evil.com":  "chatgpt.com.evil.com",
		"www.google.evil.co":    "google.evil.co",
		"linkedin.attacker.net": "linkedin.attacker.net",
		// non-hostname tokens keep the capitalise default
		"newsletter": "Newsletter",
		// PUL-24: sources measured as utm_source on production
		"judgeme":       "Judge.me",
		"judge.me":      "Judge.me",
		"zalo":          "Zalo",
		"Zalo":          "Zalo",
		"zalo.me":       "Zalo",
		"shopify_email": "Shopify Email",
		"Shopify_email": "Shopify Email",
	}
	for in, want := range cases {
		if got := formatReferrer(in); got != want {
			t.Errorf("formatReferrer(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestAndroidAppReferrerHost pins the ingest normalisation for Android app
// referrers: android-app://com.linkedin.android arrives with a reverse-DNS
// package as its host, which used to be stored verbatim — LinkedIn traffic
// split across `linkedin.com`, `LinkedIn` and `com.linkedin.android`, and the
// third spelling matched no channel rule and was floored separately (46%
// understatement measured).
func TestAndroidAppReferrerHost(t *testing.T) {
	cases := map[string]string{
		"com.linkedin.android":  "linkedin.com",
		"com.google.android.gm": "google.com",
		"com.twitter.android":   "twitter.com",
		"org.mozilla.firefox":   "mozilla.org",
		// Non-vanity packages where the generic reversal would mint a wrong but
		// real-looking domain ("android.com") — resolved via the known-package map.
		"com.android.chrome":                      "google.com",
		"com.android.vending":                     "play.google.com",
		"com.google.android.googlequicksearchbox": "google.com",
		"com.google.android.youtube":              "youtube.com",
		"linkedin":                                "linkedin", // not reverse-DNS: pass through
		"":                                        "",
	}
	for in, want := range cases {
		if got := androidAppPackageToDomain(in); got != want {
			t.Errorf("androidAppPackageToDomain(%q) = %q, want %q", in, got, want)
		}
	}
}
