package botfilter

import (
	"time"
)

// Visit is one visit's stored facts once it is over: everything the rules decided at the end of a
// visit need, and nothing else.
type Visit struct {
	Device Device
	// Start is the visit's first event, in UTC. The clock rules compare offsets at this moment.
	Start time.Time
	// Pageviews and Events count the visit's pageviews and its other events (clicks, custom events).
	Pageviews int
	Events    int
	// EngagedSeconds is the sum over the visit's pages of the time the page was visible and the
	// visitor active, as the tracker reported it. MaxScroll is the deepest scroll in percent.
	EngagedSeconds float64
	MaxScroll      int
	// Datacenter is the network class recorded at ingest for visits stored before CheckRequest ran
	// (backfill and replay). Live visits never reach the end-of-visit rules with it set, because
	// CheckRequest drops them at ingest.
	Datacenter bool
	// InputReported is true when at least one engagement report of the visit carried the page's
	// human-signal bits (tracker 1.11.0 and later). InputSeen is true when any of them, or any of the
	// visit's pageviews, had bit 1 set: a pointer moved or pressed, a key, a touch, a wheel or a click,
	// made by the browser and not by a page script. Without a report the visit's input is unknown, never
	// "none": an older script reports nothing on the page a full page load leaves.
	InputReported bool
	InputSeen     bool
	// SeveralLanguages is true when a pageview or an engagement report of the visit carried human-signal bit 32:
	// the browser lists more than one preferred language. The one-page wait reads it only together with
	// InputReported, so an unset bit on a visit whose tracker reported its bits means one language, never "unknown";
	// a quick bounce (quickBounce) reads it on its own, so a visit whose tracker sent no bits keeps being held.
	SeveralLanguages bool
	// NoCity is true when the site keeps cities (collect_geo_data "full") and no event of the visit has one:
	// neither the address lookup nor the edge's city header placed it. False when the site keeps no cities or the
	// read did not carry it.
	NoCity bool
	// Channel is how the visit arrived: the channel the dashboard files the visit's first page under
	// (database.ChannelCaseExpr's names: "Organic Search", "Direct", "Referral" and so on). Empty when the read
	// did not carry it, and "Unknown" when the site keeps no referrers: both mean the arrival is unknown, never
	// "direct".
	Channel string
}

const (
	// aliveEngagedSeconds is the engaged time that counts as a sign of life for repeated_fingerprint,
	// and the "short visit" bound for clock_mismatch.
	aliveEngagedSeconds = 10
	// waitSeconds is the shortest engaged time of the one-page wait (waited). Under it, a visit has no engaged
	// second at all, which the test of zero seconds judges. It was 3 until 07-12-2026: a visit of one or two
	// seconds passed both tests (waited).
	waitSeconds = 1
	// repeatMin and repeatMaxAlive define repeated_fingerprint: at least repeatMin visits on one site
	// and one UTC day with one exact fingerprint, of which at most repeatMaxAlive showed life.
	repeatMin      = 20
	repeatMaxAlive = 0.05
	// readingSeconds is the engaged time that, with input the script could prove, shows a person reading a
	// page (personShown): the DevTools fleet of 26-27 November stayed 10-36 s, the VPN reader 225 s.
	readingSeconds = 60
)

// Alive reports whether a visit showed any sign of a person: a second page, an event, ten seconds of
// engaged time, or a scroll the script could not tell from a page script's. A page script can scroll, so
// a scroll is no sign of a person when the visit's tracker reported its input bits and saw none (1.11.0
// and later): a crawler family with one fixed fingerprint scrolled a quarter of its visits by script, and
// that alone kept its group from ever looking lifeless (one site, 31-37 visits a day, none with input,
// measured 29-11-2026). An older script cannot prove either way, so its scroll still counts.
func (v Visit) Alive() bool {
	scrolled := v.MaxScroll > 0 && !(v.InputReported && !v.InputSeen)
	return scrolled || v.Pageviews >= 2 || v.Events > 0 || v.EngagedSeconds >= aliveEngagedSeconds
}

