package daystatebuilder

import "time"

// StaleReason labels WHY a (site, day) needs a (re)build — the {reason} label on
// pulse_daystate_ineligible_total, and the value a scheduling decision is tested against.
type StaleReason string

const (
	// StaleReasonFresh is not stale at all — IsStale returns false alongside it.
	StaleReasonFresh StaleReason = "fresh"
	// StaleReasonNoMeta: no ds_meta row exists for this day yet (never built).
	StaleReasonNoMeta StaleReason = "no_meta"
	// StaleReasonMarker: a ds_dirty marker for one of this day's 15-minute buckets carries
	// an lsn newer than the day's built_lsn (design §4.2's LSN rule).
	StaleReasonMarker StaleReason = "marker"
	// StaleReasonTimezone: the site's CURRENT timezone no longer matches ds_meta.tz
	// (design §4.3 — a tz change invalidates every existing day for the site).
	StaleReasonTimezone StaleReason = "timezone"
	// StaleReasonDefHash: the running binary's daystate.DefHash() no longer matches
	// ds_meta.def_hash (design §4.4 — a deploy that changed the build or read SQL).
	StaleReasonDefHash StaleReason = "def_hash"
	// StaleReasonDebounced: the day IS stale by one of the reasons above, but it was built
	// too recently to rebuild again yet (SettlingDebounce for a settling day, or
	// OpenDayDebounce under DAYSTATE_OPEN_DAY) — counted separately from the
	// reasons above so a dashboard can tell "nothing to do" apart from "debounced, will
	// rebuild soon".
	StaleReasonDebounced StaleReason = "debounced"
	// StaleReasonBuiltOpen: a CLOSED day whose current generation was built while the day was
	// still open — before its own end — so it carries no ds_visit rows (daystate.BuildChunk writes
	// a day's visits only once it has closed). Without a rebuild such a day is read raw by the
	// Visitors surface forever: nothing else re-marks a day that receives no event after its last
	// open build (a quiet site at midnight). See BuiltBeforeClose.
	StaleReasonBuiltOpen StaleReason = "built_open"
)

// ReasonKinds is every value StaleReason/the {reason} label can take, for warming the
// metric at zero the same way internal/cdc/metrics.go warms opKinds/stageKinds — so
// increase() over a reason that has not fired yet reports 0, not "no data".
var ReasonKinds = []StaleReason{
	StaleReasonFresh, StaleReasonNoMeta, StaleReasonMarker,
	StaleReasonTimezone, StaleReasonDefHash, StaleReasonDebounced, StaleReasonBuiltOpen,
}

// MetaSnapshot is the subset of one ds_meta (or ds_meta_settling) row staleness cares
// about — read-only input, never written by this package.
type MetaSnapshot struct {
	Exists   bool // false: no row at all (StaleReasonNoMeta short-circuits every other check)
	BuiltLSN uint64
	TZ       string
	DefHash  string
	BuiltAt  time.Time
	// Generation picks the current row when a day has one in BOTH tiers (FetchDayStatuses keeps
	// the newest, the same rule chdash.DayStateMeta and the settling GC apply — PULSE-296).
	Generation uint64
}

// debounceWindow returns how long after BuiltAt a day must NOT be rebuilt again, even if
// it is independently stale — design §4.1's settling-day debounce (5 minutes there, now
// SettlingDebounce, which must lead the read path's closed-day serve bound) and §4.9 Phase 4's
// open-day cadence (OpenDayDebounce). openDay additionally requires DAYSTATE_OPEN_DAY=on to
// get the tighter window — with it off, every day (open or not) uses the settling
// debounce, matching "today's behaviour exactly" for the flag's off state.
func debounceWindow(settling, openDay, openDayEnabled bool) time.Duration {
	if openDay && openDayEnabled {
		return OpenDayDebounce
	}
	if settling {
		return SettlingDebounce
	}
	// A settled day that somehow still has a meta row younger than this is not debounced
	// at all — settled days rebuild rarely (a late correction, §4.4's def_hash flip) and
	// there is no cadence target for them to be throttled against.
	return 0
}

