// Package classify derives coarse, non-identifying categories from request data.
//
// THE POINT OF THIS PACKAGE IS WHAT IT DOES NOT KEEP. `events` has never carried a User-Agent and
// never will: migration 069 dropped the column with the comment "storing the raw UA string serves
// no analytical purpose and contradicts the privacy policy", and that comment is quoted verbatim
// in a published blog post as evidence of good faith. The header is read inside the ingest
// handler, passed to ClassifyUA, and discarded. What is stored is one of seven values.
//
// Measured, so the trade is stated rather than assumed: the raw UA's marginal contribution to
// identifiability is 201 -> 379 configuration classes, about +0.9 bits, on a tuple where 86.22% of
// accepted sessions are ALREADY unique within their own site-day and one field —
// screen_resolution — carries the fingerprint. The string buys almost nothing and costs a
// published commitment.
package classify

import "strings"

// UAClass is the seven-value taxonomy. THE ENUM IS PUBLIC AND FROZEN; the token lists that map
// into it are private and change monthly.
//
// Adding a token is a routine change. Adding a VALUE is a breaking change to every stored row and
// to any adopter's schema, which is why the vocabulary is fixed here and the evidence for it is
// recorded: over 305 distinct production UA strings across five months, and 33–83 new strings
// arriving per month, NO month produced a string that needed a value this enum does not have.
type UAClass string

const (
	// UAAbsent — no User-Agent header on the request at all.
	UAAbsent UAClass = "absent"
	// UADeclaredBot — a self-identifying automated agent. The only class permitted to act
	// pre-storage, because it is the only one where the client itself supplied the evidence.
	UADeclaredBot UAClass = "declared_bot"
	// UAHeadless — an automation-framework browser build.
	//
	// This is the single largest detection gain in the new signal set, and it needs no threshold:
	// the existing parser has NO headless concept, so `Chrome-Lighthouse` parses as `Chrome`. That
	// is why the renderer pair running daily across four customer sites has had no detector since
	// the viewport that used to catch it was correctly removed on 2026-08-08.
	UAHeadless UAClass = "headless"
	// UAHTTPClient — a non-browser HTTP library or CLI.
	UAHTTPClient UAClass = "http_client"
	// UAInApp — the embedded webview of a named host application.
	UAInApp UAClass = "inapp"
	// UABrowser — a conventional browser matching none of the above.
	UABrowser UAClass = "browser"
	// UAUnknown — non-empty and matches nothing, not even a browser token.
	//
	// ⚠️ Zero production strings reach this today, and that is NOT evidence of completeness.
	// `browser` is a catch-all keyed on mozilla/|applewebkit|gecko|opera|safari, so almost nothing
	// can get past it. Do not quote the zero as coverage.
	UAUnknown UAClass = "unknown"
)

// Valid reports whether c is one of the seven.
func (c UAClass) Valid() bool {
	switch c {
	case UAAbsent, UADeclaredBot, UAHeadless, UAHTTPClient, UAInApp, UABrowser, UAUnknown:
		return true
	}
	return false
}

// AllUAClasses is the enum, for tests and metric warming.
func AllUAClasses() []UAClass {
	return []UAClass{UAAbsent, UADeclaredBot, UAHeadless, UAHTTPClient, UAInApp, UABrowser, UAUnknown}
}

// headlessTokens identify an automation-framework build. Checked FIRST after the declared-bot
// list, because a headless Chrome is a browser string in every other respect.
var headlessTokens = []string{
	"headlesschrome", "headless_chrome", "chrome-lighthouse", "lighthouse",
	"puppeteer", "playwright", "phantomjs", "electron/", "selenium", "webdriver",
	"cypress", "splash", "prerender",
}

// declaredBotTokens are agents that identify themselves as automated.
//
// Two lists, and the split is the whole safety property. `boundaryTokens` are generic words that
// must match on a WORD BOUNDARY: `bot`, `crawler`, `spider`, `scanner`, `scraper`. Matched
// mid-word they take CUBOT phones, BOTIM, CamScanner and the YandexSearch app — brands deployed in
// exactly the Pakistani and diaspora audience that every realised false positive has come from,
// and the exposed population is 52.5% of everything Pulse accepts.
//
// `literalTokens` is what makes anchoring safe rather than merely safer. All 117 generic matches in
// five months are MID-word — AdsBot-Google (98), SEBot-WA (10), AhrefsSiteAudit (2), PromptingBot
// (1), YisouSpider (3) — so anchoring ALONE would drop 100% of them. Re-measured at row
// granularity: 306 rows across 12 distinct strings match a generic token mid-word but not on a
// boundary, and all 12 are declared crawlers. The literal list recovers every one.
var boundaryTokens = []string{"bot", "crawler", "spider", "scanner", "scraper"}

