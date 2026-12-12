package installlook

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"code.dny.dev/ssrf"

	"github.com/ciphera/pulse-backend/internal/detect"
	"github.com/ciphera/pulse-backend/internal/installcheck"
	"github.com/ciphera/pulse-backend/internal/safehttp"
	"github.com/ciphera/pulse-backend/internal/sitescan"
)

// A read of the homepage, from what the address and its twin gave.
//
// MUST FAIL ON: "no such name" said while one name resolves; "no answer" said for a redirect loop, a refused redirect,
// our own stop or a resolver failure; a private address read as no answer; an answer on the twin missed.
func TestPageOutcome(t *testing.T) {
	site := &detect.Site{Status: 200}
	urlErr := func(err error) error { return &url.Error{Op: "Get", URL: "https://example.com", Err: err} }
	for _, c := range []struct {
		name     string
		reads    []HostRead
		want     string
		answered int
	}{
		{"the address answered", []HostRead{{Site: site}}, PageOpened, 0},
		{"the twin answered", []HostRead{{DNS: sitescan.ErrNoSuchSite}, {Site: site}}, PageOpened, 1},
		{"neither name exists", []HostRead{{DNS: sitescan.ErrNoSuchSite}, {DNS: sitescan.ErrNoSuchSite}}, PageNoSuchName, -1},
		{"one name resolves and does not answer", []HostRead{{DNS: sitescan.ErrNoSuchSite}, {Fetch: urlErr(errors.New("connection refused"))}}, PageNoAnswer, -1},
		{"a timeout is no answer", []HostRead{{Fetch: urlErr(context.DeadlineExceeded)}, {DNS: sitescan.ErrNoSuchSite}}, PageNoAnswer, -1},
		{"a private address", []HostRead{{DNS: sitescan.ErrNotPublic}, {DNS: sitescan.ErrNoSuchSite}}, PageNotPublic, -1},
		{"a redirect loop is no statement", []HostRead{{Fetch: urlErr(safehttp.ErrTooManyRedirects)}, {DNS: sitescan.ErrNoSuchSite}}, PageUnclear, -1},
		{"a refused scheme is no statement", []HostRead{{Fetch: urlErr(fmt.Errorf("%w: ftp", safehttp.ErrDisallowedScheme))}, {DNS: sitescan.ErrNoSuchSite}}, PageUnclear, -1},
		{"a redirect to a private address is no statement", []HostRead{{Fetch: urlErr(ssrf.ErrProhibitedIP)}, {DNS: sitescan.ErrNoSuchSite}}, PageUnclear, -1},
		{"our own stop is no statement", []HostRead{{Fetch: urlErr(context.Canceled)}}, PageUnclear, -1},
		{"a resolver failure is no statement", []HostRead{{DNS: errors.New("sitescan: resolving example.com: server misbehaving")}, {DNS: sitescan.ErrNoSuchSite}}, PageUnclear, -1},
		{"nothing read", nil, PageUnclear, -1},
	} {
		got, answered := PageOutcome(c.reads)
		if got != c.want || answered != c.answered {
			t.Errorf("%s: %s %d, want %s %d", c.name, got, answered, c.want, c.answered)
		}
	}
}

// The tags in the HTML, against the site.
func TestPageTag(t *testing.T) {
	tag := func(d string, has bool, key string) detect.PulseTag {
		return detect.PulseTag{Domain: d, HasDomain: has, SiteKey: key}
	}
	for _, c := range []struct {
		name       string
		tags       []detect.PulseTag
		code, dom  string
		carriesKey bool
	}{
		{"no tag", nil, TagNone, "", false},
		{"names the site", []detect.PulseTag{tag("example.com", true, "")}, TagSite, "", false},
		{"names its www. twin, in capitals", []detect.PulseTag{tag("WWW.Example.com", true, "")}, TagSite, "", false},
		{"names nothing: the page's own host", []detect.PulseTag{tag("", false, "")}, TagSite, "", false},
		{"names another address", []detect.PulseTag{tag("Example.org.", true, "")}, TagOther, "example.org", false},
		{"names no hostname", []detect.PulseTag{tag(`exa"mple.org`, true, "")}, TagOther, "", false},
		{"one names the site, one another", []detect.PulseTag{tag("example.org", true, ""), tag("example.com", true, "")}, TagSite, "", false},
		{"carries the site's key", []detect.PulseTag{tag("example.org", true, "0123456789abcdef")}, TagOther, "example.org", true},
		{"carries another site's key", []detect.PulseTag{tag("example.org", true, "fedcba9876543210")}, TagOther, "example.org", false},
	} {
		code, dom, key := PageTag(c.tags, "example.com", "0123456789abcdef")
		if code != c.code || dom != c.dom || key != c.carriesKey {
			t.Errorf("%s: %s %q %v, want %s %q %v", c.name, code, dom, key, c.code, c.dom, c.carriesKey)
		}
	}
}

