// Package installlook decides what an install reminder may say about a site from what Pulse found when it last looked
// at it (08-12-2026; design an internal note).
//
// A job looks at a site a few hours before each install reminder of day 1, 14, 30 and 60 (internal/jobs,
// install_look_job.go): the homepage read through the guarded client, the Pulse tag in the HTML it got, and the install
// check's test browser. It keeps what it found as codes (Look, a row of site_install_looks). When the reminder is sent,
// Decide turns that row into a Finding: a state and the one fact its words need, which Iris says in the words of the
// copy round of 08-12-2026. Everything here is a pure function with a test.
//
// 🔴 NEVER A GUESS. No row, a row older than FreshFor, a row about another address, one failed read, an answer outside
// the lists below, a browser result that settles nothing: Decide returns nil, and the reminder says what it says today.
package installlook

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"code.dny.dev/ssrf"

	"github.com/ciphera/pulse-backend/internal/detect"
	"github.com/ciphera/pulse-backend/internal/installcheck"
	"github.com/ciphera/pulse-backend/internal/safehttp"
	"github.com/ciphera/pulse-backend/internal/sitescan"
)

// The outcome of a read of the homepage (site_install_looks.page).
const (
	// PageOpened: the address, or its www. twin, gave an HTTP answer.
	PageOpened = "opened"
	// PageNoSuchName: neither the address nor its www. twin exists (DNS "not found" for both).
	PageNoSuchName = "no_such_name"
	// PageNoAnswer: a name resolves to public addresses and nothing answered over https (refused, timed out, TLS).
	PageNoAnswer = "no_answer"
	// PageNotPublic: a name resolves to an address Pulse never reads (a private network). Nothing is said about it.
	PageNotPublic = "not_public"
	// PageUnclear: the read settled nothing (a resolver failure, too many redirects, a redirect Pulse refuses).
	PageUnclear = "unclear"
)

// The Pulse tag in the homepage's HTML (site_install_looks.page_tag).
const (
	TagNone  = "none"  // no Pulse tag in the HTML
	TagSite  = "site"  // a Pulse tag names the site (or names nothing, so the tracker takes the page's own host)
	TagOther = "other" // every Pulse tag names another address
)

// The outcome of the test browser's check (site_install_looks.browser).
const (
	BrowserWorks       = "works"        // the four steps passed: a test visit reached Pulse
	BrowserMissing     = "missing"      // the page opened and holds no Pulse tag
	BrowserOtherDomain = "other_domain" // the tag names another address (BrowserDomain)
	BrowserBlockedCSP  = "blocked_csp"  // the site's Content Security Policy refused the script
	BrowserNotOpened   = "not_opened"   // the browser got no answer from the page
	BrowserHTTPError   = "http_error"   // the page answered with an error status (BrowserStatus)
	BrowserUnclear     = "unclear"      // the page opened and the check settled nothing (a script blocked otherwise, no visit sent)
)

// The states a reminder may say (Iris's site_look.state, pulse.lifecycle_install_stalled.v1).
const (
	StateNoSuchName         = "no_such_name"
	StateNoAnswer           = "no_answer"
	StateErrorStatus        = "error_status"
	StateNotLetIn           = "not_let_in"
	StateRedirectsElsewhere = "redirects_elsewhere"
	StatePlatform           = "platform"
	StateScriptOtherDomain  = "script_other_domain"
	StateScriptBlockedCSP   = "script_blocked_csp"
	StateScriptWorks        = "script_works"
	StateScriptMissing      = "script_missing"
)

// States is every state, in the order of the design's table.
var States = []string{StateNoSuchName, StateNoAnswer, StateErrorStatus, StateNotLetIn, StateRedirectsElsewhere,
	StatePlatform, StateScriptOtherDomain, StateScriptBlockedCSP, StateScriptWorks, StateScriptMissing}

const (
	// FreshFor is how old the fact that decides a state may be when a reminder is sent. The job looks every three
	// hours while a reminder is near, so a send normally reads a look a little over three hours old at most.
	FreshFor = 6 * time.Hour
	// AgreeAfter is how far apart the first and the latest of a run of failed reads must be before a reminder says the
	// site did not open: one failed read is a moment (a restart, a network fault on either side), two hours apart are
	// a fact.
	AgreeAfter = 3 * time.Hour
	// RunGap ends a run of failed reads: two reads further apart than this are two separate moments, never one run.
	RunGap = 24 * time.Hour
	// futureSlack is how far ahead of now a stored instant may be (another pod's clock) and still count.
	futureSlack = time.Minute
)

