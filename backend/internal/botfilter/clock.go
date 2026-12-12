package botfilter

import (
	_ "embed"
	"strings"
	"sync"
	"time"

	// * The IANA database is embedded so the package answers the same everywhere, with or without
	// * /usr/share/zoneinfo in the image, and so a published copy of this package needs nothing from
	// * the host.
	_ "time/tzdata"
)

// zone.tab maps every country to the IANA zones used in it (public domain, IANA tzdata).
//
//go:embed lists/zone.tab
var zoneTab string

var (
	countryZonesOnce sync.Once
	countryZones     map[string][]*time.Location
	// zoneCountries maps a zone NAME in zone.tab to the countries that use it.
	zoneCountries map[string]map[string]bool
)

func loadCountryZones() {
	countryZones = map[string][]*time.Location{}
	zoneCountries = map[string]map[string]bool{}
	for _, line := range strings.Split(zoneTab, "\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 3 {
			continue
		}
		name := strings.TrimSpace(f[2])
		for _, cc := range strings.Split(f[0], ",") {
			if zoneCountries[name] == nil {
				zoneCountries[name] = map[string]bool{}
			}
			zoneCountries[name][cc] = true
		}
		loc, err := time.LoadLocation(name)
		if err != nil {
			continue
		}
		countryZones[f[0]] = append(countryZones[f[0]], loc)
	}
}

// utcFamily are the names a browser reports when it has no local clock: a server, a container, or a
// fingerprinting-resistant browser. ICU says "Etc/Unknown" when it cannot read the host's zone.
var utcFamily = map[string]bool{
	"UTC": true, "Etc/UTC": true, "Etc/UCT": true, "UCT": true, "Etc/Universal": true, "Universal": true,
	"Etc/Zulu": true, "Zulu": true, "GMT": true, "Etc/GMT": true, "Etc/GMT0": true, "Etc/GMT+0": true,
	"Etc/GMT-0": true, "GMT0": true, "Etc/Greenwich": true, "Greenwich": true, "Etc/Unknown": true,
}

// IsUTCClock reports whether a browser timezone name is a UTC alias rather than a place.
func IsUTCClock(tz string) bool { return utcFamily[tz] }

// geckoFamily reports whether a browser is built on Firefox. Firefox with resist-fingerprinting
// (Tor Browser, Mullvad Browser, LibreWolf by default) reports UTC whatever the real clock is, so for
// those browsers a UTC clock says nothing about the machine and is never held against the visit.
func geckoFamily(browser string) bool {
	// * Tor Browser and Mullvad Browser send a Firefox user agent, so they arrive here as "Firefox".
	b := strings.ToLower(browser)
	return strings.Contains(b, "firefox") || strings.Contains(b, "librewolf") || strings.Contains(b, "waterfox")
}

// resistFingerprintingZone is the clock zone resist-fingerprinting reports today in place of UTC: a real-world zone
// on UTC all year, which anti-bot systems block less than "UTC" (Tor Browser's change, from Mozilla's
// resist-fingerprinting code). Measured 29-11-2026: Firefox on Linux, a 1400x900 window, en-US and this zone, from
// Germany and the Netherlands, held twice by clock_mismatch, one after 365 s and a 98% scroll with proven input.
const resistFingerprintingZone = "Atlantic/Reykjavik"

// spoofedClock reports whether a clock zone is the one a fingerprinting-resistant Firefox-family browser reports
// whatever the machine's real clock is: a UTC alias, or resistFingerprintingZone. Such a clock says nothing about
// the machine, so no clock rule holds it against a visit.
func spoofedClock(tz, browser string) bool {
	return geckoFamily(browser) && (IsUTCClock(tz) || tz == resistFingerprintingZone)
}

// ClockAgreesWithCountry is the clock rule's comparison, for a caller outside the filter that must produce
// traffic the rule lets through (the demo site's generator and its test).
func ClockAgreesWithCountry(tz, country, browser string, at time.Time) (agrees, known bool) {
	return clockAgreesWithCountry(tz, country, browser, at)
}

// clockAgreesWithCountry compares the browser's UTC offset at a moment with the offsets the
// visitor's country uses at that moment. It compares OFFSETS, never zone names: Windows reports one
// representative zone per offset (Vietnam's PCs say Asia/Bangkok), and both are UTC+7.
//
// known is false when there is nothing to compare: an unknown or unparseable timezone or country, or
// a fingerprinting-resistant browser's spoofed clock that disagrees (see spoofedClock).
func clockAgreesWithCountry(tz, country, browser string, at time.Time) (agrees, known bool) {
	if tz == "" || country == "" || at.IsZero() {
		return false, false
	}
	countryZonesOnce.Do(loadCountryZones)
	zones := countryZones[strings.ToUpper(country)]
	if len(zones) == 0 {
		return false, false
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return false, false
	}
	_, offset := at.In(loc).Zone()
	for _, z := range zones {
		if _, o := at.In(z).Zone(); o == offset {
			return true, true
		}
	}
	// * A spoofed clock agrees when the country happens to use its offset (an Icelander on Firefox), and says
	// * nothing when it does not: it is never held against the visit.
	if spoofedClock(tz, browser) {
		return false, false
	}
	return false, true
}

// zoneUsedIn reports whether the clock zone tz is one of the zones the visitor's country uses, by NAME
// (zone.tab). known is false when either is empty or the zone is not in zone.tab (an old alias such as
// Asia/Calcutta, a UTC name, Etc/...): a zone it cannot place says nothing. Windows reports one zone per
// offset (see clockAgreesWithCountry), so a person's browser can name a neighbouring country's zone; a
// foreign zone NAME is weak evidence and is only ever used beside a second signal (SquareWindowForeignClock).
func zoneUsedIn(tz, country string) (used, known bool) {
	if tz == "" || country == "" {
		return false, false
	}
	countryZonesOnce.Do(loadCountryZones)
	countries, ok := zoneCountries[tz]
	if !ok {
		return false, false
	}
	return countries[strings.ToUpper(country)], true
}