// lifeless is no_sign_of_life's test: one page, no scroll, no input the script could prove, no other event unless
// the page saw no input at all (inputAbsent), and either not one second on it unless it was a person's quick bounce
// (quickBounce), or the one-page wait (waited).
//
// An event keeps the visit only when the page may have seen input: a person's click makes a pointer event the
// browser marks as real, so an event on a page that saw none was sent by the page itself, a 404 a product page
// reports or the click of a redirect. Measured 07-12-2026: one crawler family opened a missing product page (its
// `404` event) or a redirect (its `outbound_click`) on one site, several times a day, and the event alone kept it
// counted.
//
// Input the script could prove keeps the visit whatever its time: a page closed within its first second sends its
// engagement report only when the visitor touched it, so such a report carries input and no engaged second. Measured
// 03-12-2026: the test of zero seconds alone held 2 visits with proven input in 7 days, both people.
func (v Visit) lifeless() bool {
	if v.Pageviews != 1 || v.MaxScroll != 0 || v.inputProven() || (v.Events != 0 && !v.inputAbsent()) {
		return false
	}
	return (v.EngagedSeconds == 0 && !v.quickBounce()) || v.waited()
}

// quickBounce reports a person leaving at once a page they came to from elsewhere: the visit arrived from a search
// engine, a social site, an advert, an email, a campaign link or another site (any known arrival but a direct one),
// its browser lists several languages, its window has a browser around it (screenSizedWindow) and it is not on
// Linux.
//
// The tracker reports a page only once it has an engaged second, a scroll or input (sendMetrics' proof-of-engagement
// gate), so a person who opens a link and closes it within about a second leaves no engaged second, exactly as a
// crawler's page load does. Measured 03-12-2026 over the 1,899 holds of 7 days: the test of zero seconds alone held
// about 15 people, quick closers from Google, from adverts, from email and from other sites. Crawlers come mostly
// with no arrival at all; the ones that give a search or social arrival either list one language (the 1280x1200
// family) or ran on Linux (two families, 10 visits in 30 days), and 9 more in 30 days had a window exactly a
// screen's size, most of them bot-like. Over the 30 days to 03-12-2026 this gives back 47 visits, 10 of them in the
// last 8 days, each a person by its other signs (one, from an AI assistant's link, unclear).
func (v Visit) quickBounce() bool {
	return v.arrivalKnown() && v.Channel != "Direct" && v.SeveralLanguages && !v.Device.screenSizedWindow() &&
		!v.Device.linux()
}

// waited is the one-page wait: the page stayed open waitSeconds (one second) to under a minute (readingSeconds) while its
// tracker reported the input bits and saw no input the browser made, the visit did not come from a search engine
// or a social site, and either its browser lists one preferred language or the visit has no city.
//
// The tracker counts a visible page's first two minutes as engaged time without any input, so a computer that
// opens one page, waits a few seconds and leaves passed the test of zero seconds alone: measured 02-12-2026, 36 of
// 3,177 counted visits on 9 sites in 27.6 hours, four seconds in 20 of them. A person who opens a page and goes
// straight back looks the same, so the shape alone would hold people too: over the 6.85 days the input bits
// existed (to 02-12-2026 20:20 UTC) it newly held 119 visits, 7 of them with no sign of a bot. A search or social
// arrival keeps counting, and so does an unknown one. The second signal keeps the people out: the 7 all listed
// several languages and 6 of them had a city, while one language or no city kept 74 of the 119, the person among
// them one in 6.85 days. From 07-12-2026 the wait starts at one second, not three: a visit of one or two seconds had
// no engaged-second test at all, and the same crawler family left in that gap (in the 30 days to 07-12-2026 it held
// 4 more visits, all that family's; the second signal keeps out the people who leave that fast).
func (v Visit) waited() bool {
	return v.InputReported && !v.InputSeen && v.EngagedSeconds >= waitSeconds && v.EngagedSeconds < readingSeconds &&
		v.arrivalKnown() && !v.fromSearchOrSocial() && (!v.SeveralLanguages || v.NoCity)
}

// searchOrSocial are the channels of a visit that came from a search engine or a social site, adverts on either
// included, and video sites, which the dashboard files apart from social ones (database.ChannelCaseExpr's names).
var searchOrSocial = map[string]bool{
	"Organic Search": true, "Paid Search": true, "Organic Social": true, "Paid Social": true, "Organic Video": true,
}

// fromSearchOrSocial reports that the visit arrived from a search engine or a social site.
func (v Visit) fromSearchOrSocial() bool { return searchOrSocial[v.Channel] }

// arrivalKnown reports that the read carried the visit's channel and the site keeps the referrer it is read from.
func (v Visit) arrivalKnown() bool { return v.Channel != "" && v.Channel != "Unknown" }

