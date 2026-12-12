package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The look at a typed address on the Pulse sign-up page (POST /api/tools/site-lookup, 02-12-2026;
// an internal note, D2). No host label, ever: the sites are the
// choices of people who are about to sign up, and a label per site would be both unbounded and a record of them.
//
//   - found:       a fresh look got an HTTP answer from the site
//   - unreachable: a fresh look got none (no such name, no connection, a refused address, a timeout)
//   - cached:      answered from the cache of an earlier look at the same host
//   - invalid:     what was typed is not a host a site can have
//   - limited:     a visitor's limit or the daily budget refused it
//   - busy:        this replica was at its cap, or the limit store did not answer
//   - paused:      the kill switch site-lookup-disabled is engaged
var SiteLookupTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_site_lookup_total",
	Help: "Site look-ups of the sign-up page by outcome (found|unreachable|cached|invalid|limited|busy|paused)",
}, []string{"outcome"})

// SiteLookupDuration is how long fresh looks took, found or not.
var SiteLookupDuration = promauto.NewHistogram(prometheus.HistogramOpts{
	Name:    "pulse_site_lookup_duration_seconds",
	Help:    "Duration of fresh site look-ups",
	Buckets: []float64{0.25, 0.5, 1, 2, 3, 4, 5, 6, 8, 10},
})

// SiteLookupAppTotal counts the answers of the look-up a signed-in person makes when adding a site
// (POST /api/v1/sites/lookup, 03-12-2026), by what adding the address would do for the team:
// ok|invalid|yours|pending_deletion|taken|limit. Its looks are counted in SiteLookupTotal and
// SiteLookupDuration with the public route's, so the budget and health alerts cover both doors. No host label.
var SiteLookupAppTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_site_lookup_app_total",
	Help: "Site look-ups of a signed-in person adding a site, by what adding would do (ok|invalid|yours|pending_deletion|taken|limit)",
}, []string{"add"})

// SiteAddressTotal counts the answers of the two routes that change a site's address until its first visit
// (POST /api/v1/sites/:id/address/lookup and PUT /api/v1/sites/:id/address, 03-12-2026), by route (lookup|change)
// and verdict (ok|same|invalid|locked|attached|yours|pending_deletion|taken, and limited for a change past the
// site's daily ten). No host label.
var SiteAddressTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_site_address_total",
	Help: "Answers of the site address look-up and change, by route (lookup|change) and verdict",
}, []string{"route", "verdict"})

// SitePictureNowTotal counts the pictures asked for right after a site was added or its address changed
// (api.SitePictureTrigger, 04-12-2026; an internal note), by outcome:
// queued (the site joined the queue of renders asked for at once), limited (its team had asked for its 20 of the
// hour), uncounted (the team's count could not be kept, so none is asked for), full (the queue was full) and
// skipped (the team does not get them). In every outcome but queued the sweep draws the site at its next round. No
// site or team label.
var SitePictureNowTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_site_picture_now_total",
	Help: "Pictures asked for right after a site was added or its address changed, by outcome (queued|limited|uncounted|full|skipped)",
}, []string{"outcome"})

// IngestFirstVisitNotStamped counts events ingest gave back with a 5xx because the first visit of their site could
// not be stamped under the address the request read (database.Client.StampFirstVisitAt): the site's address was
// changed between the read and the stamp, or the database did not answer. The tracker and the edge spool send
// such an event again. No site label.
var IngestFirstVisitNotStamped = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_ingest_first_visit_not_stamped_total",
	Help: "Events given back with a 5xx because their site's first visit could not be stamped under the address the request read",
})

// IngestDropsLeftAddress counts dropped-visit counts that were not stored because their site no longer had the
// address they were counted under, was gone, or had its row held for a change of address or a deletion at that
// moment (database.Client.FlushIngestDrops). No site label.
var IngestDropsLeftAddress = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_ingest_drops_left_address_total",
	Help: "Dropped-visit counts not stored because their site had another address, was gone, or was being changed or deleted",
})

// IngestFirstVisitStampedNotStored counts EVENTS that were answered 5xx after the stamp of their site's first visit
// answered yes: the buffer had room a moment before the stamp and none after it, or the direct write failed. The
// tracker sends such an event again (api.CreateEventHandler, where the stamp is made). No site label.
//
// An upper bound on sites left "visited with no visit to show", not their number: the stamp answers yes for every
// request that finds the site at its address, so of two first events that arrive together one can be stored while
// the other is counted here.
var IngestFirstVisitStampedNotStored = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_ingest_first_visit_stamped_not_stored_total",
	Help: "Events answered 5xx after the stamp of their site's first visit answered yes (no room in the buffer, or a failed direct write)",
})

func init() {
	// Warmed at zero, so increase() sees the first of each.
	for _, o := range []string{"found", "unreachable", "cached", "invalid", "limited", "busy", "paused"} {
		SiteLookupTotal.WithLabelValues(o).Add(0)
	}
	for _, a := range []string{"ok", "invalid", "yours", "pending_deletion", "taken", "limit"} {
		SiteLookupAppTotal.WithLabelValues(a).Add(0)
	}
	for _, v := range []string{"ok", "same", "invalid", "locked", "attached", "yours", "pending_deletion", "taken"} {
		SiteAddressTotal.WithLabelValues("lookup", v).Add(0)
		SiteAddressTotal.WithLabelValues("change", v).Add(0)
	}
	SiteAddressTotal.WithLabelValues("change", "limited").Add(0)
	for _, o := range []string{"queued", "limited", "uncounted", "full", "skipped"} {
		SitePictureNowTotal.WithLabelValues(o).Add(0)
	}
}