var literalTokens = []string{
	// * Search and social crawlers.
	"googlebot", "bingbot", "yandexbot", "baiduspider", "duckduckbot", "slurp", "exabot",
	"facebot", "facebookexternalhit", "twitterbot", "linkedinbot", "telegrambot", "applebot",
	"pinterestbot", "slackbot", "discordbot", "petalbot", "bytespider", "dotbot", "mj12bot",
	"ahrefsbot", "semrushbot", "megaindex", "rogerbot", "sistrix", "serpstat", "dataforseo",
	"seekport",
	// * The mid-word matches the boundary rule would otherwise drop. Measured, all 12.
	"adsbot", "sebot", "yisouspider", "ahrefssiteaudit", "promptingbot",
	"yandexrenderresourcesbot", "yadirectfetcher",
	// * Crawlers currently held by a VIEWPORT alone: Google-InspectionTool, GoogleOther and
	// * Mediapartners-Google (272 events) carry no other signal, so one viewport change on
	// * Google's side would drop all 272 straight into "human" — exactly what happened to
	// * Lighthouse on 2026-08-08.
	"google-inspectiontool", "googleother", "mediapartners-google",
	"meta-externalagent", "meta-externalads", "meta-webindexer",
	// * Model-training and AI fetchers.
	"gptbot", "oai-searchbot", "chatgpt-user", "claudebot", "anthropic-ai", "perplexitybot",
	"ccbot", "google-extended", "applebot-extended", "amazonbot", "cohere-ai", "diffbot",
	// * Monitoring and preview fetchers that declare themselves.
	"uptimerobot", "pingdom", "statuscake", "site24x7", "newrelicpinger",
}

// httpClientTokens are non-browser clients.
//
// ⚠️ DELIBERATELY SHORT, and `okhttp` is deliberately ABSENT. An okhttp-suffixed User-Agent is a
// real Android WebView. Measured lifetime yield of the whole HTTP-library block over 150 days:
// `curl` 2 events, everything else 0 — and the class reproduces it independently, one string, two
// rows, both curl, both on 2026-04-29. Two events of value against a live latent false positive on
// the customer's own audience.
//
// Non-JS clients also never reach the collector at all: the Origin/Referer gate rejects them, and
// those two curl events are what "porous but effective" looks like.
var httpClientTokens = []string{
	"curl/", "wget", "python-requests", "go-http-client", "java/", "libwww",
	"scrapy", "node-fetch", "apache-httpclient", "postmanruntime", "httpie",
}

// inAppTokens are the embedded webviews of named host applications.
//
// 🔑 THIS CLASS EXISTS TO PROTECT, NOT TO CONVICT. It is the costume of the audience every
// realised false positive has come from: Pakistani and diaspora Facebook/Instagram in-app
// shoppers, who are a paying customer's actual audience. Recognising them is what lets a rule say
// "not this population" rather than discovering it afterwards.
var inAppTokens = []string{
	"fban", "fbav", "fb_iab", "instagram", "line/", "micromessenger", "whatsapp",
	"snapchat", "pinterest/", "telegram", "twitter", "linkedinapp", "tiktok",
	"musical_ly", "barcelona", "gsa/", "duckduckgo/", "yandexsearch", "okhttp",
	"electron", "wv)",
}

// browserTokens is the catch-all. Anything with one of these is a conventional browser.
var browserTokens = []string{"mozilla/", "applewebkit", "gecko", "opera", "safari", "chrome", "firefox"}

