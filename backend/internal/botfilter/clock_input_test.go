package botfilter

import (
	"testing"
	"time"
)

// The three changes of 29-11-2026 (an internal note): the clock that
// resist-fingerprinting reports is never compared, a one-page visit with input the script could prove is never
// held for its clock, and a scroll without input on a tracker that reports input is no sign of life for
// repeated_fingerprint. The shapes are the ones measured that day.

// spoofedClock: Tor Browser, Mullvad Browser and Firefox with resist-fingerprinting report Atlantic/Reykjavik (or
// UTC) whatever the machine's clock is, so it is never held against a visit; it still agrees where the country
// uses that offset. Only the Firefox family gets the exemption.
func TestSpoofedClockIsNeverHeldAgainst(t *testing.T) {
	cases := []struct {
		name                  string
		tz, country, browser  string
		wantAgrees, wantKnown bool
	}{
		{"Firefox's resist-fingerprinting zone from Germany says nothing", "Atlantic/Reykjavik", "DE", "Firefox", false, false},
		{"from the Netherlands neither", "Atlantic/Reykjavik", "NL", "Firefox", false, false},
		{"LibreWolf the same", "Atlantic/Reykjavik", "DE", "LibreWolf", false, false},
		{"Firefox's UTC as before", "UTC", "DE", "Firefox", false, false},
		{"Chrome with a Reykjavik clock in Germany is compared", "Atlantic/Reykjavik", "DE", "Chrome", false, true},
		{"Reykjavik in Iceland agrees", "Atlantic/Reykjavik", "IS", "Chrome", true, true},
		{"an Icelander on Firefox agrees too", "Atlantic/Reykjavik", "IS", "Firefox", true, true},
		{"Firefox's UTC in the UK in winter agrees", "UTC", "GB", "Firefox", true, true},
		{"Firefox with a real foreign zone is compared", "Asia/Shanghai", "DE", "Firefox", false, true},
	}
	for _, c := range cases {
		agrees, known := clockAgreesWithCountry(c.tz, c.country, c.browser, winter)
		if agrees != c.wantAgrees || known != c.wantKnown {
			t.Errorf("%s: got agrees=%v known=%v, want %v %v", c.name, agrees, known, c.wantAgrees, c.wantKnown)
		}
	}

	// * The two readers of 29-11: Firefox on Linux, a 1400x900 window, en-US, Reykjavik, one page.
	reader := Visit{Device: Device{Browser: "Firefox", OS: "Linux", Type: "desktop", ViewportW: 1400, ViewportH: 900,
		Language: "en-US", Timezone: "Atlantic/Reykjavik", Country: "DE"},
		Start: winter, Pageviews: 1, EngagedSeconds: 8, MaxScroll: 20}
	if got := CheckVisit(reader); got != None {
		t.Errorf("resist-fingerprinting reader with no input report: got %q, want none", got)
	}
	// * A letterboxed window can be nearly square (multiples of 200 x 100): the square-window rule does not compare
	// * the spoofed zone either.
	square := reader
	square.Device.ViewportW, square.Device.ViewportH = 1000, 900
	if got := CheckVisit(square); got != None {
		t.Errorf("resist-fingerprinting in a 1000x900 window: got %q, want none", got)
	}
	square.Device.Browser = "Chrome"
	if got := CheckVisit(square); got != ClockMismatch {
		t.Errorf("Chrome with a Reykjavik clock in Germany: got %q, want clock_mismatch", got)
	}
	// * The exemption is not a pass: a lifeless visit is still lifeless.
	lifeless := reader
	lifeless.EngagedSeconds, lifeless.MaxScroll = 0, 0
	if got := CheckVisit(lifeless); got != NoSignOfLife {
		t.Errorf("lifeless resist-fingerprinting visit: got %q, want no_sign_of_life", got)
	}
}

