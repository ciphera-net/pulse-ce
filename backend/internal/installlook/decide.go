package installlook

import (
	"time"

	"github.com/ciphera/pulse-backend/internal/detect"
)

// notLetIn are the statuses that mean the site turned the read away, not that it is broken: Pulse cannot say whether
// the script is on the page (a login, a bot filter, a rate limit).
var notLetIn = map[int]bool{401: true, 403: true, 407: true, 429: true}

// isErrorStatus is a status that means the homepage did not load: not found, gone, or a server error.
func isErrorStatus(s int) bool { return s == 404 || s == 410 || (s >= 500 && s <= 599) }

// errorRun reports whether the latest read of the page belongs to a run of error answers at least AgreeAfter long: what
// lets a reminder say the homepage answered with an error (R227), as two failed reads do for no_such_name and no_answer.
func errorRun(l *Look) bool {
	return l.FailingSince != nil && failKind(l.Page, l.PageStatus) == failErrorStatus &&
		l.PageAt.Sub(*l.FailingSince) >= AgreeAfter
}

// fresh reports whether a fact measured at t may still be said at now.
func fresh(t, now time.Time) bool {
	return !t.IsZero() && !t.After(now.Add(futureSlack)) && now.Sub(t) <= FreshFor
}

// Decide is what a reminder about s may say from its look l at now, or nil (the reminder's words of today). First match
// wins, in the design's order:
//
//	1, 2  the read failed the same way twice, at least AgreeAfter apart (no_such_name, no_answer)
//	5     the read ended on a host outside the address's tree (redirects_elsewhere)
//	4, 3  the page answered 401, 403, 407, 429 or a bot challenge (not_let_in); 404, 410 or 5xx, and the read
//	      answered with an error twice, at least AgreeAfter apart (error_status)
//	8     the browser saw the site's policy refuse the script (script_blocked_csp)
//	7     the tag names another address, and no tag carries the site's key (script_other_domain)
//	9     a test visit reached Pulse (script_works)
//	6     the script is not on the page (the browser), or there is no browser result and no tag in the HTML, and the
//	      fingerprint names a platform (platform)
//	10    the browser found no tag and no platform was recognised (script_missing)
//
// The page's answer is the browser's when the browser opened the page (a real browser can pass a filter the plain read
// did not), else the read's. Only facts at most FreshFor old count, and only for the address the site has now.
func Decide(l *Look, s Site, now time.Time) *Finding {
	if l == nil || s.Domain == "" || l.Host != s.Domain || !fresh(l.PageAt, now) {
		return nil
	}
	switch l.Page {
	case PageNoSuchName, PageNoAnswer:
		if l.FailingSince == nil || l.PageAt.Sub(*l.FailingSince) < AgreeAfter {
			return nil // one failed read is a moment, not a fact
		}
		state := StateNoSuchName
		if l.Page == PageNoAnswer {
			state = StateNoAnswer
		}
		return &Finding{State: state, LookedAt: l.PageAt}
	case PageOpened:
	default:
		return nil
	}

	if l.FinalHost != "" && IsHostname(l.FinalHost) && !InAddressTree(l.FinalHost, s.Domain) {
		return &Finding{State: StateRedirectsElsewhere, LookedAt: l.PageAt, FinalHost: l.FinalHost}
	}

	// * The browser's result, when it is fresh and says something about the page.
	browser, browserAt := "", time.Time{}
	if l.BrowserAt != nil && fresh(*l.BrowserAt, now) && l.Browser != BrowserNotOpened {
		browser, browserAt = l.Browser, *l.BrowserAt
	}
	opened := false
	status, at := l.PageStatus, l.PageAt
	switch browser {
	case BrowserWorks, BrowserMissing, BrowserOtherDomain, BrowserBlockedCSP, BrowserUnclear:
		opened = true // * the page loaded in the browser
	case BrowserHTTPError:
		status, at = l.BrowserStatus, browserAt
	}
	if !opened && (status < 200 || status > 299) {
		switch {
		case l.PageChallenge || notLetIn[status]:
			f := &Finding{State: StateNotLetIn, LookedAt: at}
			if status >= 400 && status <= 599 {
				f.HTTPStatus = status
			}
			return f
		case isErrorStatus(status):
			if !errorRun(l) {
				return nil // * one error answer is a moment (a restart, a deploy), not a fact (R227)
			}
			return &Finding{State: StateErrorStatus, LookedAt: at, HTTPStatus: status}
		}
		return nil // * another answer (400, 405, 451, ...): nothing to say about it
	}

	switch browser {
	case BrowserBlockedCSP:
		return &Finding{State: StateScriptBlockedCSP, LookedAt: browserAt}
	case BrowserOtherDomain:
		return otherDomain(l, s, l.BrowserDomain, browserAt)
	case BrowserWorks:
		return &Finding{State: StateScriptWorks, LookedAt: browserAt}
	case BrowserMissing:
		if f := platform(l, browserAt); f != nil {
			return f
		}
		return &Finding{State: StateScriptMissing, LookedAt: browserAt}
	case BrowserUnclear:
		return nil
	}

	// * No browser result to go on: the HTML the read got. It cannot see a tag a script adds later, so it never says
	// * the script is missing; it can say what a tag in it names, and what the page runs where it holds no tag.
	switch l.PageTag {
	case TagOther:
		return otherDomain(l, s, l.PageTagDomain, l.PageAt)
	case TagNone:
		return platform(l, l.PageAt)
	}
	return nil
}

// otherDomain is script_other_domain for the address domain names, or nil when it is no hostname, is the site itself,
// or a tag on the page carries the site's own key (ingest then matches its visits by the key, so the address in the
// tag is not what keeps them out).
func otherDomain(l *Look, s Site, domain string, at time.Time) *Finding {
	if l.PageTagKey || !IsHostname(domain) || SameSite(domain, s.Domain) {
		return nil
	}
	return &Finding{State: StateScriptOtherDomain, LookedAt: at, ScriptDomain: domain}
}

// platform is the platform state for the look's fingerprint, or nil when it named none this package can write.
func platform(l *Look, at time.Time) *Finding {
	name := detect.FrameworkName(l.Platform)
	if name == "" {
		return nil
	}
	return &Finding{State: StatePlatform, LookedAt: at, Platform: l.Platform, PlatformName: name}
}
