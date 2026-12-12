package installlook

import (
	"reflect"
	"testing"
	"time"
)

var (
	decideNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	site      = Site{Domain: "example.com", Key: "0123456789abcdef"}
)

func ago(d time.Duration) time.Time { return decideNow.Add(-d) }
func agoP(d time.Duration) *time.Time {
	t := ago(d)
	return &t
}

// opened is a fresh read of example.com's homepage that answered 200 with no tag, fingerprint or redirect.
func opened() *Look {
	return &Look{SiteID: "s", Host: "example.com", PageAt: ago(time.Hour), Page: PageOpened, PageStatus: 200, PageTag: TagNone}
}

// erroring is a fresh read of example.com's homepage that answered status, in a run of error answers that began since
// ago (R227).
func erroring(status int, since time.Duration) *Look {
	l := opened()
	l.PageStatus, l.FailingSince = status, agoP(since)
	return l
}

func withBrowser(l *Look, outcome string, mod ...func(*Look)) *Look {
	l.BrowserAt, l.Browser = agoP(30*time.Minute), outcome
	for _, m := range mod {
		m(l)
	}
	return l
}

// Every row of the design's table, and every way to say nothing.
//
// MUST FAIL ON: a failure said after one read, or after two reads less than AgreeAfter apart; a redirect inside the
// address's tree (a subdomain, the www. twin) said as another site; a bot filter said as an error or the other way
// round; an answer outside the lists said at all; the browser's open page losing to the plain read's error; a stale,
// future or other-address fact used; the script said missing from the HTML alone; a tag naming another address said
// while a tag carries the site's key; an order change between the states.
func TestDecide(t *testing.T) {
	failed := func(page string, since, last time.Duration) *Look {
		return &Look{Host: "example.com", PageAt: ago(last), Page: page, FailingSince: agoP(since), PageTag: TagNone}
	}
	cases := []struct {
		name string
		look *Look
		want *Finding
	}{
		{"no look", nil, nil},
		{"a look at another address", func() *Look { l := opened(); l.Host = "example.org"; l.Platform = "wordpress"; return l }(), nil},
		{"a look older than FreshFor", func() *Look {
			l := opened()
			l.PageAt = ago(FreshFor + time.Minute)
			l.Platform = "wordpress"
			return l
		}(), nil},
		{"a look from the future", func() *Look { l := opened(); l.PageAt = decideNow.Add(time.Hour); l.Platform = "wordpress"; return l }(), nil},

		{"1, one failed read", failed(PageNoSuchName, time.Hour, time.Hour), nil},
		{"1, two reads two hours apart", failed(PageNoSuchName, 3*time.Hour, time.Hour), nil},
		{"1, two reads three hours apart", failed(PageNoSuchName, 4*time.Hour, time.Hour),
			&Finding{State: StateNoSuchName, LookedAt: ago(time.Hour)}},
		{"2, two reads three hours apart", failed(PageNoAnswer, 9*time.Hour, 30*time.Minute),
			&Finding{State: StateNoAnswer, LookedAt: ago(30 * time.Minute)}},
		{"2, a run that is not fresh any more", failed(PageNoAnswer, 12*time.Hour, 7*time.Hour), nil},
		{"2, no run recorded", &Look{Host: "example.com", PageAt: ago(time.Hour), Page: PageNoAnswer}, nil},
		{"an address Pulse never reads", &Look{Host: "example.com", PageAt: ago(time.Hour), Page: PageNotPublic}, nil},
		{"a read that settled nothing", &Look{Host: "example.com", PageAt: ago(time.Hour), Page: PageUnclear}, nil},

		{"5, the read ended on another site", func() *Look { l := opened(); l.FinalHost = "example.org"; l.Platform = "wordpress"; return l }(),
			&Finding{State: StateRedirectsElsewhere, LookedAt: ago(time.Hour), FinalHost: "example.org"}},
		{"5 before an error status", func() *Look { l := opened(); l.FinalHost = "example.org"; l.PageStatus = 503; return l }(),
			&Finding{State: StateRedirectsElsewhere, LookedAt: ago(time.Hour), FinalHost: "example.org"}},
		{"a subdomain is inside the tree", func() *Look { l := opened(); l.FinalHost = "shop.example.com"; return l }(), nil},
		{"the www. twin is inside the tree", func() *Look { l := opened(); l.FinalHost = "www.example.com"; return l }(), nil},
		{"a final host that is no hostname", func() *Look { l := opened(); l.FinalHost = "exa mple.org"; return l }(), nil},

		{"4, 403", func() *Look { l := opened(); l.PageStatus = 403; return l }(),
			&Finding{State: StateNotLetIn, LookedAt: ago(time.Hour), HTTPStatus: 403}},
		{"4, 429", func() *Look { l := opened(); l.PageStatus = 429; return l }(),
			&Finding{State: StateNotLetIn, LookedAt: ago(time.Hour), HTTPStatus: 429}},
		{"4, a challenge on a 503", func() *Look { l := opened(); l.PageStatus = 503; l.PageChallenge = true; return l }(),
			&Finding{State: StateNotLetIn, LookedAt: ago(time.Hour), HTTPStatus: 503}},
		{"3, one error answer", erroring(503, time.Hour), nil},
		{"3, two error answers two hours apart", erroring(503, 3*time.Hour), nil},
		{"3, an error answer with no run recorded", func() *Look { l := opened(); l.PageStatus = 503; return l }(), nil},
		{"3, 404 twice three hours apart", erroring(404, 4*time.Hour),
			&Finding{State: StateErrorStatus, LookedAt: ago(time.Hour), HTTPStatus: 404}},
		{"3, 410 twice three hours apart", erroring(410, 4*time.Hour),
			&Finding{State: StateErrorStatus, LookedAt: ago(time.Hour), HTTPStatus: 410}},
		{"3, 503 twice three hours apart", erroring(503, 4*time.Hour),
			&Finding{State: StateErrorStatus, LookedAt: ago(time.Hour), HTTPStatus: 503}},
		{"3, a run that is not fresh any more", func() *Look { l := erroring(503, 12*time.Hour); l.PageAt = ago(7 * time.Hour); return l }(), nil},
		{"another answer, 400", func() *Look { l := opened(); l.PageStatus = 400; return l }(), nil},
		{"another answer, 451", func() *Look { l := opened(); l.PageStatus = 451; return l }(), nil},
		{"the browser's error answer alone says nothing", withBrowser(opened(), BrowserHTTPError, func(l *Look) { l.BrowserStatus = 502 }), nil},
		{"after a run of error answers the browser's status is the one said", withBrowser(erroring(503, 4*time.Hour), BrowserHTTPError, func(l *Look) { l.BrowserStatus = 502 }),
			&Finding{State: StateErrorStatus, LookedAt: ago(30 * time.Minute), HTTPStatus: 502}},
		{"the browser opened what the read could not", withBrowser(func() *Look { l := opened(); l.PageStatus = 403; return l }(), BrowserMissing),
			&Finding{State: StateScriptMissing, LookedAt: ago(30 * time.Minute)}},
		{"a browser that could not open it says nothing", withBrowser(func() *Look { l := opened(); l.PageStatus = 403; return l }(), BrowserNotOpened),
			&Finding{State: StateNotLetIn, LookedAt: ago(time.Hour), HTTPStatus: 403}},

		{"8", withBrowser(opened(), BrowserBlockedCSP), &Finding{State: StateScriptBlockedCSP, LookedAt: ago(30 * time.Minute)}},
		{"7, from the browser", withBrowser(opened(), BrowserOtherDomain, func(l *Look) { l.BrowserDomain = "example.org" }),
			&Finding{State: StateScriptOtherDomain, LookedAt: ago(30 * time.Minute), ScriptDomain: "example.org"}},
		{"7 is not said while a tag carries the site's key", withBrowser(opened(), BrowserOtherDomain, func(l *Look) {
			l.BrowserDomain, l.PageTag, l.PageTagKey = "example.org", TagOther, true
		}), nil},
		{"7 is not said for the site itself", withBrowser(opened(), BrowserOtherDomain, func(l *Look) { l.BrowserDomain = "www.example.com" }), nil},
		{"9", withBrowser(opened(), BrowserWorks, func(l *Look) { l.Platform = "wordpress" }),
			&Finding{State: StateScriptWorks, LookedAt: ago(30 * time.Minute)}},
		{"6, the browser found no tag on a WordPress site", withBrowser(opened(), BrowserMissing, func(l *Look) { l.Platform = "wordpress" }),
			&Finding{State: StatePlatform, LookedAt: ago(30 * time.Minute), Platform: "wordpress", PlatformName: "WordPress"}},
		{"10, no tag and no platform", withBrowser(opened(), BrowserMissing),
			&Finding{State: StateScriptMissing, LookedAt: ago(30 * time.Minute)}},
		{"10, a platform id nobody can write", withBrowser(opened(), BrowserMissing, func(l *Look) { l.Platform = "unknown" }),
			&Finding{State: StateScriptMissing, LookedAt: ago(30 * time.Minute)}},
		{"a browser check that settled nothing", withBrowser(opened(), BrowserUnclear, func(l *Look) { l.Platform = "wordpress" }), nil},

		{"no browser: a tag in the HTML names another address", func() *Look {
			l := opened()
			l.PageTag, l.PageTagDomain, l.Platform = TagOther, "example.org", "wordpress"
			return l
		}(), &Finding{State: StateScriptOtherDomain, LookedAt: ago(time.Hour), ScriptDomain: "example.org"}},
		{"no browser: that tag carries the site's key", func() *Look {
			l := opened()
			l.PageTag, l.PageTagDomain, l.PageTagKey = TagOther, "example.org", true
			return l
		}(), nil},
		{"no browser: a tag naming no hostname", func() *Look { l := opened(); l.PageTag = TagOther; return l }(), nil},
		{"no browser: the tag names the site", func() *Look { l := opened(); l.PageTag = TagSite; l.Platform = "wordpress"; return l }(), nil},
		{"no browser: no tag, a platform", func() *Look { l := opened(); l.Platform = "shopify"; return l }(),
			&Finding{State: StatePlatform, LookedAt: ago(time.Hour), Platform: "shopify", PlatformName: "Shopify"}},
		{"no browser: no tag, no platform: the HTML alone never says missing", opened(), nil},
		{"a stale browser result is no browser result", withBrowser(func() *Look { l := opened(); l.Platform = "nextjs"; return l }(), BrowserWorks,
			func(l *Look) { l.BrowserAt = agoP(FreshFor + time.Minute) }),
			&Finding{State: StatePlatform, LookedAt: ago(time.Hour), Platform: "nextjs", PlatformName: "Next.js"}},
	}
	for _, c := range cases {
		if got := Decide(c.look, site, decideNow); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
	}
	// * Every state is reachable from a row, so none of the words Iris holds is dead.
	seen := map[string]bool{}
	for _, c := range cases {
		if c.want != nil {
			seen[c.want.State] = true
		}
	}
	for _, s := range States {
		if !seen[s] {
			t.Errorf("no case reaches %s", s)
		}
	}
}

