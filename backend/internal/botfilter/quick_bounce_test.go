package botfilter

import "testing"

// The changes of 03-12-2026 (an internal note): no_sign_of_life never
// holds a visit with input the script could prove, its test of zero seconds leaves a person's quick bounce alone, the
// clock rule takes input alone as a person's from a window with a browser around it on a system other than Linux, and
// a phone that arrived from elsewhere is never held for its clock. The shapes are the ones measured that day.

// A quick bounce: one page closed within a second after arriving from a search engine, a social site, an advert, an
// email or another site, from a browser that lists several languages, in a window with a browser around it, not on
// Linux. Each sign removed holds it again.
func TestQuickBounceIsNotLifeless(t *testing.T) {
	bounce := Visit{Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1536, ViewportH: 695,
		Language: "es-ES", Timezone: "Europe/Madrid", Country: "ES"},
		Start: winter, Pageviews: 1, SeveralLanguages: true, Channel: "Organic Search"}
	cases := []struct {
		name string
		edit func(Visit) Visit
		want Rule
	}{
		{"from a search engine: counted", func(v Visit) Visit { return v }, None},
		{"from an advert on a social site: counted", func(v Visit) Visit { v.Channel = "Paid Social"; return v }, None},
		{"from an email: counted", func(v Visit) Visit { v.Channel = "Email"; return v }, None},
		{"from another site: counted", func(v Visit) Visit { v.Channel = "Referral"; return v }, None},
		{"no arrival: held", func(v Visit) Visit { v.Channel = "Direct"; return v }, NoSignOfLife},
		{"the read carried no arrival: held", func(v Visit) Visit { v.Channel = ""; return v }, NoSignOfLife},
		{"the site keeps no referrers: held", func(v Visit) Visit { v.Channel = "Unknown"; return v }, NoSignOfLife},
		{"one language: held", func(v Visit) Visit { v.SeveralLanguages = false; return v }, NoSignOfLife},
		{"a window exactly a screen's size: held", func(v Visit) Visit {
			v.Device.ViewportW, v.Device.ViewportH = 1366, 768
			return v
		}, NoSignOfLife},
		{"on Linux: held", func(v Visit) Visit { v.Device.OS = "Linux"; return v }, NoSignOfLife},
		{"a phone is never held by no_sign_of_life", func(v Visit) Visit {
			v.Device.Type, v.Device.OS, v.Channel = "mobile", "Android", "Direct"
			return v
		}, None},
	}
	for _, c := range cases {
		if got := CheckVisit(c.edit(bounce)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// Input the script could prove keeps a one-page desktop visit of zero seconds: a page closed within its first second
// sends its report only when it was touched. Bit 1 from an older script proves nothing.
func TestProvenInputIsNeverLifeless(t *testing.T) {
	reader := Visit{Device: Device{Browser: "Safari", OS: "macOS", Type: "desktop", ViewportW: 1439, ViewportH: 732,
		Language: "es-ES", Timezone: "Europe/Madrid", Country: "ES"},
		Start: winter, Pageviews: 1, Channel: "Direct", InputReported: true, InputSeen: true}
	if got := CheckVisit(reader); got != None {
		t.Errorf("zero seconds with proven input: got %q, want none", got)
	}
	older := reader
	older.InputReported = false
	if got := CheckVisit(older); got != NoSignOfLife {
		t.Errorf("zero seconds with bit 1 from an older script: got %q, want no_sign_of_life", got)
	}
	reported := reader
	reported.InputSeen = false
	if got := CheckVisit(reported); got != NoSignOfLife {
		t.Errorf("zero seconds, input reported and none seen: got %q, want no_sign_of_life", got)
	}
}

// The clock rule and input alone: the visitor of 30-11 to 03-12 (a Kabul clock in Turkey, a 2048x1111 window, input,
// 4-31 s, no scroll) is counted; the DevTools fleet's 1920x1080 window and the Linux fleet's 1919x992 window with a
// New York clock stay held.
func TestClockRuleTakesInputAlone(t *testing.T) {
	user := Visit{Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 2048, ViewportH: 1111,
		Language: "en-US", Timezone: "Asia/Kabul", Country: "TR"},
		Start: winter, Pageviews: 1, EngagedSeconds: 15, InputReported: true, InputSeen: true, Channel: "Direct",
		SeveralLanguages: true}
	cases := []struct {
		name string
		edit func(Visit) Visit
		want Rule
	}{
		{"input, 15 s, no scroll: counted", func(v Visit) Visit { return v }, None},
		{"no input: held", func(v Visit) Visit { v.InputSeen = false; return v }, ClockMismatch},
		{"a 1920x1080 window: held", func(v Visit) Visit {
			v.Device.ViewportW, v.Device.ViewportH = 1920, 1080
			return v
		}, ClockMismatch},
		{"on Linux in a 1919x992 window: held", func(v Visit) Visit {
			v.Device.OS, v.Device.ViewportW, v.Device.ViewportH, v.Device.Timezone, v.Device.Country =
				"Linux", 1919, 992, "America/New_York", "GB"
			return v
		}, ClockMismatch},
		{"a screen-sized window with a scroll: counted, as before", func(v Visit) Visit {
			v.Device.ViewportW, v.Device.ViewportH, v.MaxScroll = 1920, 1080, 30
			return v
		}, None},
	}
	for _, c := range cases {
		if got := CheckVisit(c.edit(user)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// A phone or tablet running iOS or Android that arrived from elsewhere is never held for its clock: people on a VPN
// clicked the adverts (a Russian iPhone with a Moscow clock in the Netherlands). One with no arrival, or a "phone"
// reporting Windows or Linux, is held as before.
func TestPhoneFromElsewhereKeepsItsClock(t *testing.T) {
	phone := Visit{Device: Device{Browser: "Safari", OS: "iOS", Type: "mobile", ViewportW: 393, ViewportH: 635,
		Language: "ru", Timezone: "Europe/Moscow", Country: "NL"},
		Start: winter, Pageviews: 1, Channel: "Paid Social"}
	cases := []struct {
		name string
		edit func(Visit) Visit
		want Rule
	}{
		{"an iPhone from an advert: counted", func(v Visit) Visit { return v }, None},
		{"an Android tablet from a social site: counted", func(v Visit) Visit {
			v.Device.OS, v.Device.Type, v.Channel = "Android", "tablet", "Organic Social"
			return v
		}, None},
		{"no arrival: held", func(v Visit) Visit { v.Channel = "Direct"; return v }, ClockMismatch},
		{"the read carried no arrival: held", func(v Visit) Visit { v.Channel = ""; return v }, ClockMismatch},
		{"a Windows phone screen from an advert: held", func(v Visit) Visit {
			v.Device.OS, v.Device.Browser, v.Device.ViewportW, v.Device.ViewportH = "Windows", "Chrome", 414, 896
			return v
		}, ClockMismatch},
		{"a Linux tablet from an advert: held", func(v Visit) Visit {
			v.Device.OS, v.Device.Type, v.Device.ViewportW, v.Device.ViewportH = "Linux", "tablet", 945, 972
			return v
		}, ClockMismatch},
		{"a computer reporting Android, from an advert: held", func(v Visit) Visit {
			v.Device.OS, v.Device.Type, v.Device.Browser = "Android", "desktop", "Chrome"
			v.Device.ViewportW, v.Device.ViewportH, v.EngagedSeconds = 1280, 657, 4
			return v
		}, ClockMismatch},
		{"a desktop from an advert: held", func(v Visit) Visit {
			v.Device.OS, v.Device.Type, v.Device.Browser = "macOS", "desktop", "Chrome"
			v.Device.ViewportW, v.Device.ViewportH, v.EngagedSeconds = 1710, 985, 4
			return v
		}, ClockMismatch},
	}
	for _, c := range cases {
		if got := CheckVisit(c.edit(phone)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