// clock_mismatch keeps a one-page visit that showed a person: input the script could prove, from a window with a
// browser around it on a system other than Linux, or with a scroll, an event or a minute on the page. The VPN users
// of 29-11 (a Kabul clock through Frankfurt for 225 s, a Shanghai clock through the US that copied text) are kept;
// the DevTools fleet of 26-27 November (input, 10-36 s, no scroll, a 1920x1080 window) is not. Since 03-12-2026
// input alone keeps the rest: a phone touched once, and a desktop visit of zero seconds.
func TestClockMismatchKeepsProvenInput(t *testing.T) {
	vpn := Visit{Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 2048, ViewportH: 1111,
		Language: "en-US", Timezone: "Asia/Kabul", Country: "DE"},
		Start: winter, Pageviews: 1, EngagedSeconds: 225, InputReported: true}
	fleet := Visit{Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1920, ViewportH: 1080,
		Language: "en-US", Timezone: "America/Los_Angeles", Country: "ES"},
		Start: winter, Pageviews: 1, EngagedSeconds: 29, InputReported: true, InputSeen: true}
	cases := []struct {
		name string
		base Visit
		edit func(Visit) Visit
		want Rule
	}{
		{"no input in its reports: held for the clock", vpn, func(v Visit) Visit { return v }, ClockMismatch},
		{"input and 225 s on the page: counted", vpn, func(v Visit) Visit { v.InputSeen = true; return v }, None},
		{"bit 1 on an older script proves nothing: held", vpn, func(v Visit) Visit {
			v.InputReported, v.InputSeen = false, true
			return v
		}, ClockMismatch},
		{"the DevTools fleet: input, 29 s, no scroll, no event: held", fleet, func(v Visit) Visit { return v }, ClockMismatch},
		{"input and a scroll: counted", fleet, func(v Visit) Visit { v.MaxScroll = 24; return v }, None},
		{"input and an event (copied text): counted", fleet, func(v Visit) Visit { v.Events = 2; return v }, None},
		{"input and 59 s: held", fleet, func(v Visit) Visit { v.EngagedSeconds = 59; return v }, ClockMismatch},
		{"a scroll without input: held", fleet, func(v Visit) Visit { v.InputSeen, v.MaxScroll = false, 24; return v }, ClockMismatch},
		{"a short phone visit with a foreign clock: held", vpn, func(v Visit) Visit {
			v.Device.Type, v.Device.OS, v.EngagedSeconds = "mobile", "Android", 3
			return v
		}, ClockMismatch},
		{"the same phone with only a touch: counted", vpn, func(v Visit) Visit {
			v.Device.Type, v.Device.OS, v.EngagedSeconds, v.InputSeen = "mobile", "Android", 3, true
			return v
		}, None},
		{"the same phone with a touch and an event: counted", vpn, func(v Visit) Visit {
			v.Device.Type, v.Device.OS, v.EngagedSeconds, v.InputSeen, v.Events = "mobile", "Android", 3, true, 1
			return v
		}, None},
		{"input saves a desktop visit of zero seconds", vpn, func(v Visit) Visit {
			v.EngagedSeconds, v.InputSeen = 0, true
			return v
		}, None},
		{"zero seconds without input: lifeless", vpn, func(v Visit) Visit { v.EngagedSeconds = 0; return v }, NoSignOfLife},
	}
	for _, c := range cases {
		if got := CheckVisit(c.edit(c.base)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// repeated_fingerprint: the crawler family of 28-11 on one site (1280x1200, a Shanghai clock from Chinese
// addresses, 4 s, a quarter of its visits scrolled by script, no input on any) is a lifeless group.
func TestRepeatedFingerprintIgnoresScriptedScroll(t *testing.T) {
	at := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	crawler := Visit{Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1280, ViewportH: 1200,
		Language: "en-US", Timezone: "Asia/Shanghai", Country: "CN"},
		Start: at, Pageviews: 1, EngagedSeconds: 4, InputReported: true}
	group := func(edit func(i int, v Visit) Visit) []Visit {
		var day []Visit
		for i := 0; i < 37; i++ {
			day = append(day, edit(i, crawler))
		}
		return day
	}
	all := func(rs []Rule, want Rule) bool {
		for _, r := range rs {
			if r != want {
				return false
			}
		}
		return true
	}
	scripted := group(func(i int, v Visit) Visit {
		if i%4 == 0 {
			v.MaxScroll = 100
		}
		return v
	})
	if !all(CheckDay(scripted), RepeatedFingerprint) {
		t.Error("37 visits, a quarter scrolled by script and none with input: the group must be filtered")
	}
	// * The scroll counts when a person made it: two of 37 with input are 5.4%, a real population.
	people := group(func(i int, v Visit) Visit {
		if i < 2 {
			v.MaxScroll, v.InputSeen = 60, true
		}
		return v
	})
	if !all(CheckDay(people), None) {
		t.Error("two visits with input that scrolled must release the group")
	}
	// * An older script cannot prove a scroll was a script's: it still counts as life.
	older := group(func(i int, v Visit) Visit {
		v.InputReported = false
		if i%4 == 0 {
			v.MaxScroll = 100
		}
		return v
	})
	if !all(CheckDay(older), None) {
		t.Error("scrolls on an older script must still count as life")
	}
}
