package botfilter

import "testing"

// EarlyRules is what CheckEarly returns: each rule in it is returned for some visit still in progress, no other
// rule ever is, and CheckEarly is CheckVisit (repeated_fingerprint, which reads the whole day, is not in it).
func TestEarlyRulesAreWhatCheckEarlyReturns(t *testing.T) {
	visits := map[Rule]Visit{
		NoSignOfLife: desktopVisit(),
		ClockMismatch: {Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1536, ViewportH: 730,
			Language: "en-US", Timezone: "Asia/Shanghai", Country: "US"}, Start: winter, Pageviews: 1, EngagedSeconds: 70},
		NoInputNavigation: {Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1920, ViewportH: 1080,
			Language: "en-US", Timezone: "America/New_York", Country: "US"}, Start: winter, Pageviews: 2, EngagedSeconds: 12, InputReported: true},
		SquareWindowForeignClock: {Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1280, ViewportH: 1200,
			Language: "en-US", Timezone: "Asia/Shanghai", Country: "SG"}, Start: winter, Pageviews: 1, EngagedSeconds: 4, MaxScroll: 100},
		TallWindowNoInput: {Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1050, ViewportH: 1893,
			Language: "en-US", Timezone: "America/Los_Angeles", Country: "US"}, Start: winter, Pageviews: 1, EngagedSeconds: 12, MaxScroll: 100, InputReported: true},
	}
	if len(visits) != len(EarlyRules) {
		t.Fatalf("EarlyRules has %d rules, the cases %d", len(EarlyRules), len(visits))
	}
	for _, rule := range EarlyRules {
		v, ok := visits[rule]
		if !ok {
			t.Fatalf("no case for early rule %s", rule)
		}
		if got := CheckEarly(v); got != rule || got != CheckVisit(v) {
			t.Errorf("%s: CheckEarly returned %q", rule, got)
		}
		if !rule.Early() || !rule.AfterVisit() {
			t.Errorf("%s: an early rule must hold a stored visit", rule)
		}
	}
	for _, r := range Rules {
		if _, early := visits[r]; r.Early() != early {
			t.Errorf("%s: Early() is %v", r, r.Early())
		}
	}
	if None.Early() || RepeatedFingerprint.Early() {
		t.Error("None and repeated_fingerprint are not early rules")
	}
}
