package detect

// * The Pulse tags in a homepage's HTML (08-12-2026): the script check a look before an install reminder makes on the
// * page it has already read (internal/jobs/install_look_job.go). It sees only a tag that is in the HTML the server
// * sends; a tag a tag manager or a consent banner adds later is the test browser's to find (internal/installcheck).
// * Nothing here is a verdict: the caller compares what the tags name with the site.

import (
	"regexp"
	"strings"

	"golang.org/x/net/html"
)

// PulseTag is one Pulse script tag: a <script> whose src is the Pulse tracker on js.ciphera.net (its rolling file or
// a versioned copy).
type PulseTag struct {
	// Domain is the tag's data-domain as written, at most maxTagDomain bytes ("" with HasDomain false when the tag has
	// none: the tracker then takes the page's own host). A stranger's text: the caller cleans it before keeping it.
	Domain    string
	HasDomain bool
	// SiteKey is the tag's data-site-key when it has a key's shape (16 characters of 0-9a-f), else "".
	SiteKey string
}

const (
	// maxPulseTags bounds what one page can hand back, as the install check's browser read does (five tags).
	maxPulseTags = 5
	// maxTagDomain bounds a data-domain: a longer value is no hostname, and is cut to a length the caller rejects.
	maxTagDomain = 254
)

var (
	// pulseScriptSrc is the Pulse tracker's address: https or protocol-relative, the rolling file or a versioned copy,
	// with or without a query (the install check's runner reads tags by the same rule, runner/verify-page.mjs).
	pulseScriptSrc = regexp.MustCompile(`^(https:)?//js\.ciphera\.net/(v[0-9.]+/)?script\.js([?#]|$)`)
	siteKeyShape   = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// PulseTags reads the Pulse script tags of a page, in document order, at most maxPulseTags.
func PulseTags(page string) []PulseTag {
	var out []PulseTag
	z := html.NewTokenizer(strings.NewReader(page))
	for len(out) < maxPulseTags {
		tt := z.Next()
		if tt == html.ErrorToken {
			return out
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			continue
		}
		name, hasAttr := z.TagName()
		if string(name) != "script" || !hasAttr {
			continue
		}
		var src, domain, key string
		hasDomain := false
		for more := true; more; {
			var k, v []byte
			k, v, more = z.TagAttr()
			switch strings.ToLower(string(k)) {
			case "src":
				src = strings.ToLower(strings.TrimSpace(string(v)))
			case "data-domain":
				domain, hasDomain = string(v), true
			case "data-site-key":
				key = strings.TrimSpace(string(v))
			}
		}
		if !pulseScriptSrc.MatchString(src) {
			continue
		}
		if len(domain) > maxTagDomain {
			domain = domain[:maxTagDomain]
		}
		if !siteKeyShape.MatchString(key) {
			key = ""
		}
		out = append(out, PulseTag{Domain: domain, HasDomain: hasDomain, SiteKey: key})
	}
	return out
}

// isChallenge reports whether an answer is a bot challenge, by the one header that says so: Cloudflare's
// cf-mitigated: challenge, set on its managed and JavaScript challenges whatever their status.
func isChallenge(h interface{ Get(string) string }) bool {
	return strings.EqualFold(strings.TrimSpace(h.Get("Cf-Mitigated")), "challenge")
}
