package sitescan

import (
	"sort"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
)

// Categories a signature can carry, in the order the answer lists them.
const (
	CategoryAnalytics     = "analytics"
	CategorySessionReplay = "session-replay"
	CategoryTagManager    = "tag-manager"
	CategoryAdvertising   = "advertising"
	CategoryConsent       = "consent"
)

var categoryOrder = map[string]int{
	CategoryAnalytics: 0, CategorySessionReplay: 1, CategoryTagManager: 2, CategoryAdvertising: 3, CategoryConsent: 4,
}

// Result is the answer both tools read (design §3.3, §3.4). Every string in it is clean (Clean).
type Result struct {
	Host       string `json:"host"`
	FinalHost  string `json:"final_host,omitempty"`
	ScannedAt  string `json:"scanned_at"`
	HTTPStatus int    `json:"http_status"`
	// LoadError is a code, never a sentence: timeout, dns, refused, certificate, other. Empty when the
	// page loaded.
	LoadError string `json:"load_error,omitempty"`

	Cookies        []CookieOut `json:"cookies"`
	CookiesDropped int         `json:"cookies_dropped"`
	Detections     []Detection `json:"detections"`
	// OtherSites are the other sites (registrable domains, by the public suffix list) the page requested
	// files from that no signature names. A site one of the page's matched requests belongs to goes with
	// that tool: app.eu.usercentrics.eu is Usercentrics', matched on app.usercentrics.eu.
	OtherSites      []string `json:"other_sites"`
	RequestsSeen    int      `json:"requests_seen"`
	RequestsDropped int      `json:"requests_dropped"`
}

// CookieOut is one cookie as the scanner page shows it.
type CookieOut struct {
	Name   string `json:"name"`
	Domain string `json:"domain"`
	// ThirdParty: the cookie belongs to another site than the one scanned.
	ThirdParty bool `json:"third_party"`
	// Company and Category name who set it when a signature knows the cookie; empty otherwise.
	Company  string `json:"company,omitempty"`
	Category string `json:"category,omitempty"`
	// LifetimeSeconds is how long it lasts from the scan; -1 for a session cookie.
	LifetimeSeconds int64  `json:"lifetime_seconds"`
	Secure          bool   `json:"secure"`
	HTTPOnly        bool   `json:"http_only"`
	SameSite        string `json:"same_site,omitempty"`
}

// Detection is one tool or company found, with what proved it.
type Detection struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Company  string  `json:"company"`
	Category string  `json:"category"`
	Evidence []Proof `json:"evidence"`
}

// Proof is one observation behind a detection: a request (host and path), a cookie, or a global.
type Proof struct {
	Kind  string `json:"kind"` // request | cookie | global
	Value string `json:"value"`
}

// maxEvidencePerDetection keeps an answer readable: three observations prove a detection.
const maxEvidencePerDetection = 3

