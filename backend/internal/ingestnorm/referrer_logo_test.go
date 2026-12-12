package ingestnorm

import "testing"

// storedPlatformLabels is every label FormatReferrer can store for a platform: knownReferrerDomains' values, and the
// bare tokens knownReferrerLabel resolves (listed here, since a switch cannot be ranged over).
func storedPlatformLabels(t *testing.T) map[string]bool {
	t.Helper()
	labels := map[string]bool{}
	for _, l := range knownReferrerDomains {
		labels[l] = true
	}
	for _, token := range []string{
		"linkedin", "youtube", "github", "facebook", "instagram", "twitter", "tiktok", "pinterest", "reddit",
		"snapchat", "whatsapp", "telegram", "threads", "medium", "quora", "stackoverflow", "hackernews",
		"producthunt", "judgeme", "zalo", "shopify_email", "google", "bing", "yahoo", "duckduckgo", "chatgpt",
		"perplexity", "claude", "gemini", "copilot", "meta_ai", "deepseek", "grok", "you", "phind",
	} {
		l, ok := knownReferrerLabel(token)
		if !ok {
			t.Fatalf("token %q is no longer a label: update this list with knownReferrerLabel", token)
		}
		labels[l] = true
	}
	return labels
}

// TestReferrerLogoDomainCoversEveryLabel: every label FormatReferrer can store has the host its logo is drawn from,
// so a new platform added to the label tables without one fails here rather than reaching an email as the neutral
// glyph.
func TestReferrerLogoDomainCoversEveryLabel(t *testing.T) {
	labels := storedPlatformLabels(t)
	for l := range labels {
		d, ok := ReferrerLogoDomain(l)
		if !ok || d == "" {
			t.Errorf("label %q has no logo domain", l)
		}
	}
	for l := range referrerLogoDomains {
		if !labels[l] {
			t.Errorf("logo domain listed for %q, which FormatReferrer never stores", l)
		}
	}
	for _, notALabel := range []string{Direct, SharedLink, "news.ycombinator.com", "Newsletter", ""} {
		if _, ok := ReferrerLogoDomain(notALabel); ok {
			t.Errorf("%q is not a platform label", notALabel)
		}
	}
}

// TestStoredLabelsFormatToThemselves: the weekly summary names a stored row by passing it through FormatReferrer again
// (so a host reads as its platform), which must leave every stored platform label as it is, or its logo and its
// merge with the host it stands for are lost.
func TestStoredLabelsFormatToThemselves(t *testing.T) {
	for l := range storedPlatformLabels(t) {
		if got := FormatReferrer(l); got != l {
			t.Errorf("FormatReferrer(%q) = %q, want the label unchanged", l, got)
		}
	}
}

func TestReferrerDisplayName(t *testing.T) {
	labels := storedPlatformLabels(t)
	for l := range referrerDisplayNames {
		if !labels[l] {
			t.Errorf("display name listed for %q, which FormatReferrer never stores", l)
		}
	}
	for label, want := range map[string]string{
		"Twitter":        "X",
		"Google":         "Google",
		"Hacker News":    "Hacker News",
		Direct:           Direct,
		"duckduckgo.com": "duckduckgo.com",
		"Newsletter":     "Newsletter",
	} {
		if got := ReferrerDisplayName(label); got != want {
			t.Errorf("ReferrerDisplayName(%q) = %q, want %q", label, got, want)
		}
	}
}
