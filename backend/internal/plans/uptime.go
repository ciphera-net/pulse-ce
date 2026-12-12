package plans

import "github.com/ciphera/pulse-backend/internal/edition"

// Uptime's plan limits (rulings R33, 07-12-2026, and R40, 09-12-2026; an internal note
// plan-brief.md): how many checks a site may have, which places a check may run from, how many of them one check may
// name, and how often it may run. Plans differ on scale, never on features (APIUnitsPerMonth's doctrine): every plan
// has every kind of check; free has fewer, from one place, and no more often than every five minutes.
//
//	                       free          business
//	checks a site          3             10
//	places                 Geneva        any of the five
//	places one check names 1             3
//	interval               5 minutes     1 minute
//
// The granted plans (pioneer, opensource, startups, nonprofit) and the retired team plan follow business, the retired
// solo plan follows free: the same sides SiteLimit puts them on (02-12-2026). An unknown or legacy plan id (a Stripe
// "price_…" subscription, a paying team) also gets business's numbers. Unlike SiteLimit's uncapped default, uptime's
// limits are never uncapped: a check every minute from three places is the most any team gets.

// UptimePlaceGeneva is where every check runs from: the checker in the cluster (Infomaniak, Geneva).
const UptimePlaceGeneva = "gva"

// UptimePlaceIDs is every place a check can run from, in the order the dashboard lists them (round 6's five, R40):
// Geneva, the cluster's checker, then the four workers outside the cluster: Frankfurt, London, Virginia and Singapore.
var UptimePlaceIDs = []string{UptimePlaceGeneva, "fra", "lon", "iad", "sin"}

// UptimeWorkerPlaceIDs is the places a worker outside the cluster checks from: every place but Geneva.
var UptimeWorkerPlaceIDs = []string{"fra", "lon", "iad", "sin"}

// uptimeOnFree says whether a plan id takes free's uptime limits: free, the retired solo plan, and no plan at all.
func uptimeOnFree(planID string) bool {
	switch planID {
	case "", "free", "solo":
		return true
	default:
		return false
	}
}

// UptimeChecksPerSite is how many checks a site may have, counting the first one Pulse creates for it.
func UptimeChecksPerSite(planID string) int {
	if edition.IsCommunity() || !uptimeOnFree(planID) {
		return 10
	}
	return 3
}

// UptimePlaces is the places a check may run from: Geneva alone on free, all five otherwise (one check names at most
// UptimeMaxPlaces of them). The Community Edition has the one checker it runs.
func UptimePlaces(planID string) []string {
	if edition.IsCommunity() || uptimeOnFree(planID) {
		return []string{UptimePlaceGeneva}
	}
	return append([]string(nil), UptimePlaceIDs...)
}

// UptimeMaxPlaces is how many places one check may name: one on free and in the Community Edition, three otherwise
// (R33's three, chosen from R40's five). Round 6's agreement covers one to three: one of one, both of two, two of three.
func UptimeMaxPlaces(planID string) int {
	if edition.IsCommunity() || uptimeOnFree(planID) {
		return 1
	}
	return 3
}

// UptimeMinIntervalSeconds is the shortest interval a check may have: five minutes on free, one minute otherwise.
func UptimeMinIntervalSeconds(planID string) int {
	if !edition.IsCommunity() && uptimeOnFree(planID) {
		return 300
	}
	return 60
}