// Classify turns the runner's evidence for host into the answer (design §3.4). It decides nothing
// about a site's lawfulness: it says what loaded and who it belongs to.
func Classify(host string, ev *Evidence, scannedAt time.Time) Result {
	res := Result{
		Host:            host,
		ScannedAt:       scannedAt.UTC().Format(time.RFC3339),
		HTTPStatus:      ev.Page.Status,
		CookiesDropped:  ev.CookiesDropped,
		RequestsSeen:    len(ev.Requests),
		RequestsDropped: ev.RequestsDropped,
		Cookies:         []CookieOut{},
		Detections:      []Detection{},
		OtherSites:      []string{},
	}
	if ev.Page.FinalURL != nil {
		if fh := hostOf(*ev.Page.FinalURL); fh != "" && fh != host {
			res.FinalHost = fh
		}
	}
	if ev.Page.Error != nil && *ev.Page.Error != "" {
		res.LoadError = LoadErrorCode(*ev.Page.Error)
	}
	// "Own" is judged against the site the visit ended on: example.com that redirects to
	// www.example.org is example.org's page.
	site := siteOf(host)
	if res.FinalHost != "" {
		site = siteOf(res.FinalHost)
	}

	found := map[string]*Detection{}
	// strong counts the evidence that is not a weak marker, per entry (Signature.Weak).
	strong := map[string]int{}
	note := func(sig *Signature, kind, value string, weak bool) {
		d := found[sig.ID]
		if d == nil {
			d = &Detection{ID: sig.ID, Name: sig.Name, Company: sig.Company, Category: sig.Category}
			found[sig.ID] = d
		}
		if !weak {
			strong[sig.ID]++
		}
		if len(d.Evidence) >= maxEvidencePerDetection {
			return
		}
		for _, e := range d.Evidence {
			if e.Kind == kind && e.Value == value {
				return
			}
		}
		d.Evidence = append(d.Evidence, Proof{Kind: kind, Value: value})
	}

	known := map[string]bool{}
	for _, r := range ev.Requests {
		if r.Host == "" {
			continue
		}
		matched := false
		for i := range signatures {
			if signatures[i].matchesRequest(r.Host, r.Path) {
				note(&signatures[i], "request", r.Host+r.Path, false)
				matched = true
			}
		}
		if matched {
			known[siteOf(r.Host)] = true
		}
	}
	other := map[string]bool{}
	for _, r := range ev.Requests {
		if r.Host == "" {
			continue
		}
		if s := siteOf(r.Host); s != site && !known[s] {
			other[s] = true
		}
	}

	for _, c := range ev.Cookies {
		out := CookieOut{
			Name: c.Name, Domain: c.Domain, Secure: c.Secure, HTTPOnly: c.HTTPOnly, SameSite: c.SameSite,
			ThirdParty:      siteOf(strings.TrimPrefix(c.Domain, ".")) != site,
			LifetimeSeconds: lifetime(c.Expires, scannedAt),
		}
		for i := range signatures {
			if pattern, ok := signatures[i].matchesCookie(c.Name); ok {
				note(&signatures[i], "cookie", c.Name, signatures[i].isWeak(pattern))
				if out.Company == "" {
					out.Company, out.Category = signatures[i].Company, signatures[i].Category
				}
			}
		}
		res.Cookies = append(res.Cookies, out)
	}

	for name, present := range ev.Globals {
		if !present {
			continue
		}
		for i := range signatures {
			if signatures[i].matchesGlobal(name) {
				note(&signatures[i], "global", name, signatures[i].isWeak(name))
			}
		}
	}

	for id, d := range found {
		// * Found by shared markers alone, beside the tool that shares them: that tool it is.
		if sig := signatureByID(id); sig != nil && strong[id] == 0 && sig.YieldsTo != "" && found[sig.YieldsTo] != nil {
			continue
		}
		res.Detections = append(res.Detections, *d)
	}
	sort.Slice(res.Detections, func(i, j int) bool {
		a, b := res.Detections[i], res.Detections[j]
		if categoryOrder[a.Category] != categoryOrder[b.Category] {
			return categoryOrder[a.Category] < categoryOrder[b.Category]
		}
		return a.Name < b.Name
	})
	sort.SliceStable(res.Cookies, func(i, j int) bool {
		if res.Cookies[i].ThirdParty != res.Cookies[j].ThirdParty {
			return !res.Cookies[i].ThirdParty
		}
		return res.Cookies[i].Name < res.Cookies[j].Name
	})
	for s := range other {
		res.OtherSites = append(res.OtherSites, s)
	}
	sort.Strings(res.OtherSites)
	return res
}

func signatureByID(id string) *Signature {
	for i := range signatures {
		if signatures[i].ID == id {
			return &signatures[i]
		}
	}
	return nil
}

// LoadErrorCode reads Chrome's network error text (net::ERR_…) as a code the website words.
func LoadErrorCode(msg string) string {
	m := strings.ToUpper(msg)
	switch {
	case strings.Contains(m, "EXCEEDED") || strings.Contains(m, "TIMED_OUT") || strings.Contains(m, "TIMEOUT"):
		return "timeout"
	case strings.Contains(m, "NAME_NOT_RESOLVED") || strings.Contains(m, "NAME_RESOLUTION"):
		return "dns"
	case strings.Contains(m, "CERT") || strings.Contains(m, "SSL"):
		return "certificate"
	case strings.Contains(m, "REFUSED") || strings.Contains(m, "RESET") || strings.Contains(m, "UNREACHABLE") ||
		strings.Contains(m, "CLOSED") || strings.Contains(m, "BLOCKED"):
		return "refused"
	}
	return "other"
}

func lifetime(expires int64, at time.Time) int64 {
	if expires < 0 {
		return -1
	}
	d := expires - at.Unix()
	if d < 0 {
		return 0
	}
	return d
}

// siteOf is the registrable domain (eTLD+1): what decides whether a cookie or a request is the
// site's own. A host the public suffix list cannot place is its own site.
func siteOf(host string) string {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if s, err := publicsuffix.EffectiveTLDPlusOne(h); err == nil {
		return s
	}
	return h
}

func hostOf(rawURL string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(rawURL, "https://"), "http://")
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(s)
}