// noInput is no_input_navigation's test (rule 8): the visit reached a second page and no page of it saw
// a pointer, a key or a touch, while its tracker did report the input bits (inputAbsent). A person who
// moves from one page to another on a computer touches the mouse, the keyboard or the screen; a script
// that loads two pages does not. An event other than a pageview does not keep such a visit: a click the
// companion script recorded with no real pointer event, or an event the page sends by itself (a 404, a
// redirect's click), is not a person's (until 07-12-2026 any event kept it, and one crawler family on one
// site went uncounted only by opening a missing product page or a redirect: 19 visits in 30 days).
//
// A visit whose pages all stayed silent saw no input either: the tracker reports a page only when it saw
// engaged time, a scroll or input (sendMetrics' proof-of-engagement gate, in every script since 03-04-2026), so
// no engaged second and no scroll on any page, with no input bit on any pageview, means no page saw a
// pointer, a key or a touch, whatever the script's version.
func (v Visit) noInput() bool {
	return v.Pageviews >= 2 && v.inputAbsent()
}

// personShown reports that a visit showed a person: input the script could prove, from a browser window with a
// browser around it on a system other than Linux, or together with a scroll, an event or a minute on the page
// (readingSeconds).
//
// A browser driven over DevTools sends input the script cannot tell from a person's, and two fleets did so: one on
// 26-27 November 2026 (a 1920x1080 window with no browser around it, an en-US Los Angeles clock, 10-36 s and no
// scroll, from four countries) and one on Linux in a 1919x992 window with a New York clock (Poland, the UK and Japan,
// 10 s each). Until 03-12-2026 input therefore counted only with a scroll, an event or a minute, which held people
// whose device clock is set to another country's zone: one visitor was held 5 times in 4 days, with input every
// time, and so were people who clicked an advert. The window and system keep both fleets held; over the 8
// days the input bits existed to 03-12-2026 this gives back 11 visits with input, that visitor's 5 among them.
func (v Visit) personShown() bool {
	if !v.inputProven() {
		return false
	}
	if v.MaxScroll > 0 || v.Events > 0 || v.EngagedSeconds >= readingSeconds {
		return true
	}
	return !v.Device.screenSizedWindow() && !v.Device.linux()
}

// phoneFromElsewhere reports a phone or a tablet running iOS or Android that arrived from elsewhere: an advert, a
// social or search site, an email, a campaign link or another site (any known arrival but a direct one).
//
// A phone's clock follows the network it is on, so a person on a VPN, or reading a site their country blocks through
// one, has a clock their address's country does not use. Measured 03-12-2026 over 30 days: this gives back 44 phone
// and tablet visits (16 in the last 8 days), 38 of them from adverts, Russian, Persian, Arabic, Chinese and Turkish
// speakers among them. Every phone the clock rule keeps holding came with no arrival (117 visits), the emulated
// families among them: a 945x972 Linux tablet with a Hong Kong clock, 800x600 and 414x896 Windows "phones" and a
// 375x812 iPhone with a Shanghai clock.
func (v Visit) phoneFromElsewhere() bool {
	os := v.Device.OS
	return !v.Device.Desktop() && (os == "iOS" || os == "Android") && v.arrivalKnown() && v.Channel != "Direct"
}

// inputProven reports that a page of the visit saw a person's own input and the script could tell it
// from a page script's: an engagement report carried the input bits (tracker 1.11.0 and later, where bit 1
// counts only events the browser made) and the visit saw bit 1. Before 1.11.0 the bit counted any mouse
// move, key or touch, one a page script dispatches included, so an older script proves no input either
// way: a crawler family whose browser kept an older script set it on 17 of its 28 desktop visits in
// November 2026, and the current script never saw input from it.
func (v Visit) inputProven() bool {
	return v.InputReported && v.InputSeen
}

// inputAbsent reports that no page of the visit saw a pointer, a key or a touch: its tracker reported the input
// bits and saw none, or every page stayed silent (no engaged second and no scroll, so no report, which the tracker
// sends only once a page has an engaged second, a scroll or input) with no input bit on any pageview.
func (v Visit) inputAbsent() bool {
	silent := v.EngagedSeconds == 0 && v.MaxScroll == 0
	return !v.InputSeen && (v.InputReported || silent)
}

