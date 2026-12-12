package botfilter

import (
	"testing"
	"time"
)

// The one-page wait, a branch of no_sign_of_life: a computer opens one page, keeps it open a few seconds without
// any input the browser made, never scrolls, sends no other event and leaves, from a browser that lists one
// language or from an address with no city. The shapes come from the measurements of 02-12-2026: the 1920x947 New
// York crawler (one language, four seconds); a fleet that lists several languages from addresses with no city; and
// the people it must leave alone, the quick bounces from a search engine or a social site, and readers whose
// browser lists several languages from an address with a city.
func TestOnePageWait(t *testing.T) {
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	desktop := Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1920, ViewportH: 947,
		Language: "en-US", Timezone: "America/New_York", Country: "US"}
	bot := Visit{Device: desktop, Start: at, Pageviews: 1, EngagedSeconds: 4, InputReported: true, Channel: "Direct"}

	cases := []struct {
		name string
		edit func(Visit) Visit
		want Rule
	}{
		{"the crawler that waits four seconds", func(v Visit) Visit { return v }, NoSignOfLife},
		{"several languages, from an address with no city", func(v Visit) Visit { v.SeveralLanguages, v.NoCity = true, true; return v }, NoSignOfLife},
		{"several languages and a city: a reader's setup", func(v Visit) Visit { v.SeveralLanguages = true; return v }, None},
		{"one language and no city", func(v Visit) Visit { v.NoCity = true; return v }, NoSignOfLife},
		{"three seconds", func(v Visit) Visit { v.EngagedSeconds = 3; return v }, NoSignOfLife},
		{"two seconds: held since 07-12-2026", func(v Visit) Visit { v.EngagedSeconds = 2; return v }, NoSignOfLife},
		{"one second is the shortest wait", func(v Visit) Visit { v.EngagedSeconds = 1; return v }, NoSignOfLife},
		{"one second, several languages and a city: left alone", func(v Visit) Visit {
			v.EngagedSeconds, v.SeveralLanguages = 1, true
			return v
		}, None},
		{"just under a minute", func(v Visit) Visit { v.EngagedSeconds = 59; return v }, NoSignOfLife},
		{"a minute on the page is reading", func(v Visit) Visit { v.EngagedSeconds = 60; return v }, None},
		{"a person who touched the mouse", func(v Visit) Visit { v.InputSeen = true; return v }, None},
		{"an older script: input unknown, never none", func(v Visit) Visit { v.InputReported = false; return v }, None},
		{"a scroll", func(v Visit) Visit { v.MaxScroll = 30; return v }, None},
		{"another event without any input: the page's own, held", func(v Visit) Visit { v.Events = 1; return v }, NoSignOfLife},
		{"another event with input", func(v Visit) Visit { v.Events, v.InputSeen = 1, true; return v }, None},
		{"a second page is rule 8's question", func(v Visit) Visit { v.Pageviews = 2; return v }, NoInputNavigation},
		{"a phone behaves differently (D2)", func(v Visit) Visit {
			v.Device.Type, v.Device.OS, v.Device.ViewportW, v.Device.ViewportH = "mobile", "iOS", 390, 844
			return v
		}, None},
		{"from a search engine", func(v Visit) Visit { v.Channel = "Organic Search"; return v }, None},
		{"from a search advert", func(v Visit) Visit { v.Channel = "Paid Search"; return v }, None},
		{"from a social site", func(v Visit) Visit { v.Channel = "Organic Social"; return v }, None},
		{"from a social advert", func(v Visit) Visit { v.Channel = "Paid Social"; return v }, None},
		{"from a video site", func(v Visit) Visit { v.Channel = "Organic Video"; return v }, None},
		{"a link on another site", func(v Visit) Visit { v.Channel = "Referral"; return v }, NoSignOfLife},
		{"a link in an AI assistant", func(v Visit) Visit { v.Channel = "AI"; return v }, NoSignOfLife},
		{"a link in an email, which link scanners open", func(v Visit) Visit { v.Channel = "Email"; return v }, NoSignOfLife},
		{"arrival unknown: the read did not carry it", func(v Visit) Visit { v.Channel = ""; return v }, None},
		{"arrival unknown: the site keeps no referrers", func(v Visit) Visit { v.Channel = "Unknown"; return v }, None},
		// * The test of zero seconds is unchanged: a page with no engaged second is lifeless from anywhere, and
		// * whatever its script reported.
		{"not one second, from a search engine", func(v Visit) Visit { v.EngagedSeconds, v.Channel = 0, "Organic Search"; return v }, NoSignOfLife},
		{"not one second, on an older script", func(v Visit) Visit { v.EngagedSeconds, v.InputReported = 0, false; return v }, NoSignOfLife},
		{"not one second, several languages and a city", func(v Visit) Visit { v.EngagedSeconds, v.SeveralLanguages = 0, true; return v }, NoSignOfLife},
	}
	for _, c := range cases {
		if got := CheckVisit(c.edit(bot)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// * The wait shows no sign of life to repeated_fingerprint either, as before: under ten engaged seconds.
	if bot.Alive() {
		t.Error("the crawler that waits four seconds must not count as alive")
	}
}
