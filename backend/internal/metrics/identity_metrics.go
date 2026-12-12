package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// IdentityAnchorOutcomes is every value the `outcome` label can take. Exported so
// the handler and the warm-up below cannot drift apart.
var IdentityAnchorOutcomes = []string{
	"inherited",       // the request took its identity from the anchor pageview
	"refused_window",  // anchor found and trusted, but neither the day nor the window matched
	"refused_profile", // anchor's stored browser/OS differ from this request's
	"refused_site",    // a cached anchor belongs to another site (the database read filters on the site, so there it is not_found)
	"refused_kind",    // anchor is not a pageview
	"not_found",       // no inheritable recent event on this site (never stored, dropped, quarantined, marked convicted, aged out, or not yet in ClickHouse)
	"malformed",       // anchor_id is not a UUID
	"error",           // the lookup itself failed; identity fell back to the IP hash
}

// IdentityAnchor counts what happened to every request that carried an anchor_id.
//
// The whole design is a rollout to be MEASURED, not assumed (identity-anchor
// design, 17-09-2026): the tracker change is inert on the server side until this
// series moves, and "inherited" against the sum of the "refused_*" cells is the
// number that says whether the guards are too tight for real traffic. A request
// without an anchor_id is not counted here at all — that is today's path.
var IdentityAnchor = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_identity_anchor_total",
	Help: "Requests carrying an anchor_id, by what the server did with it",
}, []string{"outcome"})

// IdentityAnchorSource records WHERE a resolved anchor came from. It is the
// instrument for the 19-09-2026 buffer-race fix: "cache" means the short-lived
// Redis entry answered (the asynchronous write had not landed yet, or had only just
// landed), "database" means the row was already in the database the lookup read —
// Postgres `events`, or ClickHouse `pulse.events` under CH_READ_IDENTITY_ANCHOR=on
// (pulse_analytics_read_total{surface="identity_anchor"} carries the engine). A cache share of zero
// would mean the fix is not wired; a database share of zero would mean the TTL is
// carrying traffic it was never meant to own.
var IdentityAnchorSource = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_identity_anchor_source_total",
	Help: "Resolved identity anchors, by which store answered",
}, []string{"source"})

// IdentityAnchorNotVisible counts anchor lookups on ClickHouse (CH_READ_IDENTITY_ANCHOR=on) that
// missed while the CDC watermark had not yet reached the instant in the anchor's UUIDv7 id — the row
// could not have been applied yet (Phase 4 step 5, design §4A.12). Each is ALSO a not_found on
// pulse_identity_anchor_total, and the request kept its own derived identity. The 2-minute Redis
// cache answers every younger anchor first, so this stays at zero unless pulse-cdc lags more than
// two minutes; a rise is CDC lag costing visitors their identity, not a lookup failure.
var IdentityAnchorNotVisible = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_identity_anchor_not_visible_total",
	Help: "ClickHouse identity-anchor misses for a v7 anchor the CDC watermark had not reached yet",
})

// IdentityAnchorInheritedIDs splits the anchors that handed a request its session
// (PUL-37, 25-10-2026): `changed` means the anchor's session_id differed from the one
// the request's own IP and browser string derive, i.e. the anchor kept one visit
// together across an address change; `unchanged` means the request would have got
// the same id anyway. Tracker 1.7.0 keeps the anchor in memory only, so a full page
// load no longer carries one: the `changed` rate before that release is what dropping
// browser storage costs in split visits, measured instead of guessed.
var IdentityAnchorInheritedIDs = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_identity_anchor_inherited_ids_total",
	Help: "Session ids inherited from an anchor, by whether the IP-derived id would have differed",
}, []string{"ids"})

// IdentityDayKeyOutcomes is every value pulse_identity_daykey_total's `outcome` takes.
var IdentityDayKeyOutcomes = []string{
	"created",       // this pod minted a site-day's key and Redis took it first
	"adopted",       // this pod read a site-day's key another pod had stored
	"republished",   // Redis had lost a key this pod holds; stored again, unchanged
	"published",     // a key minted while Redis was unreachable reached Redis afterwards
	"conflict",      // Redis held an older key than this pod's; this pod switched to it
	"reasserted",    // Redis held a newer key than this pod's (minted after a Redis restart or a fail-open); this pod put its older one back
	"failopen",      // Redis was unreachable on a pod's first request of a site-day; the pod minted its own key
	"undecryptable", // Redis held a value this environment's wrap key cannot open; replaced
	"local",         // no Redis at all (development, tests): a per-process key
}

// IdentityDayKey counts how this pod came to hold each site-day identity key
// (internal/identitykey). In steady state every site-day is one `created` on one pod
// and one `adopted` on the other. `conflict`, `failopen` and `undecryptable` mean a
// site-day's visitors may carry two ids for a while (`reasserted` too: it is the other
// side of a `conflict`); `local` in production means the Redis-backed store was never wired.
var IdentityDayKey = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_identity_daykey_total",
	Help: "Site-day identity keys, by how this pod came to hold each one",
}, []string{"outcome"})

