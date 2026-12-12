package installcheck

import (
	"os"
	"strings"
	"testing"
)

// The fixtures are real runner answers (runner/job-child.mjs runVerify on Chrome, 16-11-2026): ciphera.net,
// and local pages with a blocking Content Security Policy, no tag, a tag for another domain, and a host that
// does not resolve.
func load(t *testing.T, name string) Evidence {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	ev, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func summary(r Result) string {
	parts := make([]string, 0, len(r.Steps))
	for _, s := range r.Steps {
		p := s.Key + ":" + s.State
		if s.Cause != "" {
			p += ":" + s.Cause
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, " ")
}

func TestEvaluateRealEvidence(t *testing.T) {
	cases := []struct {
		fixture, domain, want string
		passed                bool
	}{
		{"pass", "ciphera.net", "page:pass tag:pass script:pass visit:pass", true},
		{"pass", "www.Ciphera.net.", "page:pass tag:pass script:pass visit:pass", true},
		{"csp", "example.com", "page:pass tag:pass script:fail:blocked_csp visit:skipped", false},
		{"none", "example.com", "page:pass tag:fail:missing script:skipped visit:skipped", false},
		{"wrong", "example.com", "page:pass tag:fail:wrong_domain script:skipped visit:skipped", false},
		{"unreachable", "example.com", "page:fail:unreachable tag:skipped script:skipped visit:skipped", false},
	}
	for _, c := range cases {
		r := Evaluate(load(t, c.fixture), c.domain, "")
		if got := summary(r); got != c.want || r.Passed != c.passed {
			t.Errorf("%s for %s: got %q passed=%v, want %q passed=%v", c.fixture, c.domain, got, r.Passed, c.want, c.passed)
		}
	}
}

func TestDetailsTheCustomerReads(t *testing.T) {
	r := Evaluate(load(t, "wrong"), "example.com", "")
	if r.Steps[1].Found != "other-site.com" {
		t.Errorf("wrong domain should name what the tag says, got %q", r.Steps[1].Found)
	}
	r = Evaluate(load(t, "unreachable"), "example.com", "")
	if r.Steps[0].Reason != "net::ERR_NAME_NOT_RESOLVED" {
		t.Errorf("unreachable should keep the browser's reason, got %q", r.Steps[0].Reason)
	}
	r = Evaluate(load(t, "pass"), "ciphera.net", "")
	if r.Steps[0].Status != 200 || r.Steps[0].Ms == nil || *r.Steps[0].Ms != 635 {
		t.Errorf("a passing page keeps its status and time, got %+v", r.Steps[0])
	}
}

func ev(t *testing.T, raw string) Evidence {
	t.Helper()
	e, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestEdgeCases(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{"page error status", `{"page":{"status":503},"read":{"tags":[]}}`,
			"page:fail:http_status tag:skipped script:skipped visit:skipped"},
		{"tag manager install, no tag", `{"page":{"status":200},"scripts":[{"url":"https://js.ciphera.net/script.js","status":200}],"sends":[{"kind":"event","method":"POST","domain":"example.com","pageview":true}],"read":{"tags":[],"pulseConfig":true}}`,
			"page:pass tag:pass script:pass visit:pass"},
		{"script from the site's own address", `{"page":{"status":200},"scripts":[],"sends":[{"kind":"event","method":"POST","domain":"example.com","pageview":true}],"read":{"tags":[]}}`,
			"page:pass tag:pass script:pass visit:pass"},
		{"script 404", `{"page":{"status":200},"scripts":[{"url":"https://js.ciphera.net/script.js","status":404}],"read":{"tags":[{"src":"https://js.ciphera.net/script.js","domain":"example.com"}]}}`,
			"page:pass tag:pass script:fail:http_status visit:skipped"},
		{"script network failure", `{"page":{"status":200},"scripts":[{"url":"https://js.ciphera.net/script.js","error":"net::ERR_CONNECTION_RESET"}],"read":{"tags":[{"src":"https://js.ciphera.net/script.js"}]}}`,
			"page:pass tag:pass script:fail:failed visit:skipped"},
		{"tag but never requested", `{"page":{"status":200},"read":{"tags":[{"src":"https://js.ciphera.net/script.js","domain":"example.com"}]}}`,
			"page:pass tag:pass script:fail:not_loaded visit:skipped"},
		{"loaded but no visit", `{"page":{"status":200},"scripts":[{"url":"https://js.ciphera.net/script.js","status":200}],"read":{"tags":[{"src":"https://js.ciphera.net/script.js","domain":"example.com"}]}}`,
			"page:pass tag:pass script:pass visit:fail:not_sent"},
		{"auto-detected host differs", `{"page":{"status":200},"scripts":[{"url":"https://js.ciphera.net/script.js","status":200}],"sends":[{"kind":"event","method":"POST","domain":"shop.example.com","pageview":true}],"read":{"tags":[{"src":"https://js.ciphera.net/script.js","domain":null}]}}`,
			"page:pass tag:pass script:pass visit:fail:wrong_domain"},
		{"only an engagement beacon is not a visit", `{"page":{"status":200},"scripts":[{"url":"https://js.ciphera.net/script.js","status":200}],"sends":[{"kind":"engagement","method":"POST","domain":"example.com"}],"read":{"tags":[{"src":"https://js.ciphera.net/script.js","domain":"example.com"}]}}`,
			"page:pass tag:pass script:pass visit:fail:not_sent"},
		{"policy violation without a blocked reason", `{"page":{"status":200},"scripts":[{"url":"https://js.ciphera.net/script.js","status":0}],"read":{"tags":[{"src":"https://js.ciphera.net/script.js"}],"violations":[{"blockedURI":"https://js.ciphera.net/script.js"}]}}`,
			"page:pass tag:pass script:fail:blocked_csp visit:skipped"},
	}
	for _, c := range cases {
		if got := summary(Evaluate(ev(t, c.raw), "example.com", "")); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// TestUnansweredIsNoAnswerNotAnErrorStatus (R90, 10-12-2026): the evidence of an address that gave no answer (no name,
// no connection, no TLS session) is told from a page that answered, with any status, or failed after it answered.
//
// MUTATION CHECK: count a page status with the error and the 404 case goes red; drop the certificate prefix and its case
// goes red.
func TestUnansweredIsNoAnswerNotAnErrorStatus(t *testing.T) {
	page := func(status int, reason string) Evidence {
		var ev Evidence
		ev.Page.Status, ev.Page.Error = status, reason
		return ev
	}
	for _, tc := range []struct {
		ev   Evidence
		want bool
	}{
		{page(0, "net::ERR_NAME_NOT_RESOLVED"), true},
		{page(0, "net::ERR_CONNECTION_REFUSED"), true},
		{page(0, "net::ERR_CONNECTION_TIMED_OUT"), true},
		{page(0, "net::ERR_CERT_COMMON_NAME_INVALID"), true},
		{page(0, "net::ERR_SSL_PROTOCOL_ERROR"), true},
		{page(404, ""), false},
		{page(503, ""), false},
		{page(0, "net::ERR_TOO_MANY_REDIRECTS"), false},
		{page(0, "net::ERR_ABORTED"), false},
		{page(0, ""), false},
	} {
		if got := Unanswered(tc.ev); got != tc.want {
			t.Errorf("Unanswered(status %d, %q) = %v, want %v", tc.ev.Page.Status, tc.ev.Page.Error, got, tc.want)
		}
	}
}

// keyedEvidence is a page on finalURL whose tag and visit name oldDomain and carry key.
func keyedEvidence(t *testing.T, finalURL, oldDomain, key string) Evidence {
	t.Helper()
	ev, err := Parse([]byte(`{"page":{"status":200,"ms":80,"error":null},
		"scripts":[{"url":"https://js.ciphera.net/script.js","status":200,"blockedReason":null,"error":null}],
		"sends":[{"kind":"event","method":"POST","parsed":true,"domain":"` + oldDomain + `","siteKey":"` + key + `","pageview":true}],
		"read":{"finalUrl":"` + finalURL + `","tags":[{"src":"https://js.ciphera.net/script.js","domain":"` + oldDomain + `","siteKey":"` + key + `"}],
		"pulseConfig":false,"violations":[]}}`))
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// TestASiteKeyMakesATagNamingAnOldAddressThisSitesTag (R92, 10-12-2026): a tag pasted before the site's address was
// changed names the old address, and the check read it as another site's ("wrong_domain"). A tag and a visit that carry
// this site's key are this site's, whatever address they name, on a page inside the site's own tree, as ingest counts
// such a visit (its rule 2). Another site's key, no key, or a page that ended outside the tree are judged by the
// address as before.
//
// MUTATION CHECK: drop the key test from the tag step and the first case fails on the tag; from the visit step and it
// fails on the visit; drop the tree condition and the page-elsewhere case passes.
func TestASiteKeyMakesATagNamingAnOldAddressThisSitesTag(t *testing.T) {
	const key = "0123456789abcdef"
	for _, tc := range []struct {
		name    string
		ev      Evidence
		siteKey string
		want    string
		passed  bool
	}{
		{"this site's key, an old address", keyedEvidence(t, "https://www.example.com/", "old.example", key), key, "page:pass tag:pass script:pass visit:pass", true},
		{"the key in capitals", keyedEvidence(t, "https://example.com/", "old.example", "0123456789ABCDEF"), key, "page:pass tag:pass script:pass visit:pass", true},
		{"another site's key", keyedEvidence(t, "https://example.com/", "old.example", "ffffffffffffffff"), key, "page:pass tag:fail:wrong_domain script:skipped visit:skipped", false},
		{"a site with no key", keyedEvidence(t, "https://example.com/", "old.example", key), "", "page:pass tag:fail:wrong_domain script:skipped visit:skipped", false},
		{"the page ended on another site", keyedEvidence(t, "https://elsewhere.example/", "old.example", key), key, "page:pass tag:fail:wrong_domain script:skipped visit:skipped", false},
	} {
		r := Evaluate(tc.ev, "example.com", tc.siteKey)
		if got := summary(r); got != tc.want || r.Passed != tc.passed {
			t.Errorf("%s: %s (passed %v), want %s (passed %v)", tc.name, got, r.Passed, tc.want, tc.passed)
		}
	}
}