// The browser's check, read as the dashboard reads it: the first failing step decides.
func TestBrowserOutcome(t *testing.T) {
	fail := func(key, cause string, mod ...func(*installcheck.Step)) installcheck.Result {
		s := installcheck.Step{Key: key, State: installcheck.Fail, Cause: cause}
		for _, m := range mod {
			m(&s)
		}
		return installcheck.Result{Steps: []installcheck.Step{{Key: installcheck.StepPage, State: installcheck.Pass}, s}}
	}
	for _, c := range []struct {
		name    string
		result  installcheck.Result
		outcome string
		status  int
		domain  string
	}{
		{"passed", installcheck.Result{Passed: true}, BrowserWorks, 0, ""},
		{"the page did not answer", installcheck.Result{Steps: []installcheck.Step{{Key: installcheck.StepPage, State: installcheck.Fail, Cause: installcheck.CauseUnreachable}}}, BrowserNotOpened, 0, ""},
		{"the page answered 503", installcheck.Result{Steps: []installcheck.Step{{Key: installcheck.StepPage, State: installcheck.Fail, Cause: installcheck.CauseHTTPStatus, Status: 503}}}, BrowserHTTPError, 503, ""},
		{"no tag", fail(installcheck.StepTag, installcheck.CauseMissing), BrowserMissing, 0, ""},
		{"the tag names another address", fail(installcheck.StepTag, installcheck.CauseWrongDomain, func(s *installcheck.Step) { s.Found = "Example.org" }), BrowserOtherDomain, 0, "example.org"},
		{"the tag names no hostname", fail(installcheck.StepTag, installcheck.CauseWrongDomain, func(s *installcheck.Step) { s.Found = "<b>x" }), BrowserUnclear, 0, ""},
		{"the policy blocked the script", fail(installcheck.StepScript, installcheck.CauseBlockedCSP), BrowserBlockedCSP, 0, ""},
		{"the script was blocked otherwise", fail(installcheck.StepScript, installcheck.CauseBlocked), BrowserUnclear, 0, ""},
		{"no visit was sent", fail(installcheck.StepVisit, installcheck.CauseNotSent), BrowserUnclear, 0, ""},
		{"the visit named another address", fail(installcheck.StepVisit, installcheck.CauseWrongDomain, func(s *installcheck.Step) { s.Found = "example.org" }), BrowserUnclear, 0, ""},
	} {
		o, st, d := BrowserOutcome(c.result)
		if o != c.outcome || st != c.status || d != c.domain {
			t.Errorf("%s: %s %d %q, want %s %d %q", c.name, o, st, d, c.outcome, c.status, c.domain)
		}
	}
}

func TestHostHelpers(t *testing.T) {
	for in, want := range map[string]string{
		"example.org": "example.org", " Example.ORG. ": "example.org", "xn--bcher-kva.example": "xn--bcher-kva.example",
		"192.0.2.1": "", "exa mple.org": "", `x".org`: "", "example.org/path": "", "localhost": "", "": "",
	} {
		if got := CleanHost(in); got != want {
			t.Errorf("CleanHost(%q) = %q, want %q", in, got, want)
		}
	}
	for _, c := range []struct {
		host, domain string
		in           bool
	}{
		{"example.com", "example.com", true}, {"www.example.com", "example.com", true}, {"shop.example.com", "example.com", true},
		{"example.com", "www.example.com", true}, {"shop.example.com", "www.example.com", true},
		{"example.org", "example.com", false}, {"notexample.com", "example.com", false}, {"example.com", "shop.example.com", false},
	} {
		if got := InAddressTree(c.host, c.domain); got != c.in {
			t.Errorf("InAddressTree(%q, %q) = %v", c.host, c.domain, got)
		}
	}
	for in, want := range map[string]string{"example.com": "www.example.com", "www.example.com": "example.com", "shop.example.com": "www.shop.example.com"} {
		if got := Twin(in); got != want {
			t.Errorf("Twin(%q) = %q, want %q", in, got, want)
		}
	}
}
