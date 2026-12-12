package botfilter

import (
	"strings"
	"time"
)

// Device is what a visit says about the browser that made it. Every field is reported by the
// browser except Country, which comes from the client address. A zero value means unknown, and an
// unknown field never filters a visit.
type Device struct {
	Browser   string // parsed family, e.g. "Chrome", "Safari", "Firefox", "Edge"
	OS        string // parsed family, e.g. "Windows", "macOS", "iOS", "Android", "Linux"
	Type      string // "desktop", "mobile" or "tablet"
	ViewportW int    // window.innerWidth
	ViewportH int    // window.innerHeight
	Language  string // navigator.language, e.g. "en-US"
	Timezone  string // the browser's IANA timezone
	Country   string // ISO 3166-1 alpha-2 of the client address
}

// Desktop reports whether the device is a desktop or laptop.
func (d Device) Desktop() bool { return d.Type == "desktop" }

// squareWindow reports a browser window within 12% of square and at least 900 pixels each way. A person
// rarely has one (a snapped or resized window: 8 engaged visits in 30 days, all with their own
// country's clock, measured 26-11-2026), and it is the shape of the fixed-window crawler families
// (1280x1200, 1366x1366). Alone it is too weak to filter anything.
func (d Device) squareWindow() bool {
	w, h := d.ViewportW, d.ViewportH
	if w < 900 || h < 900 {
		return false
	}
	long, short := max(w, h), min(w, h)
	return float64(long-short)/float64(long) < 0.12
}

// tallWindow reports a browser window at least 1,850 pixels tall and at least 1.6 times as tall as it is
// wide. A person sees one only on a monitor turned on its side: the tallest such window in 30 days was
// 1072x1824, Chrome under its toolbars on a 1080x1920 portrait screen (28-11-2026), so the line sits just
// above it, and a window the full height of that screen (a kiosk) is over it. Over 30 days of stored visits
// (to 28-11-2026), 53 desktop visits had one, in 7 windows, every one a bot by inspection: a crawler
// family's 1050x1893, 1080x1920 kiosks, and screenshot sizes such as 1200x3000 and 1024x10000. A
// person at a portrait monitor still uses a mouse or a keyboard, which is why the rule also needs no input.
func (d Device) tallWindow() bool {
	w, h := d.ViewportW, d.ViewportH
	return w > 0 && h >= 1850 && float64(h) >= 1.6*float64(w)
}

// screenSizes are the most common desktop screen sizes, in the CSS pixels the system's scaling gives (1536x864 is a
// 1920x1080 screen at 125%).
var screenSizes = map[[2]int]bool{
	{1920, 1080}: true, {1366, 768}: true, {1536, 864}: true, {1440, 900}: true, {1280, 720}: true, {1600, 900}: true,
	{2560, 1440}: true, {1280, 800}: true, {1680, 1050}: true, {1280, 1024}: true, {1920, 1200}: true,
	{3840, 2160}: true, {1024, 768}: true, {2560, 1600}: true, {1360, 768}: true,
}

// screenSizedWindow reports a browser window exactly the size of a common screen: a page with no browser around it.
// A person's browser shows its tabs and toolbars above the page, so its window is shorter than the screen unless it
// is in full screen; a headless browser told a screen's size, or a kiosk, fills it. Measured 03-12-2026 over 30 days:
// 6 of 1,371 clearly human desktop visits (input, a scroll and 30 s or more) had one, against 2,547 of all 22,430
// desktop visits. Alone it holds nothing; it only keeps a visit from the exemptions a person's signs give.
func (d Device) screenSizedWindow() bool { return screenSizes[[2]int{d.ViewportW, d.ViewportH}] }

// linux reports a browser on desktop Linux, the system crawlers run their browsers on. People use it too, so it never
// holds a visit; it only keeps a visit from the exemptions a person's signs give (quickBounce, personShown): every
// visit those would have given back from Linux over 30 days was a crawler family's (measured 03-12-2026).
func (d Device) linux() bool { return d.OS == "Linux" }

// impossible reports whether the device claims something no real browser reports. Each check is a
// fact about browsers, not about one bot:
//
//   - a window of 10 px or less in either dimension (1x1 is a headless default);
//   - a POSIX locale ("en-US@posix"), which only a bare Linux environment produces;
//   - an iPhone or iPad wider than 1,400 px: the widest iPad reports 1,376 in landscape;
//   - a server clock (UTC) on a Chromium browser in a country that does not use UTC at that moment.
//     Firefox-family browsers are exempt: resist-fingerprinting reports UTC on purpose.
func (d Device) impossible(at time.Time) bool {
	if (d.ViewportW > 0 && d.ViewportW <= 10) || (d.ViewportH > 0 && d.ViewportH <= 10) {
		return true
	}
	if strings.Contains(strings.ToLower(d.Language), "@posix") {
		return true
	}
	if d.OS == "iOS" && d.ViewportW > 1400 {
		return true
	}
	if IsUTCClock(d.Timezone) && !geckoFamily(d.Browser) {
		if agrees, known := clockAgreesWithCountry("UTC", d.Country, "", at); known && !agrees {
			return true
		}
	}
	return false
}

// fingerprint is the exact identity repeated_fingerprint groups by. Every part is something the
// browser reports; the client address is not part of it.
type fingerprint struct {
	browser, os, typ string
	w, h             int
	language, tz     string
}

func (d Device) fingerprint() fingerprint {
	return fingerprint{d.Browser, d.OS, d.Type, d.ViewportW, d.ViewportH, d.Language, d.Timezone}
}
