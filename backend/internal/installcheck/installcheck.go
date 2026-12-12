// Package installcheck turns the runner's install-check evidence into the four steps a customer
// reads on Settings → General → Tracking script (16-11-2026, option B;
// an internal note).
//
// The runner MEASURES (runner/job-child.mjs runVerify) and this package DECIDES, so every rule is a
// pure function with a test. The answer carries codes and facts, never sentences: the dashboard owns
// the words.
//
// The steps, in order: the homepage opens, the Pulse tag is on it, the script loads, a visit reaches
// Pulse. The first failing step names the cause; every step after it is "skipped", because what
// follows a failure was not tested in a way the customer can act on.
package installcheck

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// Evidence is the runner's /verify answer (runner/job-child.mjs, runVerify).
type Evidence struct {
	Page struct {
		Status int    `json:"status"`
		Ms     *int   `json:"ms"`
		Error  string `json:"error"`
	} `json:"page"`
	Scripts []struct {
		URL           string `json:"url"`
		Status        int    `json:"status"`
		BlockedReason string `json:"blockedReason"`
		Error         string `json:"error"`
	} `json:"scripts"`
	Sends []struct {
		Kind   string `json:"kind"`
		Method string `json:"method"`
		Domain string `json:"domain"`
		// SiteKey is the key the send carried (`site`, tracker 1.12.0), "" for none.
		SiteKey  string `json:"siteKey"`
		Pageview bool   `json:"pageview"`
	} `json:"sends"`
	Read *struct {
		FinalURL string `json:"finalUrl"`
		Tags     []struct {
			Src    string  `json:"src"`
			Domain *string `json:"domain"`
			// SiteKey is the tag's data-site-key, nil for a tag with none.
			SiteKey *string `json:"siteKey"`
		} `json:"tags"`
		PulseConfig bool `json:"pulseConfig"`
		Violations  []struct {
			BlockedURI string `json:"blockedURI"`
			Directive  string `json:"directive"`
		} `json:"violations"`
	} `json:"read"`
}

// Step states.
const (
	Pass    = "pass"
	Fail    = "fail"
	Skipped = "skipped"
)

// Step keys, in the order they run.
const (
	StepPage   = "page"
	StepTag    = "tag"
	StepScript = "script"
	StepVisit  = "visit"
)

// Causes of a failed step.
const (
	CauseUnreachable = "unreachable"  // page: the browser got no answer (DNS, TLS, refused, timeout)
	CauseHTTPStatus  = "http_status"  // page or script: answered with an error status
	CauseMissing     = "missing"      // tag: no Pulse tag and no visit
	CauseWrongDomain = "wrong_domain" // tag or visit: set up for another domain (Found)
	CauseBlockedCSP  = "blocked_csp"  // script: the site's Content Security Policy refused it
	CauseBlocked     = "blocked"      // script: refused for another reason (Reason)
	CauseFailed      = "failed"       // script: the request failed (Reason)
	CauseNotLoaded   = "not_loaded"   // script: the tag is there but the script was never requested
	CauseNotSent     = "not_sent"     // visit: the script loaded and sent no visit in the wait
)

// noAnswerReasons are the browser's words for an address that gave no answer: no name, no connection, no TLS session.
// A page that answered, with any status, is an answer.
var noAnswerReasons = map[string]bool{
	"net::ERR_NAME_NOT_RESOLVED":      true,
	"net::ERR_NAME_RESOLUTION_FAILED": true,
	"net::ERR_ADDRESS_UNREACHABLE":    true,
	"net::ERR_ADDRESS_INVALID":        true,
	"net::ERR_CONNECTION_REFUSED":     true,
	"net::ERR_CONNECTION_TIMED_OUT":   true,
	"net::ERR_CONNECTION_FAILED":      true,
	"net::ERR_CONNECTION_RESET":       true,
	"net::ERR_CONNECTION_CLOSED":      true,
	"net::ERR_EMPTY_RESPONSE":         true,
	"net::ERR_TIMED_OUT":              true,
}

