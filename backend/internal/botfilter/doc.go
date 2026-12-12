// Package botfilter decides whether a visit to a website came from a person or from a program.
//
// It judges every visit on its own facts, by ten fixed rules, at two moments.
//
// When the request arrives (CheckRequest), the event is dropped before storage when:
//
//   - known_bot: the user agent is on the crawler list, the user agent is empty, or the referrer
//     host is on the referrer-spam list;
//   - automation: the user agent names an automation tool (HeadlessChrome, PhantomJS, ...);
//   - datacenter: the client address is in a hosting network (cloud and datacenter ranges, minus
//     iCloud Private Relay, VPN-branded networks and Tor exits, so those people still count);
//   - impossible_device: the browser reports something no real browser reports (a window of 10 px
//     or less, a POSIX locale, an iPhone or iPad wider than 1,400 px, or a server clock on a
//     Chromium browser in a country that does not use UTC).
//
// When the visit is over (CheckVisit, CheckDay), the stored visit is filtered when:
//
//   - no_sign_of_life: a desktop visit opened one page and showed nothing else: no scroll, no input
//     the script could prove, no other event unless the page saw no input at all (then the event was
//     the page's own), and either no time on the page (unless it was a person's quick bounce: an
//     arrival from elsewhere, several languages, a window with a browser around it, not Linux) or the
//     one-page wait (one second to a minute without input, one language or no city);
//   - clock_mismatch: the browser's UTC offset is not one the visitor's country uses, on a
//     one-page visit that was a desktop visit or lasted under 10 seconds without a scroll, and that
//     showed no person (input the script could prove keeps it, from a window with a browser around it
//     on a system other than Linux, or with a scroll, an event or a minute on the page). A phone or
//     tablet on iOS or Android that arrived from elsewhere is never held for its clock. The clock a
//     fingerprinting-resistant Firefox-family browser reports in place of the real one (UTC, or
//     Atlantic/Reykjavik) is never compared;
//   - no_input_navigation: a desktop visit reached a second page while no page of it saw a pointer,
//     a key or a touch (an event on such pages is the page's own: a 404, a redirect's click);
//   - square_window_foreign_clock: a desktop visit with a nearly square window and a clock zone the
//     visitor's country does not use;
//   - tall_window_no_input: a desktop visit with a window at least 1,850 px tall and 1.6 times its
//     width, no input the script could prove and no other event;
//   - repeated_fingerprint: on one site and one UTC day, 20 or more visits share exactly the same
//     browser, OS, device, window size, language and timezone, and at most 5% of them showed any
//     sign of life (a scroll on a visit whose tracker reported no input is a page script's, not one).
//
// The rules learn nothing, remember nothing between visits and never expire: the same facts give
// the same answer every time, which is what makes a replay over stored visits (cmd/botfilter-replay)
// show exactly what production does. A rule must describe something no real browser does; it must
// never describe one bot's fingerprint.
//
// What no rule here can catch, stated so nobody adds a detector per bot: a real browser on a home
// connection that sets its clock to its address's country, stays a few seconds and scrolls is, visit
// by visit, a person.
//
// The package imports nothing from the rest of the backend (a test enforces it), so it can be
// published on its own.
package botfilter
