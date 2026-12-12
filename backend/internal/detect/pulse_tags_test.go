package detect

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// The script check on a homepage's HTML: which tags are Pulse's, what each names, and whether it carries a site key.
//
// MUST FAIL ON: another vendor's tag with a data-domain read as Pulse's (Plausible's tag has one too); a versioned or
// protocol-relative Pulse tag missed; a key of another shape kept; an unbounded number of tags or an unbounded
// data-domain handed on; a tag without data-domain read as naming nothing rather than the page's own host.
func TestPulseTags(t *testing.T) {
	long := strings.Repeat("a", 400) + ".com"
	for _, c := range []struct {
		name, page string
		want       []PulseTag
	}{
		{"none", `<html><head><script src="/app.js"></script></head></html>`, nil},
		{"the universal tag", `<head><script defer data-domain="example.com" src="https://js.ciphera.net/script.js"></script></head>`,
			[]PulseTag{{Domain: "example.com", HasDomain: true}}},
		{"with the site key", `<script defer data-domain="example.com" data-site-key="0123456789abcdef" src="https://js.ciphera.net/script.js"></script>`,
			[]PulseTag{{Domain: "example.com", HasDomain: true, SiteKey: "0123456789abcdef"}}},
		{"a key of another shape is no key", `<script data-site-key="0123456789ABCDEF" src="https://js.ciphera.net/script.js"></script>`,
			[]PulseTag{{}}},
		{"no data-domain: the page's own host", `<script defer src="https://js.ciphera.net/script.js"></script>`,
			[]PulseTag{{}}},
		{"a versioned copy, protocol-relative, a query, capitals", `<SCRIPT DATA-DOMAIN="Example.org" SRC="//JS.ciphera.net/v1.7.0/script.js?x=1"></SCRIPT>`,
			[]PulseTag{{Domain: "Example.org", HasDomain: true}}},
		{"another vendor's tag with a data-domain", `<script defer data-domain="example.com" src="https://plausible.io/js/script.js"></script>`, nil},
		{"the interactions add-on is not the tracker", `<script defer src="https://js.ciphera.net/script.interactions.js"></script>`, nil},
		{"a look-alike host", `<script data-domain="x.com" src="https://js.ciphera.net.evil.io/script.js"></script>`, nil},
		{"plain http is not the tag's address", `<script data-domain="x.com" src="http://js.ciphera.net/script.js"></script>`, nil},
		{"a script's text is not a tag", `<script>var t = '<script data-domain="x.com" src="https://js.ciphera.net/script.js"><\/script>'</script>`, nil},
		{"an unbounded data-domain is cut", `<script data-domain="` + long + `" src="https://js.ciphera.net/script.js"></script>`,
			[]PulseTag{{Domain: long[:maxTagDomain], HasDomain: true}}},
		{"two tags, in order", `<script data-domain="a.example" src="https://js.ciphera.net/script.js"></script><script data-domain="b.example" src="https://js.ciphera.net/script.js"></script>`,
			[]PulseTag{{Domain: "a.example", HasDomain: true}, {Domain: "b.example", HasDomain: true}}},
	} {
		if got := PulseTags(c.page); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
	many := strings.Repeat(`<script data-domain="x.example" src="https://js.ciphera.net/script.js"></script>`, 20)
	if got := PulseTags(many); len(got) != maxPulseTags {
		t.Errorf("20 tags: %d read, want %d", len(got), maxPulseTags)
	}
}

// The look reads the tags and the challenge from the answer it already has.
func TestLookupReadsTheTagsAndTheChallenge(t *testing.T) {
	site, err := lookupOnServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><script defer data-domain="example.org" src="https://js.ciphera.net/script.js"></script></head></html>`))
	})
	if err != nil {
		t.Fatal(err)
	}
	if site.Challenge || len(site.PulseTags) != 1 || site.PulseTags[0].Domain != "example.org" {
		t.Errorf("site = %+v", *site)
	}
	for _, status := range []int{403, 503} {
		site, err := lookupOnServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("cf-mitigated", "challenge")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`<html><head><title>Just a moment...</title><script data-domain="x.com" src="https://js.ciphera.net/script.js"></script></head></html>`))
		})
		if err != nil {
			t.Fatal(err)
		}
		if !site.Challenge || site.Status != status || site.PulseTags != nil {
			t.Errorf("challenge %d: site = %+v, want the challenge, its status and nothing read", status, *site)
		}
	}
	// * The control: an error page without the header is no challenge.
	site, err = lookupOnServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	if err != nil {
		t.Fatal(err)
	}
	if site.Challenge {
		t.Errorf("a 503 without the header reads as a challenge: %+v", *site)
	}
}
