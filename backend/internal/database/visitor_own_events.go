package database

import "strings"

// ─── The site's own events (the Visitors page, R110 and R114, 20-11-2026) ───────────────────────────────────
//
// An event is the site's OWN when the site's code sent it. The rest Pulse writes by itself: the tracker's outbound
// links and file downloads, the server's 404 (from a page's title) and every event of the optional interactions
// script, which all carry the `pulse_` prefix. This is the dashboard's own split: its Events block has the tabs
// "Your events" and "Automatic", decided in the frontend by `isAutomatic` (pulse `lib/dashboard/events.ts`). The
// two lists must agree, so each repo pins its list in a test (TestAutomaticEventNamesAreTheDashboards here).
//
// The Visitors page counts a visitor's own events in its Events column, and its Converted figure counts the visitors
// who fired one of the site's NAMED events (Settings → Events, the goals table), which is a narrower set the site
// chooses: GetGoalsBySiteID.

// AutomaticEventNames are the events Pulse writes by itself under a name of their own. Every `pulse_` name is
// automatic too (AutomaticEventPrefix): a new event of the interactions script is automatic from its first day.
var AutomaticEventNames = []string{"outbound_link", "file_download", "404"}

// AutomaticEventPrefix is the interactions script's own prefix.
const AutomaticEventPrefix = "pulse_"

// IsSiteOwnEvent reports whether a stored event name is one of the site's own events: not a pageview and not one Pulse
// writes by itself.
func IsSiteOwnEvent(name string) bool {
	if name == "pageview" || strings.HasPrefix(name, AutomaticEventPrefix) {
		return false
	}
	for _, a := range AutomaticEventNames {
		if name == a {
			return false
		}
	}
	return true
}

// OwnEventCH is IsSiteOwnEvent as a ClickHouse predicate over a row's event_name, for a row of pulse.events.
func OwnEventCH() string {
	quoted := make([]string, len(AutomaticEventNames))
	for i, n := range AutomaticEventNames {
		quoted[i] = "'" + n + "'"
	}
	return "(event_name != 'pageview' AND event_name NOT IN (" + strings.Join(quoted, ", ") + ") AND NOT startsWith(event_name, '" + AutomaticEventPrefix + "'))"
}
