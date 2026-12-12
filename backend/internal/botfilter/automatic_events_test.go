package botfilter

import "testing"

// The changes of 07-12-2026 (the bot filter's check of that day): an event on a page
// that saw no input at all keeps no visit, and the one-page wait starts at one second. The shapes are one crawler
// family's on one site: Windows, a US address and clock, no arrival, no input, a home page then a missing product
// page (its `404` event) or a redirect (its `outbound_click`).
func TestAutomaticEventsKeepNoVisit(t *testing.T) {
	desktop := Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1536, ViewportH: 730,
		Language: "en-US", Timezone: "America/New_York", Country: "US"}
	twoPages := Visit{Device: desktop, Start: winter, Pageviews: 2, Events: 1, EngagedSeconds: 12, InputReported: true,
		Channel: "Direct", SeveralLanguages: true}
	cases := []struct {
		name string
		v    Visit
		want Rule
	}{
		{"a home page, then a redirect's click, no input: held", twoPages, NoInputNavigation},
		{"the same with a click the browser made: counted", func() Visit { v := twoPages; v.InputSeen = true; return v }(), None},
		{"one page and its 404, no report at all: held", func() Visit {
			v := twoPages
			v.Pageviews, v.EngagedSeconds, v.InputReported = 1, 0, false
			return v
		}(), NoSignOfLife},
		{"one page and its 404 after a quick bounce from a search engine: counted", func() Visit {
			v := twoPages
			v.Pageviews, v.EngagedSeconds, v.InputReported, v.Channel = 1, 0, false, "Organic Search"
			return v
		}(), None},
		{"one page, an event and time on an older script: input unknown, counted", func() Visit {
			v := twoPages
			v.Pageviews, v.InputReported = 1, false
			return v
		}(), None},
		{"events with no page view are never judged", func() Visit {
			v := twoPages
			v.Pageviews, v.Events, v.EngagedSeconds, v.InputReported = 0, 8, 0, false
			return v
		}(), None},
	}
	for _, c := range cases {
		if got := CheckVisit(c.v); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
