package botfilter

import "testing"

// Rule 8, no_input_navigation: a desktop visit that reached a second page while no page of it saw a
// pointer, a key or a touch, filtered only when its tracker reported the input bits at all (or every page
// stayed silent). Since 07-12-2026 another event no longer keeps such a visit: with no input at all, the
// event was the page's own (a 404, a redirect's click). The bot it exists for (25-11-2026, design §11): Direct on the home page, one
// more page 1-30 s later, no click, no scroll, desktop Chrome on Windows, a matching clock.
func TestNoInputNavigation(t *testing.T) {
	desktop := Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1920, ViewportH: 1080,
		Language: "en-US", Timezone: "America/New_York", Country: "US"}
	phone := desktop
	phone.Type, phone.OS, phone.ViewportW, phone.ViewportH = "mobile", "iOS", 390, 844
	bot := Visit{Device: desktop, Start: winter, Pageviews: 2, EngagedSeconds: 12, InputReported: true}

	cases := []struct {
		name string
		v    func(Visit) Visit
		want Rule
	}{
		{"the clickless bot", func(v Visit) Visit { return v }, NoInputNavigation},
		{"three pages, still no input", func(v Visit) Visit { v.Pageviews = 3; return v }, NoInputNavigation},
		{"a person who touched the mouse", func(v Visit) Visit { v.InputSeen = true; return v }, None},
		{"an older script: input unknown, never none", func(v Visit) Visit { v.InputReported = false; return v }, None},
		{"a phone behaves differently (D2)", func(v Visit) Visit { v.Device = phone; return v }, None},
		{"another event without any input: held", func(v Visit) Visit { v.Events = 1; return v }, NoInputNavigation},
		{"another event with input: counted", func(v Visit) Visit { v.Events, v.InputSeen = 1, true; return v }, None},
		{"another event on an older script: input unknown", func(v Visit) Visit { v.Events, v.InputReported = 1, false; return v }, None},
		{"one page is another rule's question", func(v Visit) Visit { v.Pageviews = 1; v.EngagedSeconds = 0; return v }, NoSignOfLife},
		{"a scroll without input is still no input", func(v Visit) Visit { v.MaxScroll = 40; return v }, NoInputNavigation},
		// * Silent pages: no report at all, from any script. A page that saw input always reports (the
		// * tracker's proof-of-engagement gate), so silence on every page is no input on any.
		{"every page silent, any script", func(v Visit) Visit { v.InputReported = false; v.EngagedSeconds = 0; return v }, NoInputNavigation},
		{"silent, but a pageview carried input", func(v Visit) Visit {
			v.InputReported, v.EngagedSeconds, v.InputSeen = false, 0, true
			return v
		}, None},
		{"an older script's scroll is a report", func(v Visit) Visit {
			v.InputReported, v.EngagedSeconds, v.MaxScroll = false, 0, 25
			return v
		}, None},
		{"silent on a phone (D2)", func(v Visit) Visit {
			v.InputReported, v.EngagedSeconds, v.Device = false, 0, phone
			return v
		}, None},
	}
	for _, tc := range cases {
		if got := CheckVisit(tc.v(bot)); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	if RuleForVerdictID(NoInputNavigation.VerdictID()) != NoInputNavigation || !NoInputNavigation.Valid() {
		t.Fatal("no_input_navigation is not in Rules: its holds would not be recognised as the bot filter's")
	}
}