// Look is one site's row of site_install_looks: what the latest look found, for the address Host.
type Look struct {
	SiteID string
	// Host is the site's address the looks were made for (sites.domain at the time).
	Host string

	// The read of the homepage.
	PageAt        time.Time
	Page          string
	PageStatus    int
	PageChallenge bool
	// FinalHost is where the read ended when that is not the address or its www. twin, lower case.
	FinalHost string
	// Platform is the fingerprint's platform id (internal/detect), or "".
	Platform string
	// PageTag, PageTagDomain and PageTagKey: the Pulse tag in the HTML (TagNone, TagSite, TagOther), the address it
	// names for TagOther (a cleaned hostname, or "" when it names no hostname), and whether a tag carries the site's key.
	PageTag       string
	PageTagDomain string
	PageTagKey    bool
	// FailingSince is the first read of the current run of failed reads of the same kind (NextFailingSince).
	FailingSince *time.Time

	// The test browser's check; BrowserAt nil when none was made for this address.
	BrowserAt     *time.Time
	Browser       string
	BrowserStatus int
	BrowserDomain string
}

// Finding is what a reminder may say: a state, the instant of the look that decided it, and the one fact its words need.
type Finding struct {
	State        string
	LookedAt     time.Time
	HTTPStatus   int    // error_status (and not_let_in, when the answer had one)
	FinalHost    string // redirects_elsewhere
	Platform     string // platform: the fingerprint's id
	PlatformName string // platform: how it is written (detect.FrameworkName)
	ScriptDomain string // script_other_domain
}

// Site is the site a reminder is about, as it is now.
type Site struct {
	Domain string // sites.domain
	Key    string // sites.site_key
}

// hostname is a host as a reminder may print it: lower-case labels, a last label that starts with a letter (no bare
// address), nothing that reads as markup, a quote, a space or a path. Iris's schema holds final_host and script_domain
// to the same pattern.
var hostname = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// IsHostname reports whether h is a hostname a reminder may print.
func IsHostname(h string) bool { return len(h) <= 253 && hostname.MatchString(h) }

// CleanHost is h as a reminder may print it (lower case, no surrounding spaces, no trailing dot), or "" when what is
// left is no hostname. h is a stranger's text (a page's data-domain, the host a redirect ended on).
func CleanHost(h string) string {
	h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
	if !IsHostname(h) {
		return ""
	}
	return h
}

// SameSite reports whether two hosts are one site the way Pulse compares them: case and a trailing dot aside, and
// without one leading "www." each (installcheck.NormalizeDomain).
func SameSite(a, b string) bool {
	return installcheck.NormalizeDomain(a) == installcheck.NormalizeDomain(b)
}

// InAddressTree reports whether host is inside the tree of the site's address: the address itself or one of its
// subdomains, each without one leading "www.". Ingest admits a visit from a page in this tree (inAddressTree and
// keyTree in internal/api/site_key.go), so a read that ends there is no redirect to another site.
func InAddressTree(host, domain string) bool {
	h, d := sitescan.WithoutWWW(installcheck.NormalizeDomain(host)), sitescan.WithoutWWW(installcheck.NormalizeDomain(domain))
	return d != "" && (h == d || strings.HasSuffix(h, "."+d))
}

// Twin is the other spelling a read tries when the address gives no answer: "www." added, or taken off an address
// that starts with it (sitescan.Twin).
func Twin(domain string) string { return sitescan.Twin(domain) }

// HostRead is what one name gave in a read of the homepage: CheckPublic's error (DNS), then, when that passed, the
// look-up's (Fetch) or its answer (Site).
type HostRead struct {
	DNS   error
	Fetch error
	Site  *detect.Site
}

// PageOutcome classifies a read from what each name gave (the address, then its twin): the outcome, and the index of
// the read that answered when it is PageOpened (-1 otherwise).
func PageOutcome(reads []HostRead) (string, int) {
	notPublic, noAnswer, notFound := false, false, 0
	for i, r := range reads {
		switch {
		case r.DNS == nil && r.Site != nil:
			return PageOpened, i
		case errors.Is(r.DNS, sitescan.ErrNotPublic):
			notPublic = true
		case errors.Is(r.DNS, sitescan.ErrNoSuchSite):
			notFound++
		case r.DNS == nil && gaveNoAnswer(r.Fetch):
			noAnswer = true
		}
	}
	switch {
	case notPublic:
		return PageNotPublic, -1
	case noAnswer:
		return PageNoAnswer, -1
	case len(reads) > 0 && notFound == len(reads):
		return PageNoSuchName, -1
	}
	return PageUnclear, -1
}