const (
	// SettlingDebounce is the settling-day rebuild floor. It must LEAD the read path's closed-day
	// serve bound (chdash.DaystateClosedFreshnessBound, 5 min, measured from the build's commit
	// time) by more than one rebuild: with the two equal at design §4.1's 5 minutes, a settling
	// day that stays dirty (the largest site's just-closed day, still collecting late events) was
	// rebuilt every 5m04-5m10 (the debounce runs from built_at, 4-6 s after the commit time, plus
	// the next tick and a 9-13 s build), so it read as stale for ~15-20 s of every cycle: measured
	// 06-10-2026 21:45-22:00 UTC, 6 of 83 samples at 300-315 s old, each one a raw-build fallback
	// (PULSE-338). One minute of lead covers that with room for a slower pass, at the cost of
	// rebuilding a constantly dirty settling day every ~4 instead of ~5 minutes.
	SettlingDebounce = 4 * time.Minute
	// OpenDayDebounce is how old the open day's build may get before the builder rebuilds it.
	// It must LEAD the read path's serve bound (chdash.DaystateOpenFreshnessBound, 60 s, design
	// §4.6) by more than one builder pass: measured 05-10-2026 with the two equal at 60 s, a viewed
	// site's open day was rebuilt every 61–65 s (5 s tick + serial builds, ~4.5 s for the busiest
	// site), so for a few seconds every cycle the read path found it stale and fell back. Half the
	// serve bound leaves 30 s for the pass.
	OpenDayDebounce = 30 * time.Second
)

// IsStale decides whether (site, day) needs a (re)build right now, and why. now is the
// instant the decision is made (injected so tests are deterministic); settling and
// openDay classify the day the same way the caller already had to (daystate.IsSettling,
// and "is this the site's current site-local day"); openDayEnabled is
// DAYSTATE_OPEN_DAY=on.
//
// Order matters and mirrors design §4.1 exactly: no-meta is checked first (nothing else
// means anything without a row), then timezone/definition (C3 — these can never be
// "debounced away", because serving a day built under the wrong tz or SQL is never
// correct, merely cheap), then the marker/LSN rule (which the debounce DOES apply to,
// because a marker only means "something might have changed", not "the old answer was
// ever wrong" — re-checking it on the very next tick buys nothing a few more minutes of
// staleness does not already cost less than rebuilding every tick would).
func IsStale(meta MetaSnapshot, markerLSN uint64, currentTZ, currentDefHash string, settling, openDay, openDayEnabled bool, now time.Time) (bool, StaleReason) {
	if !meta.Exists {
		return true, StaleReasonNoMeta
	}
	if meta.TZ != currentTZ {
		return true, StaleReasonTimezone
	}
	if meta.DefHash != currentDefHash {
		return true, StaleReasonDefHash
	}
	if markerLSN > meta.BuiltLSN {
		if win := debounceWindow(settling, openDay, openDayEnabled); win > 0 && now.Before(meta.BuiltAt.Add(win)) {
			return false, StaleReasonDebounced
		}
		return true, StaleReasonMarker
	}
	// The open-day cadence target is a FRESHNESS floor, not just an invalidation
	// trigger: even with NO new marker, an open day older than OpenDayDebounce should be
	// re-touched so SnapshotAt keeps advancing through a quiet site's own ingest lag
	// (design §4.6's bounded mode: the read path serves the open day up to 60 s old, so the builder
	// re-touches it at OpenDayDebounce, half that). A settling/settled day
	// with no marker has no such floor — nothing changed, so nothing to do.
	if openDay && openDayEnabled && now.After(meta.BuiltAt.Add(OpenDayDebounce)) {
		return true, StaleReasonMarker
	}
	return false, StaleReasonFresh
}

// BuiltBeforeClose reports whether a day's current build predates the day's own end (dayEnd, its
// next site-local midnight): the build ran while the day was open, so it holds no ds_visit rows. It
// is the builder's half of the rule chdash.VisitorStatePin reads (ds_meta.built_at >= day end means
// the generation carries the day's visits). The scheduler applies it only to days that are no longer
// open, and the rebuild it triggers is the last one such a day needs: its built_at is then after its
// end by construction. A missing meta is StaleReasonNoMeta's case, not this one.
func BuiltBeforeClose(meta MetaSnapshot, dayEnd time.Time) bool {
	return meta.Exists && meta.BuiltAt.Before(dayEnd)
}