// NoAnswerReason reports whether reason (the browser's net::ERR_ word) says the address gave no answer: its name did not
// resolve, no connection was made, or no TLS session (a certificate or TLS error: an address that answers only under its
// other spelling often has a certificate for that one alone).
func NoAnswerReason(reason string) bool {
	reason = strings.TrimSpace(reason)
	return noAnswerReasons[reason] || strings.HasPrefix(reason, "net::ERR_CERT_") || strings.HasPrefix(reason, "net::ERR_SSL_")
}

// Unanswered reports whether the evidence says the homepage gave no answer at all (NoAnswerReason), as distinct from a
// page that answered with an error status. The install check then opens the address's twin (sitescan.Twin).
func Unanswered(ev Evidence) bool {
	return ev.Page.Status == 0 && NoAnswerReason(ev.Page.Error)
}

// Step is one line of the checklist.
type Step struct {
	Key    string `json:"key"`
	State  string `json:"state"`
	Cause  string `json:"cause,omitempty"`
	Status int    `json:"status,omitempty"`
	Ms     *int   `json:"ms,omitempty"`
	// Found is the domain a tag or a visit named instead of the site's.
	Found string `json:"found,omitempty"`
	// Via says how the script was found when it was not a plain tag: "config" (window.pulseConfig, a tag
	// manager) or "other" (a visit arrived but no tag was recognised, a script served from the site's own
	// address).
	Via string `json:"via,omitempty"`
	// Reason is the browser's own word for a blocked or failed request (net::ERR_…, mixed-content).
	Reason string `json:"reason,omitempty"`
}

// Result is a finished check.
type Result struct {
	Passed bool   `json:"passed"`
	Steps  []Step `json:"steps"`
}

// Parse reads the runner's evidence.
func Parse(raw []byte) (Evidence, error) {
	var ev Evidence
	if err := json.Unmarshal(raw, &ev); err != nil {
		return ev, fmt.Errorf("installcheck: evidence is not readable: %w", err)
	}
	return ev, nil
}

// NormalizeDomain is a domain as Pulse compares it: lower case, no "www.", no trailing dot. The tracker
// strips "www." from an auto-detected hostname in the same way.
func NormalizeDomain(d string) string {
	d = strings.ToLower(strings.TrimSpace(d))
	d = strings.TrimSuffix(d, ".")
	return strings.TrimPrefix(d, "www.")
}

