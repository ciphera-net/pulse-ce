// Package ingestnorm is the ONE definition of how a stored analytics value is spelled: a page path,
// a referrer, a country, a screen size, a language, a device type, a browser, an operating system.
// Native ingest (internal/api's CreateEventHandler) and the analytics-import upload pipeline
// (internal/dataimport/upload) both call it, so a page, a referrer or a country that arrives by the
// tracker and the same one that arrives in a customer's exported file land in the same row (PULSE-107;
// design an internal note §3.12b M2-l(6)).
//
// 🔴 THE NATIVE HELPERS ARE EXTRACTED, NOT REWRITTEN: each returns byte for byte what the inline code
// in events.go stored before the extraction, quirks included (a referrer's port is kept, a language
// is cut at 20 BYTES). Changing one changes every future native event; the events tests and M4's
// public-contract goldens are what hold that. One deliberate change since (PUL-24, 13-10-2026): a
// referrer host is stored lower case without a trailing dot, and NativeReferrer decides when a
// browser-reported referrer names no referring site at all. The Import* functions are the stricter rules an
// uploaded value meets on top of them — an import never sees the raw request native parses, only a
// label another tool already wrote, so it validates what native can assume.
package ingestnorm

import (
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	"github.com/ciphera/pulse-backend/internal/pagerules"
)

// Unknown is the value every dimension reads when it was not resolved: native stores NULL and the
// read paths COALESCE it to this, so an imported unresolved value is stored as exactly this string.
const Unknown = "Unknown"

// The two referrer labels native ingest gives a visit with no referrer.
const (
	// Direct is a visit with no referrer that landed on the site's root.
	Direct = "Direct"
	// SharedLink is a visit with no referrer that landed anywhere else: a link pasted in a chat or
	// an email, which sends none.
	SharedLink = "Shared Link"
)

// StripHTML removes '<' and '>' from a stored string (F-12): React escapes on render, and this keeps
// the database clean of raw HTML besides.
func StripHTML(s string) string {
	return strings.NewReplacer("<", "", ">", "").Replace(s)
}

// URLPath is the page path native ingest stores for a tracked URL: the decoded path, "/" when there
// is none (or the URL did not parse, u == nil), with trailing slashes trimmed except the root's.
func URLPath(u *url.URL) string {
	if u == nil || u.Path == "" {
		return "/"
	}
	return TrimTrailingSlash(u.Path)
}

// TrimTrailingSlash trims every trailing slash from a path longer than "/" ("/about/" and
// "/about//" are "/about"). The root keeps its one.
func TrimTrailingSlash(p string) string {
	if len(p) > 1 && strings.HasSuffix(p, "/") {
		return strings.TrimRight(p, "/")
	}
	return p
}

// ReferrerHost is the referrer native ingest stores for a referrer URL with a host: the host lower
// case, with "www." and a trailing dot stripped and any port kept, and, for an android-app://
// referrer, the app package's web domain (AndroidAppPackageToDomain).
//
// PUL-24 (13-10-2026): lower case and the trailing dot are new. A fully qualified "kknow.cc." and a
// sender's "News.Example.com" used to be stored as typed, so one site split into rows the card had
// to re-merge (measured: kknow.cc., beyii.com., rutor.info., thirsthub.fans., 02.avsee.is.).
// Browsers already send hosts lower case; this fixes the senders that don't.
func ReferrerHost(u *url.URL) string {
	r := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	// * android-app://com.linkedin.android carries a reverse-DNS package as its host; store the
	// * platform's web domain so app traffic lands in the same referrer row as web traffic (F7).
	if u.Scheme == "android-app" {
		r = AndroidAppPackageToDomain(r)
	}
	return trimHostDot(r)
}

// trimHostDot drops a fully qualified host's trailing dot, before any port: "kknow.cc." and
// "kknow.cc.:8443" are kknow.cc and kknow.cc:8443. A bracketed IPv6 literal is left alone.
func trimHostDot(h string) string {
	if strings.HasPrefix(h, "[") {
		return h
	}
	if i := strings.LastIndexByte(h, ':'); i >= 0 {
		return strings.TrimSuffix(h[:i], ".") + h[i:]
	}
	return strings.TrimSuffix(h, ".")
}

// browserPageSchemes are the schemes of a browser's own pages and of non-network URLs, which name no
// referring site in their opaque form ("about:blank").
var browserPageSchemes = map[string]bool{
	"about": true, "chrome": true, "edge": true, "opera": true, "brave": true, "vivaldi": true,
	"file": true, "data": true, "blob": true, "javascript": true,
}

// localHostSuffixes are names that only resolve on a local machine or network.
var localHostSuffixes = []string{".localhost", ".local", ".lan", ".internal", ".home.arpa"}

// IsLocalReferrerHost reports whether a referrer host (any port aside) is a local machine rather
// than a website someone could have come from: a loopback, private, link-local or unspecified IP; a
// single-label name (localhost, a machine on a LAN such as "gladys"); or a name under a local-only
// suffix (.localhost, .local, .lan, .internal, .home.arpa). Measured before PUL-24: localhost on ten
// ports and a LAN machine on :8000 stored as referrers on production dashboards.
func IsLocalReferrerHost(host string) bool {
	h, ok := stripPort(strings.ToLower(strings.TrimSpace(host)))
	if !ok || h == "" {
		return false
	}
	h = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(h, "["), "]"), ".")
	if a, err := netip.ParseAddr(h); err == nil {
		return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsUnspecified()
	}
	if !strings.Contains(h, ".") {
		return true
	}
	for _, s := range localHostSuffixes {
		if strings.HasSuffix(h, s) {
			return true
		}
	}
	return false
}

