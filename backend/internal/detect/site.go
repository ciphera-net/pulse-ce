package detect

// * One look at a site's homepage, for somebody who has typed an address and has no account yet (the Pulse
// * sign-up page asks for the site first; an internal note, D2).
// * The same guarded fetch and the same platform rules as DetectFramework, plus what the site calls itself.
// * Nothing here decides who may ask or how often: that is the route's job (internal/api/site_lookup.go).

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/publicsuffix"
)

// Site is what the homepage told us.
type Site struct {
	// FinalHost is the host that answered, after any redirects.
	FinalHost string
	// Status is the HTTP status of the last answer. Any status means the address is alive.
	Status int
	// Name is what the site calls itself, or "" when the page does not say (or was not a 2xx text page).
	Name string
	// Framework is a platform id of this package's rules, or "".
	Framework string
	// Challenge is true when the answer was a bot challenge (cf-mitigated: challenge), whatever its status: the site
	// did not let the read in, which says nothing about whether it works.
	Challenge bool
	// PulseTags are the Pulse script tags in the page's HTML (pulse_tags.go), read from a 2xx text page only. A tag
	// that a script adds after the page loads is not in the HTML and so not here.
	PulseTags []PulseTag
}

// maxNameRunes bounds a site's name. A longer one is a sentence, not a name, and is dropped whole.
const maxNameRunes = 60

// LookupSite reads https://<host> through the SSRF-guarded client. An error means the site gave no HTTP
// answer (no such name, no connection, a refused address, a timeout, too many redirects). Any HTTP answer
// returns a Site; its name and platform are read from a 2xx text page only. host must be a bare hostname.
func LookupSite(ctx context.Context, host string) (*Site, error) {
	return lookupSiteWithClient(ctx, defaultClient, host)
}

func lookupSiteWithClient(ctx context.Context, client *http.Client, host string) (*Site, error) {
	h, err := normalizeDomain(host)
	if err != nil {
		return nil, err
	}
	return lookupURL(ctx, client, "https://"+h)
}

// lookupURL is the test seam (an httptest server has a port, which normalizeDomain rightly refuses).
func lookupURL(ctx context.Context, client *http.Client, target string) (*Site, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("User-Agent", "PulseBot/1.0 (+https://pulse.ciphera.net)")
	req.Header.Set("Accept", "text/html")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	defer resp.Body.Close()

	site := &Site{FinalHost: strings.ToLower(resp.Request.URL.Hostname()), Status: resp.StatusCode, Challenge: isChallenge(resp.Header)}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// * An error page or a bot wall: the address is alive, and what the page says is not the site's own.
		return site, nil
	}
	body, textLike, err := readTextBody(resp)
	if err != nil || !textLike {
		// * A body that broke off or is not a text page: still an answer, with nothing to read from it.
		return site, nil
	}
	if r := fingerprint(resp.Header, body); r != nil {
		site.Framework = r.Framework
	}
	site.Name = SiteName(body, site.FinalHost)
	site.PulseTags = PulseTags(body)
	return site, nil
}

// frameworkNames is how each platform id of this package's rules is written for a person.
// TestEveryFrameworkHasAName fails when a rule returns an id that is missing here.
var frameworkNames = map[string]string{
	"angular":     "Angular",
	"astro":       "Astro",
	"drupal":      "Drupal",
	"framer":      "Framer",
	"gatsby":      "Gatsby",
	"ghost":       "Ghost",
	"hugo":        "Hugo",
	"jekyll":      "Jekyll",
	"joomla":      "Joomla",
	"nextjs":      "Next.js",
	"nuxt":        "Nuxt",
	"remix":       "Remix",
	"shopify":     "Shopify",
	"squarespace": "Squarespace",
	"webflow":     "Webflow",
	"wix":         "Wix",
	"wordpress":   "WordPress",
}

// FrameworkName is the display name of a platform id, or "" for an id this package does not know.
func FrameworkName(id string) string { return frameworkNames[id] }