// CheckEarly is what the end-of-visit rules decide on a visit still in progress: every rule that reads the
// visit's own facts (CheckVisit, EarlyRules). repeated_fingerprint is left out, because it reads the whole
// day's visits. A visit it filters can be held before it is over and given back on the first pass that no
// longer finds it filtered, as no_input_navigation's were from the start: the facts only grow (another page,
// an event, input, a scroll, engaged time), so a visit that turns back into a counted one stays counted unless
// it matches another rule. Measured 02-12-2026: before this, a visit the other rules held at the end was
// counted for about 32 minutes first, long enough to show on the dashboard and the Visitors page.
func CheckEarly(v Visit) Rule {
	return CheckVisit(v)
}

// CheckVisit applies the rules decided when a visit is over: no_sign_of_life, clock_mismatch,
// no_input_navigation, square_window_foreign_clock and tall_window_no_input, all on desktop visits only
// where a phone behaves differently (D2).
// repeated_fingerprint needs the whole day and lives in CheckDay.
func CheckVisit(v Visit) Rule {
	if v.Device.Desktop() && v.lifeless() {
		return NoSignOfLife
	}
	// * A person keeps a one-page visit whatever its clock says: people on a VPN, travellers and privacy browsers
	// * read with a mouse, a key or a touch (personShown). Measured 29-11-2026: the clock rule held 9 of 2,114
	// * clearly human visits in three days, every one with input the script could prove.
	if v.Pageviews <= 1 && !v.personShown() && !v.phoneFromElsewhere() &&
		(v.Device.Desktop() || (v.EngagedSeconds < aliveEngagedSeconds && v.MaxScroll == 0)) {
		if agrees, known := clockAgreesWithCountry(v.Device.Timezone, v.Device.Country, v.Device.Browser, v.Start); known && !agrees {
			return ClockMismatch
		}
	}
	if v.Device.Desktop() && v.noInput() {
		return NoInputNavigation
	}
	// * Two weak signals together (principle 2): a nearly square window on a computer, and a clock zone the
	// * visitor's country does not use. Each alone is common enough among people; together, 30 days of stored
	// * visits held 75, every one a crawler family's (measured 26-11-2026).
	if v.Device.Desktop() && v.Device.squareWindow() && !spoofedClock(v.Device.Timezone, v.Device.Browser) {
		if used, known := zoneUsedIn(v.Device.Timezone, v.Device.Country); known && !used {
			return SquareWindowForeignClock
		}
	}
	// * A window only a monitor turned on its side shows a person, and nothing a person does: no input the
	// * script could prove (inputProven) and no other event. The window alone matched only bots over 30 days
	// * (53 visits, measured 28-11-2026); the input keeps the person at a portrait monitor who uses a mouse.
	if v.Device.Desktop() && v.Device.tallWindow() && v.Events == 0 && !v.inputProven() {
		return TallWindowNoInput
	}
	return None
}

// CheckStoredVisit judges a visit that was stored before the request rules ran on it: the backfill
// over history and the replay. It applies the request rules the stored facts still allow (the
// recorded network class and impossible_device; known_bot and automation need the user agent, which
// is not stored), then CheckVisit. day is the visit's CheckDay result.
func CheckStoredVisit(v Visit, day Rule) Rule {
	var request Rule
	switch {
	case v.Datacenter:
		request = Datacenter
	case v.Device.impossible(v.Start):
		request = ImpossibleDevice
	}
	return First(request, day, CheckVisit(v))
}

// CheckDay applies repeated_fingerprint to the visits of ONE site on ONE UTC day, and returns one
// Rule per visit, in the same order. A group of visits with one exact fingerprint is filtered as a
// whole when it has at least 20 visits and at most 5% of them showed a sign of life.
//
// It is recomputed from the day's visits every time it runs: nothing is armed, kept or expired, and
// it needs no earlier verdict to act.
func CheckDay(visits []Visit) []Rule {
	out := make([]Rule, len(visits))
	groups := map[fingerprint][]int{}
	for i, v := range visits {
		k := v.Device.fingerprint()
		groups[k] = append(groups[k], i)
	}
	for _, idx := range groups {
		if len(idx) < repeatMin {
			continue
		}
		alive := 0
		for _, i := range idx {
			if visits[i].Alive() {
				alive++
			}
		}
		if float64(alive) <= repeatMaxAlive*float64(len(idx)) {
			for _, i := range idx {
				out[i] = RepeatedFingerprint
			}
		}
	}
	return out
}