// NativeReferrer is the referrer native ingest stores for a browser-reported one (document.referrer,
// already cleared upstream when it is the site itself), and ok == false when it names no referring
// site, so the visit takes the no-referrer label (Direct on "/", Shared Link elsewhere) exactly as a
// visit with none would (PUL-24, 13-10-2026):
//
//   - a scheme other than http, https and android-app is a browser's or an extension's own page:
//     measured, about://newtab, stored as a referrer called "newtab";
//   - a local host (IsLocalReferrerHost): localhost:3000, a LAN machine, a private IP;
//   - a value with no scheme ("Erome.com/", which a client sent bare) is read as the host it names,
//     in the import convention (ImportReferrerHost: lower case, no www., port or trailing dot), and
//     is no referrer when that host is local or the site's own;
//   - anything else is stored as before, untouched.
func NativeReferrer(raw, siteDomain string) (string, bool) {
	u, err := url.Parse(raw)
	// An opaque browser page ("about:blank", "data:…") has a scheme and no host. Only these schemes:
	// Go also parses a bare "kkk.com:8080" as scheme "kkk.com", which must still reach the host path.
	if err == nil && u.Host == "" && u.Opaque != "" && browserPageSchemes[strings.ToLower(u.Scheme)] {
		return "", false
	}
	if err == nil && u.Host != "" {
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "android-app":
		default:
			return "", false
		}
		if IsLocalReferrerHost(u.Host) {
			return "", false
		}
		return ReferrerHost(u), true
	}
	if host, ok := ImportReferrerHost(raw); ok {
		if IsLocalReferrerHost(host) || IsOwnHost(host, siteDomain) {
			return "", false
		}
		return host, true
	}
	return raw, true
}

// IsOwnHost reports whether a referrer host is the site's own domain, "www." aside, compared without
// case: a self-referral, which native ingest discards (the visit then gets a no-referrer label).
func IsOwnHost(host, siteDomain string) bool {
	return strings.TrimPrefix(strings.ToLower(host), "www.") == strings.TrimPrefix(strings.ToLower(siteDomain), "www.")
}

// NoReferrerLabel is the referrer native ingest gives a visit with none, by the path it landed on:
// Direct on the root, Shared Link anywhere else.
func NoReferrerLabel(path string) string {
	if path == "/" {
		return Direct
	}
	return SharedLink
}

// CountryCode is the case a stored country code has: ISO 3166-1 alpha-2, upper case.
func CountryCode(code string) string {
	return strings.ToUpper(code)
}

// ScreenResolution is a stored screen size: width "x" height in CSS pixels.
func ScreenResolution(width, height int) string {
	return fmt.Sprintf("%dx%d", width, height)
}

// maxLanguageLen is the most bytes of a language native ingest stores.
const maxLanguageLen = 20

// TruncateLanguage cuts a language tag to the 20 BYTES native ingest stores (a valid tag is ASCII,
// so a byte is a character).
func TruncateLanguage(lang string) string {
	if len(lang) > maxLanguageLen {
		return lang[:maxLanguageLen]
	}
	return lang
}

// ApplyPageRules runs a site's page rules on a stored path in native ingest's order: the first
// manual rule that matches wins (exclude, keep the path verbatim, or group under its label); with
// none, shape auto-grouping of dynamic segments (UUIDs, numeric ids, tokens) when the site has it
// on; then, also only when auto-grouping is on, learned-parent grouping (PULSE-128, design §3.1) —
// a parent the path-cardinality job has learned holds mostly opaque ids gets its child replaced
// with :id too. It returns the path to store, the raw path a grouping replaced (nil when none did,
// and always nil for a learned-parent grouping — see pagerules.ApplyRules), and whether a rule
// excludes the path.
//
// The decision itself lives in pagerules.ApplyRules: that package also holds Reprocessor, which
// cannot import this one without a cycle, so keeping the shared logic there is what lets live
// ingest and the reprocessor apply page rules identically rather than two hand-kept copies
// drifting apart.
func ApplyPageRules(rules []pagerules.Rule, autoGroup bool, learned []pagerules.LearnedDynamicParent, path string) (stored string, raw *string, excluded bool) {
	return pagerules.ApplyRules(rules, autoGroup, learned, path)
}

// FilterAllowedQueryParams is the query-param allowlist native ingest applies before a page path
// is stored: every parameter not explicitly named in the site's allowed_query_params list is
// dropped. UTM parameters are never expected here — native ingest extracts them into their own
// utm_* columns before this runs and never carries them in the stored path.
func FilterAllowedQueryParams(values url.Values, allowed []string) url.Values {
	allowedSet := make(map[string]bool, len(allowed))
	for _, p := range allowed {
		allowedSet[p] = true
	}
	filtered := url.Values{}
	for key := range values {
		if allowedSet[key] {
			filtered[key] = values[key]
		}
	}
	return filtered
}

// CleanPath is the page path native ingest stores once the query-param allowlist has run: path
// unchanged when nothing in values survived the allowlist, or path + "?" + the filtered query
// string (url.Values.Encode sorts keys alphabetically, so the result is deterministic regardless
// of the order the original URL's params arrived in).
func CleanPath(path string, values url.Values, allowed []string) string {
	filtered := FilterAllowedQueryParams(values, allowed)
	if len(filtered) == 0 {
		return path
	}
	return path + "?" + filtered.Encode()
}