// UA classifies a User-Agent header.
//
// PRECEDENCE IS TOTAL AND FIXED IN THE ORDER BELOW, and it was chosen by ARGUMENT rather than by
// measurement — measurement could not choose it. Over the 305 distinct production strings, ZERO
// satisfy more than one of the positive predicates, so precedence is unobservable on today's
// corpus. The argument: `declared_bot` first because it is the only class permitted to act
// pre-storage, so an agent that both declares itself AND runs headless lands in the class with the
// stronger evidential standing.
//
// In-app is checked BEFORE headless-adjacent browser tokens for the opposite reason: a webview
// carrying `electron` in a host app's string must not be read as an automation framework.
func UA(header string) UAClass {
	if strings.TrimSpace(header) == "" {
		return UAAbsent
	}
	ua := strings.ToLower(header)

	if hasAny(ua, literalTokens) || hasBoundaryToken(ua, boundaryTokens) {
		return UADeclaredBot
	}
	if hasAny(ua, inAppTokens) {
		return UAInApp
	}
	if hasAny(ua, headlessTokens) {
		return UAHeadless
	}
	if hasAny(ua, httpClientTokens) {
		return UAHTTPClient
	}
	if hasAny(ua, browserTokens) {
		return UABrowser
	}
	return UAUnknown
}

func hasAny(ua string, tokens []string) bool {
	for _, t := range tokens {
		if strings.Contains(ua, t) {
			return true
		}
	}
	return false
}

// hasBoundaryToken matches a generic token only when it is a whole word.
//
// "Word" here means: not preceded and not followed by an ASCII letter or digit. Punctuation,
// separators and the string edges all count as boundaries, so `Googlebot/2.1` matches on `bot`
// only via the literal list, `SomeBot;` matches, and `CUBOT` does not.
//
// The asymmetry is deliberate and it is the safety property: a missing literal downgrades a
// crawler to "goes to the findings queue", while a mid-word match DELETES a real device before the
// event exists, invisibly, with no string retained to diagnose it.
func hasBoundaryToken(ua string, tokens []string) bool {
	for _, t := range tokens {
		for i := 0; ; {
			j := strings.Index(ua[i:], t)
			if j < 0 {
				break
			}
			start := i + j
			end := start + len(t)
			if !isWordChar(byteAt(ua, start-1)) && !isWordChar(byteAt(ua, end)) {
				return true
			}
			i = start + 1
			if i >= len(ua) {
				break
			}
		}
	}
	return false
}

func byteAt(s string, i int) byte {
	if i < 0 || i >= len(s) {
		return 0
	}
	return s[i]
}

func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// GenericTokens returns the boundary-anchored token list, for the counter that measures how many
// events per day carry one MID-word and are therefore now accepted.
//
// That counter is the whole of this change's instrumentation, and it answers exactly one question:
// is anchoring quietly letting a new crawler through? A rise in mid-word matches while
// declared-crawler decisions stay flat is the detector for the failure that dropping the raw
// string makes otherwise undiagnosable.
func GenericTokens() []string { return append([]string(nil), boundaryTokens...) }

// MatchedToken returns the token that made a string a declared crawler, for the ledger.
//
// It exists so the record of WHY something was convicted survives the string it was convicted on.
// After the raw User-Agents are scrubbed, the token plus the derived class are the only inputs the
// zero-false-positive cross-tab can be recomputed from — for us, and for an auditor arriving after
// the retention window has closed.
//
// The empty string when nothing matched, which the caller records as-is: a conviction whose token
// is missing is a bug worth seeing rather than one worth papering over.
// MatchedHeadlessToken returns which automation-framework token classified a header as headless,
// or "" if none did.
//
// It exists because CLASSIFYING and CONVICTING are different acts with different costs. As a label,
// every token in headlessTokens is defensible. As an irreversible pre-storage conviction, one of
// them is not: `electron/` names a framework REAL PEOPLE browse inside, and while the precedence
// order already sends a named host app to UAInApp first, a bare `Electron/28.0` with no host token
// would still land here. Promoting a class to a conviction means re-auditing its members, so the
// caller can see the token and decline on that one.
func MatchedHeadlessToken(header string) string {
	ua := strings.ToLower(header)
	for _, t := range headlessTokens {
		if strings.Contains(ua, t) {
			return t
		}
	}
	return ""
}

func MatchedToken(header string) string {
	ua := strings.ToLower(header)
	for _, t := range literalTokens {
		if strings.Contains(ua, t) {
			return t
		}
	}
	for _, t := range boundaryTokens {
		if hasBoundaryToken(ua, []string{t}) {
			return t
		}
	}
	return ""
}
