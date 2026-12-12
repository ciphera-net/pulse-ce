package botfilter

import (
	"net/netip"
	"testing"
)

func TestEveryRuleJudgesAtOneMomentAtLeast(t *testing.T) {
	for _, r := range Rules {
		if !r.AtArrival() && !r.AfterVisit() {
			t.Errorf("%s judges neither as a request arrives nor once a visit is over", r)
		}
	}
	if None.AtArrival() || None.AfterVisit() {
		t.Error("None is not a rule")
	}
	// The two that read the user agent cannot judge a stored visit: it is not stored.
	for _, r := range []Rule{KnownBot, Automation} {
		if r.AfterVisit() {
			t.Errorf("%s reads the user agent, which is not stored", r)
		}
	}
}

// RequestRules is what CheckRequest returns: each rule in it is returned for some request, and a request that
// matches nothing returns None.
func TestRequestRulesAreWhatCheckRequestReturns(t *testing.T) {
	l, err := LoadLists("")
	if err != nil {
		t.Fatal(err)
	}
	person := Request{
		UserAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36",
		IP:        netip.MustParseAddr("81.82.83.84"),
		Device:    Device{Browser: "Chrome", OS: "macOS", Type: "desktop", ViewportW: 1512, ViewportH: 860, Language: "nl-BE", Timezone: "Europe/Brussels", Country: "BE"},
		At:        winter,
	}
	edits := map[Rule]func(*Request){
		KnownBot:         func(r *Request) { r.UserAgent = "" },
		Automation:       func(r *Request) { r.UserAgent = person.UserAgent + " Cypress/13.6.0" }, // not on the crawler list, which matches first
		Datacenter:       func(r *Request) { r.IP = netip.MustParseAddr("3.0.0.10") },
		ImpossibleDevice: func(r *Request) { r.Device.Language = "en-US@posix" },
	}
	if len(edits) != len(RequestRules) {
		t.Fatalf("RequestRules has %d rules, the cases %d", len(RequestRules), len(edits))
	}
	for _, rule := range RequestRules {
		edit, ok := edits[rule]
		if !ok {
			t.Fatalf("no case for request rule %s", rule)
		}
		r := person
		edit(&r)
		if got := l.CheckRequest(r); got != rule {
			t.Errorf("%s: CheckRequest returned %q", rule, got)
		}
		if !rule.AtArrival() {
			t.Errorf("%s: AtArrival is false", rule)
		}
	}
	for _, rule := range Rules {
		if _, ok := edits[rule]; !ok && rule.AtArrival() {
			t.Errorf("%s says it judges at arrival, and CheckRequest never applies it", rule)
		}
	}
	if got := l.CheckRequest(person); got != None {
		t.Errorf("a person: got %q", got)
	}
}