// FrameworkIDs is every platform id FrameworkName names, sorted. It exists so a caller that sends these names somewhere
// with rules of its own can prove every one of them fits: the setup link email (internal/api/setup_link_email.go)
// sends one to Iris, whose payload schema holds the name to a pattern and a length.
func FrameworkIDs() []string {
	ids := make([]string, 0, len(frameworkNames))
	for id := range frameworkNames {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// SiteName is what a homepage says the site is called: its og:site_name, else its application-name, else the
// part of its <title> that holds the domain's own word (the first part when none does). "" when the page names
// nothing usable. The result is plain text of at most maxNameRunes runes; it is still a stranger's text and is
// shown as text, never as markup.
func SiteName(page, host string) string {
	var ogSiteName, appName, title string
	z := html.NewTokenizer(strings.NewReader(page))
	inTitle := false
scan:
	for {
		switch z.Next() {
		case html.ErrorToken:
			break scan
		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			switch tok.Data {
			case "meta":
				var key, content string
				for _, a := range tok.Attr {
					switch strings.ToLower(a.Key) {
					case "property", "name":
						if key == "" {
							key = strings.ToLower(strings.TrimSpace(a.Val))
						}
					case "content":
						content = a.Val
					}
				}
				switch key {
				case "og:site_name":
					if ogSiteName == "" {
						ogSiteName = content
					}
				case "application-name":
					if appName == "" {
						appName = content
					}
				}
			case "title":
				// * Only the document's own title: an <svg><title> further down is a picture's caption.
				inTitle = title == ""
			case "body":
				// * Names live in the head. Past it, only a title that was still open matters, and none is.
				break scan
			}
		case html.TextToken:
			if inTitle {
				title += string(z.Text())
				if len(title) > 600 {
					inTitle = false
				}
			}
		case html.EndTagToken:
			if name, _ := z.TagName(); string(name) == "title" {
				inTitle = false
			}
		}
	}

	for _, candidate := range []string{ogSiteName, appName} {
		if name := cleanName(candidate); name != "" {
			return name
		}
	}
	return nameFromTitle(title, host)
}

// titleSeparators split "Page | Site" and its cousins. Each is matched with a space on both sides, so a
// hyphenated or colon-holding name ("Coca-Cola", "Re:Work") stays whole.
var titleSeparators = []string{" | ", " - ", " – ", " — ", " · ", " • ", " : ", " :: ", " » "}

func nameFromTitle(title, host string) string {
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		return ""
	}
	parts := []string{title}
	for _, sep := range titleSeparators {
		var next []string
		for _, p := range parts {
			next = append(next, strings.Split(p, sep)...)
		}
		parts = next
	}
	word := ownWord(host)
	if word != "" {
		for _, p := range parts {
			if strings.Contains(lettersAndDigits(p), word) {
				if name := cleanName(p); name != "" {
					return name
				}
			}
		}
	}
	return cleanName(parts[0])
}

// ownWord is the label a domain is known by: "ciphera" of www.ciphera.net, "example" of shop.example.co.uk.
// "" when the host has no registrable domain or the label is too short to recognise in a title.
func ownWord(host string) string {
	registrable, err := publicsuffix.EffectiveTLDPlusOne(strings.TrimSuffix(strings.ToLower(host), "."))
	if err != nil {
		return ""
	}
	label, _, _ := strings.Cut(registrable, ".")
	word := lettersAndDigits(label)
	if utf8.RuneCountInString(word) < 3 {
		return ""
	}
	return word
}

func lettersAndDigits(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// cleanName makes a stranger's text safe to hand on as a name: valid UTF-8, printable runes only, no
// characters that reorder or hide text, single spaces, and "" when nothing with a letter or digit is left or
// when it is longer than a name.
func cleanName(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			b.WriteRune(' ')
		case !unicode.IsPrint(r), isBidiOrInvisible(r):
			// dropped
		default:
			b.WriteRune(r)
		}
	}
	name := strings.Join(strings.Fields(b.String()), " ")
	if name == "" || utf8.RuneCountInString(name) > maxNameRunes || lettersAndDigits(name) == "" {
		return ""
	}
	return name
}

// isBidiOrInvisible reports the characters that can reorder or hide text in a line (the same set
// internal/sitescan keeps out of scan evidence).
func isBidiOrInvisible(r rune) bool {
	switch {
	case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069: // embeddings, overrides, isolates
		return true
	case r == 0x200B, r == 0x200C, r == 0x200D, r == 0x200E, r == 0x200F, r == 0x2060, r == 0xFEFF, r == 0x00AD, r == 0x061C:
		return true
	}
	return false
}