// gaveNoAnswer reports whether a look-up's error means the site gave no HTTP answer: a refused or reset connection, a
// TLS failure, a timeout. A redirect loop, a redirect Pulse refuses to follow, an address the guard refuses, and our
// own stop are no statement about the site.
func gaveNoAnswer(err error) bool {
	if err == nil {
		return false
	}
	for _, e := range []error{safehttp.ErrTooManyRedirects, safehttp.ErrDisallowedScheme, ssrf.ErrProhibitedIP,
		ssrf.ErrProhibitedPort, ssrf.ErrProhibitedNetwork, ssrf.ErrInvalidHostPort, detect.ErrInvalidDomain, context.Canceled} {
		if errors.Is(err, e) {
			return false
		}
	}
	return true
}

// failErrorStatus is the kind of failed read of a page that opened and answered 404, 410 or 5xx.
const failErrorStatus = "error_status"

// failKind is the kind of failed read an outcome is, or "" when the read did not fail: the address does not exist
// (no_such_name), nothing answered (no_answer), or the page opened and answered with an error status (error_status,
// any of them, so 503 then 500 is one run).
func failKind(page string, status int) string {
	switch {
	case page == PageNoSuchName || page == PageNoAnswer:
		return page
	case page == PageOpened && isErrorStatus(status):
		return failErrorStatus
	}
	return ""
}

// NextFailingSince is failing_since for a read with outcome page (and its HTTP status when it opened) at instant at,
// after prev (the site's row before it, or nil): the start of the run of failed reads it belongs to, or nil when it is
// no failed read. A run holds reads of one address that failed the same way (failKind), each at most RunGap after the
// one before. Two failed reads some hours apart are what lets a reminder say so (R183; error answers too, R227).
func NextFailingSince(prev *Look, host, page string, status int, at time.Time) *time.Time {
	kind := failKind(page, status)
	if kind == "" {
		return nil
	}
	if prev != nil && prev.Host == host && failKind(prev.Page, prev.PageStatus) == kind && prev.FailingSince != nil &&
		!at.Before(prev.PageAt) && at.Sub(prev.PageAt) <= RunGap {
		since := *prev.FailingSince
		return &since
	}
	return &at
}

// PageTag reads the Pulse tags of the homepage's HTML against the site: TagNone without a tag, TagSite when a tag names
// the site (or names nothing), else TagOther with the cleaned address the first tag names ("" when it names no
// hostname); and whether any tag carries the site's own key.
func PageTag(tags []detect.PulseTag, domain, key string) (string, string, bool) {
	if len(tags) == 0 {
		return TagNone, "", false
	}
	carriesKey, names := false, false
	for _, t := range tags {
		if key != "" && t.SiteKey == key {
			carriesKey = true
		}
		if !t.HasDomain || SameSite(t.Domain, domain) {
			names = true
		}
	}
	if names {
		return TagSite, "", carriesKey
	}
	return TagOther, CleanHost(tags[0].Domain), carriesKey
}

// BrowserOutcome reads a finished install check (installcheck.Evaluate): its outcome, the page's status for
// BrowserHTTPError, and the cleaned address the tag names for BrowserOtherDomain. The first failing step decides, as it
// does on the dashboard.
func BrowserOutcome(r installcheck.Result) (string, int, string) {
	if r.Passed {
		return BrowserWorks, 0, ""
	}
	for _, s := range r.Steps {
		if s.State != installcheck.Fail {
			continue
		}
		switch s.Key {
		case installcheck.StepPage:
			if s.Cause == installcheck.CauseHTTPStatus && s.Status >= 100 && s.Status <= 599 {
				return BrowserHTTPError, s.Status, ""
			}
			return BrowserNotOpened, 0, ""
		case installcheck.StepTag:
			switch s.Cause {
			case installcheck.CauseMissing:
				return BrowserMissing, 0, ""
			case installcheck.CauseWrongDomain:
				if d := CleanHost(s.Found); d != "" {
					return BrowserOtherDomain, 0, d
				}
			}
		case installcheck.StepScript:
			if s.Cause == installcheck.CauseBlockedCSP {
				return BrowserBlockedCSP, 0, ""
			}
		}
		return BrowserUnclear, 0, ""
	}
	return BrowserUnclear, 0, ""
}