// Evaluate decides the four steps for the site at siteDomain whose key is siteKey ("" for a site without one).
//
// The site key (R92, 10-12-2026; ingest's rule 2, internal/api/site_key.go): a tag or a visit that carries this site's
// key is this site's, whatever address it names (a tag pasted before the site's address was changed names the old
// one), when the page it was on is inside the site's own tree, which is where ingest counts such a visit. Another
// site's key, or none, is judged by the address as before.
func Evaluate(ev Evidence, siteDomain, siteKey string) Result {
	site := NormalizeDomain(siteDomain)
	ownKey := keyOn(ev, site, siteKey)
	steps := make([]Step, 0, 4)
	failed := false
	add := func(s Step) {
		if failed {
			steps = append(steps, Step{Key: s.Key, State: Skipped})
			return
		}
		if s.State == Fail {
			failed = true
		}
		steps = append(steps, s)
	}

	// 1. The homepage opens.
	switch {
	case ev.Page.Error != "":
		add(Step{Key: StepPage, State: Fail, Cause: CauseUnreachable, Reason: ev.Page.Error})
	case ev.Page.Status >= 400:
		add(Step{Key: StepPage, State: Fail, Cause: CauseHTTPStatus, Status: ev.Page.Status})
	case ev.Page.Status == 0:
		add(Step{Key: StepPage, State: Fail, Cause: CauseUnreachable})
	default:
		add(Step{Key: StepPage, State: Pass, Status: ev.Page.Status, Ms: ev.Page.Ms})
	}

	pageview, pageviewDomain := false, ""
	for _, s := range ev.Sends {
		if s.Kind == "event" && s.Pageview {
			pageview, pageviewDomain = true, NormalizeDomain(s.Domain)
			if ownKey(s.SiteKey) {
				pageviewDomain = site
			}
			break
		}
	}

	// 2. The tag is on the page.
	tag := Step{Key: StepTag, State: Pass}
	hasTag, hasConfig := false, false
	if ev.Read != nil {
		hasConfig = ev.Read.PulseConfig
		for _, t := range ev.Read.Tags {
			hasTag = true
			if t.SiteKey != nil && ownKey(*t.SiteKey) {
				continue
			}
			if t.Domain != nil && *t.Domain != "" && NormalizeDomain(*t.Domain) != site {
				tag = Step{Key: StepTag, State: Fail, Cause: CauseWrongDomain, Found: *t.Domain}
				break
			}
		}
	}
	if tag.State == Pass {
		switch {
		case hasTag:
		case hasConfig:
			tag.Via = "config"
		case pageview:
			tag.Via = "other"
		default:
			tag = Step{Key: StepTag, State: Fail, Cause: CauseMissing}
		}
	}
	add(tag)

	// 3. The script loads.
	script := Step{Key: StepScript, State: Pass}
	blockedByPolicy := false
	if ev.Read != nil {
		for _, v := range ev.Read.Violations {
			if isPulseScript(v.BlockedURI) {
				blockedByPolicy = true
			}
		}
	}
	loaded := false
	for _, s := range ev.Scripts {
		switch {
		case s.BlockedReason == "csp" || (blockedByPolicy && s.Status == 0):
			script = Step{Key: StepScript, State: Fail, Cause: CauseBlockedCSP}
		case s.BlockedReason != "":
			script = Step{Key: StepScript, State: Fail, Cause: CauseBlocked, Reason: s.BlockedReason}
		case s.Error != "":
			script = Step{Key: StepScript, State: Fail, Cause: CauseFailed, Reason: s.Error}
		case s.Status >= 400:
			script = Step{Key: StepScript, State: Fail, Cause: CauseHTTPStatus, Status: s.Status}
		case s.Status >= 200:
			loaded = true
		}
	}
	if loaded || pageview {
		// One good load (or the visit itself) proves the script ran, whatever an extra copy did.
		script = Step{Key: StepScript, State: Pass}
	} else if script.State == Pass {
		if blockedByPolicy {
			script = Step{Key: StepScript, State: Fail, Cause: CauseBlockedCSP}
		} else {
			script = Step{Key: StepScript, State: Fail, Cause: CauseNotLoaded}
		}
	}
	add(script)

	// 4. A visit reaches Pulse (answered by the test browser, so not counted).
	switch {
	case !pageview:
		add(Step{Key: StepVisit, State: Fail, Cause: CauseNotSent})
	case pageviewDomain != site:
		add(Step{Key: StepVisit, State: Fail, Cause: CauseWrongDomain, Found: pageviewDomain})
	default:
		add(Step{Key: StepVisit, State: Pass})
	}

	return Result{Passed: !failed, Steps: steps}
}

// keyOn returns the test of a key a tag or a send carries: true when it is siteKey (compared as ingest reads it: trimmed,
// lower case) and the page the check ended on is inside the site's own tree (site, normalized). With no key for the
// site, or a page outside its tree, no key is the site's.
func keyOn(ev Evidence, site, siteKey string) func(string) bool {
	siteKey = strings.ToLower(strings.TrimSpace(siteKey))
	if siteKey == "" || ev.Read == nil || !inSiteTree(ev.Read.FinalURL, site) {
		return func(string) bool { return false }
	}
	return func(key string) bool { return strings.ToLower(strings.TrimSpace(key)) == siteKey }
}

// inSiteTree reports whether the page at raw is on site (normalized) or one of its subdomains, without one leading
// "www.": the tree ingest admits a visit by key from (keyTree in internal/api/site_key.go).
func inSiteTree(raw, site string) bool {
	u, err := url.Parse(raw)
	if err != nil || site == "" {
		return false
	}
	host := NormalizeDomain(u.Hostname())
	return host == site || strings.HasSuffix(host, "."+site)
}

func isPulseScript(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return u.Host == "js.ciphera.net" && strings.HasSuffix(u.Path, "/script.js")
}
