package ingestnorm

import (
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/idna"

	"github.com/ciphera/pulse-backend/internal/textclean"
)

// The import rules: how a value an uploaded file carries is stored, on top of the native helpers
// (design §3.12b M2-l(6)). Each takes a value textclean.Clean has already cleaned. A value that
// cannot be read as its dimension becomes Unknown — or, for a path, is refused — and is never guessed.

// ImportPath is the page path an uploaded page-like value (a page, an entry or an exit page) is stored
// under, or ok == false when it is not a site-relative path (the row is dropped as invalid_path).
//
// The query and the fragment are dropped (split where the raw value delimits them, as url.Parse does
// for native ingest), the path is percent-decoded ONCE, and the decoded path must start with "/", not
// "//", and contain no "\" and no ".." segment — so no value can name another host, a scheme, or a
// place outside the site. Decoding can surface a control character, so the decoded path is cleaned
// again. Then native's trailing-slash rule.
func ImportPath(value string) (path string, ok bool) {
	raw := value
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return "", false
	}
	p := textclean.Clean(decoded)
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.Contains(p, `\`) {
		return "", false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", false
		}
	}
	return TrimTrailingSlash(p), true
}

// ImportReferrer is the referrer an uploaded acquisition row is stored under, in Pulse's convention:
//   - no referrer, or the source's "(not set)", is Direct. An aggregate source cannot tell Direct from
//     Shared Link — native splits them by the landing page, and a per-day row has none — so every
//     no-referrer upload row is Direct: a named, disclosed collapse (design §3.12b M2-l);
//   - Pulse's own two labels are kept, in Pulse's spelling;
//   - a hostname, or a URL, is its host in the hostname convention (ImportReferrerHost), and the
//     site's own host is Direct, as native discards a self-referral;
//   - a URL whose host is not one is Unknown (see below);
//   - anything else is a label, spelled the way native spells a utm_source token (FormatReferrer):
//     "linkedin" is LinkedIn, and a label no table knows keeps its own letters, first one capitalised.
//
// 🔴 A URL IS NEVER A LABEL. A value with a scheme ("…://"), or a host followed by a path, a query or
// a fragment, is a place, not a name: it is its host, or — when what it names is not a hostname (an
// underscore, credentials in it, a malformed IP literal) — Unknown, never guessed. Handed to
// FormatReferrer instead, it was stored WHOLE: scheme, path, query and any user:password in it
// (PULSE-107 red team: "http://[::1]/path" was stored as "Http://[::1]/path").
//
// A source's own labels ("Google", "Direct / None") are mapped to this convention by its vocabulary
// (internal/dataimport/vocab) before this runs.
func ImportReferrer(value, siteDomain string) string {
	switch {
	case value == "" || IsNotSet(value), strings.EqualFold(value, Direct):
		return Direct
	case strings.EqualFold(value, SharedLink):
		return SharedLink
	}
	scheme := strings.Contains(value, "://")
	if scheme || strings.Contains(value, ".") || strings.HasPrefix(value, "[") {
		if host, ok := ImportReferrerHost(value); ok {
			if IsOwnHost(host, siteDomain) {
				return Direct
			}
			return host
		}
		if scheme || strings.ContainsAny(value, "/?#") {
			return Unknown
		}
	}
	return FormatReferrer(value)
}

// maxHostLen is the longest hostname DNS allows.
const maxHostLen = 253

// ImportReferrerHost is a referrer hostname in the hostname convention the majority of native rows
// carry: lower case, "www." and any port stripped, IDNA-normalised to its ASCII (punycode) form — the
// form a site's own domain is stored in — and every label valid (letters, digits and hyphens, 1–63
// characters, no hyphen at either end). A URL is reduced to its host (an android-app:// package to its
// web domain, as native does); a value with a path is reduced to what precedes it. An IPv6 literal is
// its canonical form in the brackets a URL writes it in ("[2001:db8::1]"), the brackets native's
// stored host keeps too; an IPv6 address with a zone is not a host. ok == false when what remains is
// not a hostname. A host it returns is returned unchanged when passed back in.
func ImportReferrerHost(value string) (string, bool) {
	host := value
	if strings.Contains(value, "://") {
		u, err := url.Parse(value)
		if err != nil || u.Host == "" || u.User != nil {
			return "", false
		}
		host = u.Host
		if strings.EqualFold(u.Scheme, "android-app") {
			host = AndroidAppPackageToDomain(strings.ToLower(host))
		}
	} else if i := strings.IndexAny(host, "/?#"); i >= 0 {
		host = host[:i]
	}
	host, ok := stripPort(strings.ToLower(host))
	if !ok {
		return "", false
	}
	if strings.HasPrefix(host, "[") {
		return ipv6Host(host)
	}
	host = strings.TrimSuffix(host, ".")
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", false
	}
	ascii = strings.TrimPrefix(ascii, "www.")
	if !validHostname(ascii) {
		return "", false
	}
	return ascii, true
}

// stripPort cuts a port (digits, at most 65535) or a bare trailing ":" off a host. A bracketed IPv6
// literal keeps its brackets, and only what follows the "]" can be a port: every ":" inside them is
// the address's own (the last one is not a port separator, which is how "[::1]" used to be refused
// and then stored whole). ok == false for a port that is not one, or an unclosed bracket.
func stripPort(host string) (string, bool) {
	validPort := func(p string) bool {
		_, err := strconv.ParseUint(p, 10, 16)
		return p == "" || err == nil
	}
	if strings.HasPrefix(host, "[") {
		end := strings.IndexByte(host, ']')
		if end < 0 {
			return "", false
		}
		if rest := host[end+1:]; rest != "" && (rest[0] != ':' || !validPort(rest[1:])) {
			return "", false
		}
		return host[:end+1], true
	}
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		if !validPort(host[i+1:]) {
			return "", false
		}
		host = host[:i]
	}
	return host, true
}

// ipv6Host is a bracketed IPv6 literal in its canonical text (RFC 5952: lower case, zeros
// compressed), still bracketed. An IPv4 address in brackets, or one with a zone (an interface name,
// free text), is not a host.
func ipv6Host(bracketed string) (string, bool) {
	addr, err := netip.ParseAddr(bracketed[1 : len(bracketed)-1])
	if err != nil || !addr.Is6() || addr.Zone() != "" {
		return "", false
	}
	return "[" + addr.String() + "]", true
}

// validHostname: at most 253 characters of labels, each 1–63 letters, digits or hyphens, with no
// hyphen at either end.
func validHostname(h string) bool {
	if h == "" || len(h) > maxHostLen {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// IsNotSet reports a source's own "no value" marker: empty, or GA's and Plausible's "(not set)". It
// folds into the dimension's Unknown (design §3.4), never stored verbatim.
func IsNotSet(value string) bool {
	return value == "" || strings.EqualFold(value, "(not set)")
}

// ImportCountry is an uploaded country: an ISO 3166-1 alpha-2 code Pulse knows, upper case
// (CountryCode) — anything else is Unknown.
func ImportCountry(value string) string {
	code := CountryCode(strings.TrimSpace(value))
	if !IsCountryCode(code) {
		return Unknown
	}
	return code
}

var screenPattern = regexp.MustCompile(`^(\d{2,5})x(\d{2,5})$`)

// ImportScreenResolution is an uploaded screen size: "WxH" of two to five digits each, both above
// zero, re-spelled by ScreenResolution (so "01920x1080" is "1920x1080") — anything else is Unknown.
func ImportScreenResolution(value string) string {
	m := screenPattern.FindStringSubmatch(value)
	if m == nil {
		return Unknown
	}
	w, _ := strconv.Atoi(m[1])
	h, _ := strconv.Atoi(m[2])
	if w <= 0 || h <= 0 {
		return Unknown
	}
	return ScreenResolution(w, h)
}

var (
	languagePattern = regexp.MustCompile(`^[A-Za-z]{2,3}$`)
	subtagPattern   = regexp.MustCompile(`^[A-Za-z0-9]{1,8}$`)
)

// ImportLanguage is an uploaded language tag: "ll" or "ll-RR" — the language lower case, a two-letter
// region upper case — with "_" read as "-" and a longer BCP 47 tag kept in the same case convention
// (a four-letter script title case: "zh-Hant-TW"); cut to native's 20 bytes (TruncateLanguage).
// Anything that is not a language tag is Unknown.
func ImportLanguage(value string) string {
	parts := strings.Split(strings.ReplaceAll(strings.TrimSpace(value), "_", "-"), "-")
	if !languagePattern.MatchString(parts[0]) {
		return Unknown
	}
	parts[0] = strings.ToLower(parts[0])
	for i := 1; i < len(parts); i++ {
		p := parts[i]
		if !subtagPattern.MatchString(p) {
			return Unknown
		}
		switch {
		case len(p) == 2 && isLetters(p):
			parts[i] = strings.ToUpper(p)
		case len(p) == 4 && isLetters(p):
			parts[i] = strings.ToUpper(p[:1]) + strings.ToLower(p[1:])
		default:
			parts[i] = strings.ToLower(p)
		}
	}
	return TruncateLanguage(strings.Join(parts, "-"))
}

func isLetters(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i] | 0x20
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}