// A run of failed reads: started by the first, carried by each next one of the same kind within RunGap, ended by
// anything else.
//
// MUST FAIL ON: a run carried across another address, another kind of failure, a gap of more than RunGap, or a read
// that opened without an error; an error answer (404, 410, 5xx) that neither starts nor carries its own run (R227); a
// read before the previous one extending the run.
func TestNextFailingSince(t *testing.T) {
	t0 := decideNow
	prev := &Look{Host: "example.com", PageAt: t0, Page: PageNoAnswer, FailingSince: &t0}
	prevErr := &Look{Host: "example.com", PageAt: t0, Page: PageOpened, PageStatus: 500, FailingSince: &t0}
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	for _, c := range []struct {
		name   string
		prev   *Look
		host   string
		page   string
		status int
		at     time.Time
		want   *time.Time
	}{
		{"the first failed read starts a run", nil, "example.com", PageNoAnswer, 0, at(0), &t0},
		{"the next one carries it", prev, "example.com", PageNoAnswer, 0, at(3 * time.Hour), &t0},
		{"a read that opened ends it", prev, "example.com", PageOpened, 200, at(3 * time.Hour), nil},
		{"not public is no failure", prev, "example.com", PageNotPublic, 0, at(3 * time.Hour), nil},
		{"unclear is no failure", prev, "example.com", PageUnclear, 0, at(3 * time.Hour), nil},
		{"another kind starts a new run", prev, "example.com", PageNoSuchName, 0, at(3 * time.Hour), ptr(at(3 * time.Hour))},
		{"another address starts a new run", prev, "example.org", PageNoAnswer, 0, at(3 * time.Hour), ptr(at(3 * time.Hour))},
		{"a gap of more than RunGap starts a new run", prev, "example.com", PageNoAnswer, 0, at(RunGap + time.Minute), ptr(at(RunGap + time.Minute))},
		{"a read before the previous one starts a new run", prev, "example.com", PageNoAnswer, 0, at(-time.Hour), ptr(at(-time.Hour))},
		{"a previous read that opened starts a new run", &Look{Host: "example.com", PageAt: t0, Page: PageOpened, PageStatus: 200}, "example.com", PageNoAnswer, 0, at(time.Hour), ptr(at(time.Hour))},

		{"an error answer starts a run", nil, "example.com", PageOpened, 503, at(0), &t0},
		{"the next error answer carries it, whatever its status", prevErr, "example.com", PageOpened, 503, at(3 * time.Hour), &t0},
		{"404 is an error answer", prevErr, "example.com", PageOpened, 404, at(3 * time.Hour), &t0},
		{"an answer of 200 ends a run of error answers", prevErr, "example.com", PageOpened, 200, at(3 * time.Hour), nil},
		{"a 403 is no failed read", prevErr, "example.com", PageOpened, 403, at(3 * time.Hour), nil},
		{"a 400 is no failed read", nil, "example.com", PageOpened, 400, at(0), nil},
		{"no answer after error answers starts a new run", prevErr, "example.com", PageNoAnswer, 0, at(3 * time.Hour), ptr(at(3 * time.Hour))},
		{"an error answer after no answer starts a new run", prev, "example.com", PageOpened, 503, at(3 * time.Hour), ptr(at(3 * time.Hour))},
		{"an error answer at another address starts a new run", prevErr, "example.org", PageOpened, 503, at(3 * time.Hour), ptr(at(3 * time.Hour))},
	} {
		got := NextFailingSince(c.prev, c.host, c.page, c.status, c.at)
		if (got == nil) != (c.want == nil) || (got != nil && !got.Equal(*c.want)) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func ptr(t time.Time) *time.Time { return &t }