// IdentityDayKeyStore is 1 for each identity-key store a pod built, labelled with whether
// it meets the other pods in Redis (`redis`) or keeps per-process keys (`local`), and with
// its wrap key's fingerprint (the eight hex characters the boot log prints; not the key).
// The level signals the counters cannot give: a pod on per-process keys stays visible for
// as long as it runs, not only in the minutes after it mints one; and two production pods
// whose HMAC_KEYs differ (a rotation half rolled out, a stale secret) mint under different
// Redis names, so they never meet, never count a conflict, and give every visitor one id
// per pod. Only the fingerprints show that.
var IdentityDayKeyStore = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_identity_daykey_store",
	Help: "1 per identity-key store this pod built, by store kind and wrap-key fingerprint",
}, []string{"store", "fingerprint"})

// IdentityDayKeysHeld is how many site-day keys this pod holds in memory: about one
// per site with traffic today, plus yesterday's until five minutes after it ends.
var IdentityDayKeysHeld = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_identity_daykeys_held",
	Help: "Site-day identity keys held in this pod's memory",
})

// IdentityDayKeysUnpublished is how many of this pod's site-day keys Redis is not known to
// hold: minted while Redis could not take them. Zero in steady state. Non-zero for more
// than a reconcile round means the two replicas may be giving one visitor two ids, and
// unlike the `failopen` count, which moves once per key, it stays up for as long as that
// lasts (a Redis that serves reads but refuses writes, for one).
var IdentityDayKeysUnpublished = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_identity_daykeys_unpublished",
	Help: "Site-day identity keys this pod holds that Redis is not known to hold",
})

// IdentityDayKeyRedisClockSkew is Redis's TIME minus this pod's clock, measured by
// the identity-key loop (half the round trip subtracted). Redis expires the keys on
// its own clock and pods pick a key's date on theirs, so a few seconds of skew is the
// edge of what the five-minute margin absorbs; the alert fires at 5 s.
var IdentityDayKeyRedisClockSkew = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_identity_daykey_redis_clock_skew_seconds",
	Help: "Redis TIME minus this pod's clock, in seconds (positive: Redis is ahead)",
})

// ReloadGuardOutcomes is every value pulse_reload_guard_total's `outcome` takes.
var ReloadGuardOutcomes = []string{
	"deduped",      // a declared reload of a page this visitor loaded under 5 s ago: answered with that pageview's id, nothing stored
	"passed",       // a declared reload with no recent load of the same page: stored as a pageview
	"error",        // the read failed (Redis, or its 300 ms bound); the reload was stored (fail open)
	"aborted",      // the request ended (client gone) before the read finished; not Redis's doing
	"write_error",  // a pageview's load could not be remembered, so a reload of it would be stored; counted per pageview, not per reload
	"forget_error", // a refused pageview's record could not be taken back, so a reload within 5 s would fold into a pageview nobody kept
}

// ReloadGuard counts pageviews that declared themselves a reload (tracker 1.7.0 and
// later, which keeps nothing in the browser and so leaves the 5-second refresh rule
// to the server), by what the rule did. Older trackers never declare one and are not
// counted there. `write_error` is the other half of the rule, on a different
// population: every pageview's load is remembered, whatever its tracker, and a failed
// write is counted, so a Redis that serves reads but refuses writes (READONLY, OOM)
// cannot leave the rule quietly passing every reload.
var ReloadGuard = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_reload_guard_total",
	Help: "Pageviews declared as reloads, by what the server's refresh rule did; write_error counts loads it could not remember, forget_error records it could not take back",
}, []string{"outcome"})

func init() {
	// * Every cell warmed at zero. A counter that first appears on the day something
	// * goes wrong has an elevated first sample and increase() reports nothing — and
	// * an absent series reads as "never happened" when it means "not registered".
	for _, o := range IdentityAnchorOutcomes {
		IdentityAnchor.WithLabelValues(o).Add(0)
	}
	for _, s := range []string{"cache", "database"} {
		IdentityAnchorSource.WithLabelValues(s).Add(0)
	}
	for _, s := range []string{"changed", "unchanged"} {
		IdentityAnchorInheritedIDs.WithLabelValues(s).Add(0)
	}
	for _, o := range IdentityDayKeyOutcomes {
		IdentityDayKey.WithLabelValues(o).Add(0)
	}
	for _, o := range ReloadGuardOutcomes {
		ReloadGuard.WithLabelValues(o).Add(0)
	}
}

// SessionMarkErrors counts Redis failures reading Ciphera ID's ended-session marks
// (internal/sessionmark) in AuthMiddleware, including the checks skipped while it
// backs off after one. Each is a token accepted without the check, fail open by
// ruling (07-11-2026), so none is silent.
var SessionMarkErrors = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_session_mark_errors_total",
	Help: "Ended-session checks that could not read Redis and accepted the token",
}, []string{"op"})

// SessionMarkRefusals counts access tokens refused because Ciphera ID had ended
// their session.
var SessionMarkRefusals = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_session_mark_refusals_total",
	Help: "Access tokens refused because their session had ended",
})
