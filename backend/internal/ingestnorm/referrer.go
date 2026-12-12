package ingestnorm

import (
	"strings"
)

// * Referrer labels, moved here from internal/api/utils.go (PULSE-107) unchanged, so native ingest's
// * utm_source fallback and an uploaded file's referrer labels name a platform the same way.

// knownReferrerLabel maps a lowercase source token to its display label.
// Shared by the bare-token and hostname paths of formatReferrer.
func knownReferrerLabel(lower string) (string, bool) {
	switch lower {
	case "linkedin":
		return "LinkedIn", true
	case "youtube":
		return "YouTube", true
	case "github":
		return "GitHub", true
	case "facebook":
		return "Facebook", true
	case "instagram":
		return "Instagram", true
	case "twitter":
		return "Twitter", true
	case "tiktok":
		return "TikTok", true
	case "pinterest":
		return "Pinterest", true
	case "reddit":
		return "Reddit", true
	case "snapchat":
		return "Snapchat", true
	case "whatsapp":
		return "WhatsApp", true
	case "telegram":
		return "Telegram", true
	case "threads":
		return "Threads", true
	case "medium":
		return "Medium", true
	case "quora":
		return "Quora", true
	case "stackoverflow":
		return "Stack Overflow", true
	case "hackernews", "hacker news", "ycombinator":
		return "Hacker News", true
	case "producthunt", "product hunt":
		return "Product Hunt", true
	// PUL-24 (13-10-2026), measured as utm_source on production: a Shopify store's review app, a
	// messenger, and Shopify's own email campaigns.
	case "judgeme":
		return "Judge.me", true
	case "zalo":
		return "Zalo", true
	case "shopify_email", "shopify email", "shopifyemail":
		return "Shopify Email", true
	case "google":
		return "Google", true
	case "bing":
		return "Bing", true
	case "yahoo":
		return "Yahoo", true
	case "duckduckgo":
		return "DuckDuckGo", true
	// AI assistants and search tools
	case "chatgpt", "openai":
		return "ChatGPT", true
	case "perplexity":
		return "Perplexity", true
	case "claude", "anthropic":
		return "Claude", true
	case "gemini":
		return "Gemini", true
	case "copilot":
		return "Copilot", true
	case "meta_ai", "metaai":
		return "Meta AI", true
	case "deepseek":
		return "DeepSeek", true
	case "grok":
		return "Grok", true
	case "you", "you.com":
		return "You.com", true
	case "phind":
		return "Phind", true
	}
	return "", false
}

// knownReferrerDomains maps a platform's EXACT host (www. already stripped) to
// its display label. Exact hosts, never prefixes or first labels: utm_source is
// attacker-controlled, and a prefix rule would let `?utm_source=google.evil.example`
// store the clean "Google" label and classify as Organic Search,
// indistinguishable from real traffic.
var knownReferrerDomains = map[string]string{
	"linkedin.com":          "LinkedIn",
	"youtube.com":           "YouTube",
	"github.com":            "GitHub",
	"facebook.com":          "Facebook",
	"instagram.com":         "Instagram",
	"twitter.com":           "Twitter",
	"x.com":                 "Twitter",
	"tiktok.com":            "TikTok",
	"pinterest.com":         "Pinterest",
	"reddit.com":            "Reddit",
	"snapchat.com":          "Snapchat",
	"whatsapp.com":          "WhatsApp",
	"telegram.org":          "Telegram",
	"threads.net":           "Threads",
	"medium.com":            "Medium",
	"quora.com":             "Quora",
	"stackoverflow.com":     "Stack Overflow",
	"news.ycombinator.com":  "Hacker News",
	"producthunt.com":       "Product Hunt",
	"judge.me":              "Judge.me",
	"zalo.me":               "Zalo",
	"google.com":            "Google",
	"bing.com":              "Bing",
	"yahoo.com":             "Yahoo",
	"duckduckgo.com":        "DuckDuckGo",
	"chatgpt.com":           "ChatGPT",
	"openai.com":            "ChatGPT",
	"perplexity.ai":         "Perplexity",
	"claude.ai":             "Claude",
	"anthropic.com":         "Claude",
	"gemini.google.com":     "Gemini",
	"copilot.microsoft.com": "Copilot",
	"deepseek.com":          "DeepSeek",
	"grok.com":              "Grok",
	"you.com":               "You.com",
	"phind.com":             "Phind",
}

// * FormatReferrer normalizes a utm_source-style token to a display label.
// *
// * Hostname-shaped input gets two extra treatments (F7, 18-08-2026):
// *   1. The EXACT host (www. stripped) is tried against the known-platform
// *      domain table, so `chatgpt.com` resolves to the same "ChatGPT" as the
// *      bare token — before this it fell through to the capitalise default and
// *      was stored as `Chatgpt.com`, a spelling that matched neither the
// *      channel classifier's IN list nor its lowercase LIKE rules, filing 67%
// *      of ChatGPT traffic as "Referral". Exact hosts only — see
// *      knownReferrerDomains for why a prefix rule is forgeable.
// *   2. An UNKNOWN hostname passes through LOWERCASED. Capitalising it invented
// *      a new spelling that grouped with nothing — the document-referrer path
// *      stores lowercase hosts, and a utm_source naming the same host must land
// *      in the same row.
func FormatReferrer(source string) string {
	lower := strings.ToLower(source)

	// Full-string match first, so multi-label tokens like "you.com" keep their label.
	if label, ok := knownReferrerLabel(lower); ok {
		return label
	}

	if strings.Contains(lower, ".") {
		host := strings.TrimPrefix(lower, "www.")
		if label, ok := knownReferrerDomains[host]; ok {
			return label
		}
		return host
	}

	// * Default: Capitalize first letter
	if len(source) > 0 {
		return strings.ToUpper(source[:1]) + source[1:]
	}

	return source
}

// androidPackageDomains resolves packages whose second label is NOT the owning
// platform's domain — the generic reversal below would mint a real-looking but
// wrong domain for these (`com.android.chrome` → "android.com").
var androidPackageDomains = map[string]string{
	"com.android.chrome":                      "google.com",
	"com.android.vending":                     "play.google.com",
	"com.google.android.googlequicksearchbox": "google.com",
	"com.google.android.youtube":              "youtube.com",
}

// AndroidAppPackageToDomain converts an android-app:// referrer host — a
// reverse-DNS package name like `com.linkedin.android` — to the platform's web
// domain (`linkedin.com`), so app traffic lands in the same referrer row as web
// traffic instead of a third spelling that matches no channel rule and is
// counted as a row of its own (F7: LinkedIn measured 46% understated across its
// three spellings).
//
// Known non-vanity packages resolve through the map above; otherwise the
// transform is the generic reverse of the first two labels (`com.linkedin.*`
// → `linkedin.com`), which is how the package convention is defined. Input that
// is not reverse-DNS-shaped passes through unchanged.
func AndroidAppPackageToDomain(host string) string {
	if domain, ok := androidPackageDomains[strings.ToLower(host)]; ok {
		return domain
	}
	parts := strings.Split(host, ".")
	if len(parts) < 2 {
		return host
	}
	return parts[1] + "." + parts[0]
}
