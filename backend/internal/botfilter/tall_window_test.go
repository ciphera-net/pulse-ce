package botfilter

import (
	"testing"
	"time"
)

// tall_window_no_input: a window only a monitor turned on its side shows a person, on a computer, with no
// input the script could prove and no other event. The shapes come from the measurements of 28-11-2026: a
// crawler family with a 1050x1893 window and a Los Angeles clock (ordinary in the US, so the clock rules
// agree), 1080x1920 kiosks and screenshot sizes, and the tallest window a person showed, 1072x1824.
func TestTallWindowNoInput(t *testing.T) {
	at := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	crawler := Visit{Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1050, ViewportH: 1893,
		Language: "en-US", Timezone: "America/Los_Angeles", Country: "US"},
		Start: at, Pageviews: 1, EngagedSeconds: 12, MaxScroll: 100, InputReported: true}
	cases := []struct {
		name string
		edit func(Visit) Visit
		want Rule
	}{
		{"the crawler family: 1050x1893, engaged and scrolled, no input in its reports", func(v Visit) Visit { return v }, TallWindowNoInput},
		{"its visits on an older script: bit 1 set, but nothing could tell it from a page script's", func(v Visit) Visit {
			v.InputReported, v.InputSeen = false, true
			return v
		}, TallWindowNoInput},
		{"on an older script, engaged with no bit at all", func(v Visit) Visit { v.InputReported = false; return v }, TallWindowNoInput},
		{"a page that reported nothing", func(v Visit) Visit {
			v.InputReported, v.EngagedSeconds, v.MaxScroll = false, 0, 0
			return v
		}, NoSignOfLife},
		{"with input the script could prove", func(v Visit) Visit { v.InputSeen = true; return v }, None},
		{"with another event (a click the companion script recorded)", func(v Visit) Visit { v.Events = 1; return v }, None},
		{"a 1080x1920 kiosk, two pages", func(v Visit) Visit {
			v.Device.ViewportW, v.Device.ViewportH, v.Pageviews = 1080, 1920, 2
			return v
		}, NoInputNavigation},
		{"a 1080x1920 kiosk on one page", func(v Visit) Visit { v.Device.ViewportW, v.Device.ViewportH = 1080, 1920; return v }, TallWindowNoInput},
		{"a screenshot size", func(v Visit) Visit { v.Device.ViewportW, v.Device.ViewportH = 1024, 10000; return v }, TallWindowNoInput},
		{"Chrome on a 1080x1920 portrait monitor, under its toolbars", func(v Visit) Visit {
			v.Device.ViewportW, v.Device.ViewportH, v.Device.Timezone, v.Device.Country = 1072, 1824, "Europe/Paris", "FR"
			return v
		}, None},
		{"a 1440x2560 portrait monitor, with a mouse", func(v Visit) Visit {
			v.Device.ViewportW, v.Device.ViewportH, v.InputSeen = 1440, 2460, true
			return v
		}, None},
		{"tall but not 1.6 times its width", func(v Visit) Visit { v.Device.ViewportW, v.Device.ViewportH = 1200, 1900; return v }, None},
		{"an unknown width says nothing", func(v Visit) Visit { v.Device.ViewportW = 0; return v }, None},
		{"a phone is never judged by its window (D2)", func(v Visit) Visit {
			v.Device.Type, v.Device.OS, v.Device.Browser = "mobile", "Android", "Facebook"
			return v
		}, None},
		{"a tablet neither", func(v Visit) Visit { v.Device.Type, v.Device.OS = "tablet", "iOS"; return v }, None},
	}
	for _, c := range cases {
		if got := CheckVisit(c.edit(crawler)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// * Rule 10 reads one visit's own facts, so it holds the visit before it is over too.
	if got := CheckEarly(crawler); got != TallWindowNoInput || !TallWindowNoInput.Early() {
		t.Errorf("CheckEarly on rule 10's shape: got %q, want tall_window_no_input", got)
	}
	// * Stored visits (the replay, a pass over history) are judged by it too, after the request rules.
	if got := CheckStoredVisit(crawler, None); got != TallWindowNoInput {
		t.Errorf("CheckStoredVisit: got %q, want tall_window_no_input", got)
	}
	if RuleForVerdictID(TallWindowNoInput.VerdictID()) != TallWindowNoInput || !TallWindowNoInput.Valid() ||
		TallWindowNoInput.AtArrival() || !TallWindowNoInput.AfterVisit() {
		t.Fatal("tall_window_no_input must be a rule judged after the visit, with its own verdict id")
	}
	if Rules[len(Rules)-1] != TallWindowNoInput {
		t.Fatal("tall_window_no_input is last in Rules, so the rules before it keep their attribution")
	}
}
