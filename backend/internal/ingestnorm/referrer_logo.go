package ingestnorm

// referrerLogoDomains maps each platform label FormatReferrer stores to the one host whose favicon stands for it
// (the weekly summary email draws a source's logo from the dashboard's favicon route by host). One host per label,
// chosen, never derived from knownReferrerDomains: two hosts share several labels (Twitter is twitter.com and
// x.com, ChatGPT chatgpt.com and openai.com), and map order would pick a different one on every run.
// TestReferrerLogoDomainCoversEveryLabel pins that every stored label has one.
var referrerLogoDomains = map[string]string{
	"LinkedIn":       "linkedin.com",
	"YouTube":        "youtube.com",
	"GitHub":         "github.com",
	"Facebook":       "facebook.com",
	"Instagram":      "instagram.com",
	"Twitter":        "x.com",
	"TikTok":         "tiktok.com",
	"Pinterest":      "pinterest.com",
	"Reddit":         "reddit.com",
	"Snapchat":       "snapchat.com",
	"WhatsApp":       "whatsapp.com",
	"Telegram":       "telegram.org",
	"Threads":        "threads.net",
	"Medium":         "medium.com",
	"Quora":          "quora.com",
	"Stack Overflow": "stackoverflow.com",
	"Hacker News":    "news.ycombinator.com",
	"Product Hunt":   "producthunt.com",
	"Judge.me":       "judge.me",
	"Zalo":           "zalo.me",
	"Shopify Email":  "shopify.com",
	"Google":         "google.com",
	"Bing":           "bing.com",
	"Yahoo":          "yahoo.com",
	"DuckDuckGo":     "duckduckgo.com",
	"ChatGPT":        "chatgpt.com",
	"Perplexity":     "perplexity.ai",
	"Claude":         "claude.ai",
	"Gemini":         "gemini.google.com",
	"Copilot":        "copilot.microsoft.com",
	"Meta AI":        "meta.ai",
	"DeepSeek":       "deepseek.com",
	"Grok":           "grok.com",
	"You.com":        "you.com",
	"Phind":          "phind.com",
}

// ReferrerLogoDomain returns the host whose favicon stands for a stored platform label ("Google" → google.com),
// and false for anything that is not one of FormatReferrer's labels (a host, Direct, Shared Link, a campaign word).
func ReferrerLogoDomain(label string) (string, bool) {
	d, ok := referrerLogoDomains[label]
	return d, ok
}

// referrerDisplayNames holds the stored labels the dashboard prints differently: its Sources card has named Twitter
// "X" since the platform's rename (pulse-frontend lib/utils/icons.tsx, registry entry x, alias twitter). The stored
// label stays "Twitter", so rows written before and after any change remain one source.
var referrerDisplayNames = map[string]string{
	"Twitter": "X",
}

// ReferrerDisplayName returns the name the dashboard prints for a stored platform label, and the label itself for
// anything else.
func ReferrerDisplayName(label string) string {
	if name, ok := referrerDisplayNames[label]; ok {
		return name
	}
	return label
}

// ReferrerLabelForName returns the stored platform label behind one of those names ("X" → "Twitter"): a utm_source of
// x is stored as "X", which the dashboard reads as the platform too.
func ReferrerLabelForName(name string) (string, bool) {
	for label, n := range referrerDisplayNames {
		if n == name {
			return label, true
		}
	}
	return "", false
}
