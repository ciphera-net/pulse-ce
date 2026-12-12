package database

import "time"

// * The Visitors surface's calendar split (PULSE-182 Lane V; per-day state since PUL-17).
// *
// * Every Visitors read splits its requested range the same way: the full site-local days the
// * range covers that are NOT today are CLOSED days per-day state may serve (ds_visit,
// * visitors_state.go — they were visit_rollup's days until that table was retired, 09/10-10-2026);
// * whatever the range cannot get from a whole stored day — today itself, and the ONE edge case
// * special to this surface, a non-midnight-aligned start — is read raw, bounded to at most two
// * instant ranges. See visitRollupArms' own doc comment for why a non-aligned start exists here at
// * all. The names keep the rollup era's spelling; the split itself is unchanged.

// visitRange is one [from, to] INCLUSIVE instant range to scan raw — the same inclusive
// convention every raw statement on this surface uses (`timestamp >= $a AND timestamp <= $b`).
type visitRange struct{ from, to time.Time }

// empty reports whether this range can never match a row — the disabled-range sentinel
// visitRollupArms returns when a slot is unused, and the ONLY way the OR'd pair of ranges
// in the live arm's WHERE clause degrades to a single effective range without a second
// code path: a never-true clause costs nothing and contributes nothing.
func (r visitRange) empty() bool { return r.from.After(r.to) }

// disabledVisitRange is a range whose `from` is always after its `to`, so
// `timestamp >= from AND timestamp <= to` can never be satisfied by any real timestamp —
// used to fill an unused slot in visitRollupArms' two-range return without a conditional
// SQL shape.
func disabledVisitRange(anchor time.Time) visitRange {
	return visitRange{from: anchor, to: anchor.Add(-time.Nanosecond)}
}

// loadSiteLocationOrUTC loads an IANA zone by name, falling back to UTC on anything that
// does not load — the same substitution ProfileDayEndInstant and the rest of this surface's
// read path already make, never the reader's own zone (sites.timezone itself defaults to
// 'UTC', so an empty or malformed value degrading to UTC matches the column's own default).
func loadSiteLocationOrUTC(timezone string) *time.Location {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// visitRollupArms splits a requested [start, end] (end INCLUSIVE, matching every caller in
// this file) into the full site-local closed days per-day state may serve, as a half-open
// DATE range [closedFrom, closedTo), and up to TWO disjoint live instant ranges raw events
// must still cover (visitorStatePlanFor adds every closed day state cannot serve to them).
//
// ══════════════════════════════════════════════════════════════════════════
// 🔴 WHY TWO LIVE RANGES, NOT ONE — THE EDGE THE DASHBOARD ROLLUPS DO NOT HAVE.
// ══════════════════════════════════════════════════════════════════════════
// Every range the dashboard rollups ever see starts at site-local midnight (reader spec
// §1.1) — there is no partial FIRST day to design for there. The Visitors surface is
// different: resolveVisitorScope (internal/api/visitors.go) CLAMPS `start` forward to
// VisitorRangeFloor when the requested range reaches further back than the site can
// answer, and that floor is an INSTANT (the identity epoch, 26-08-2026 11:17:46 UTC, or a
// retention cutoff computed the same way) — not a calendar boundary. A clamped `start`
// therefore lands in the MIDDLE of a site-local day, and per-day state only ever holds
// WHOLE days, so that one day must be read raw no matter how far in the past it is. The
// second live range is the familiar one: "today" is never served from state (closed days
// only), so whatever the requested range still covers at or after site-local midnight of
// "now" is also read raw.
//
// These two ranges can both be non-empty at once (a years-old site's period=all request:
// a clamped, mid-day start AND an end reaching into today); the state plan carries them as
// disjoint raw ranges OR'd inside ONE statement's WHERE clause (database.VisitorRawRangesCH),
// never as separately-UNIONed reads, which would double-count any row an overlap could match
// twice.
//
// now is passed in (not read via time.Now() inside this function) purely so the split
// itself is unit-testable without a clock.
func visitRollupArms(start, end time.Time, loc *time.Location, now time.Time) (closedFrom, closedTo time.Time, live [2]visitRange) {
	localNow := now.In(loc)
	todayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)

	localStart := start.In(loc)
	startDay := time.Date(localStart.Year(), localStart.Month(), localStart.Day(), 0, 0, 0, 0, loc)
	aligned := localStart.Equal(startDay)

	closedFrom = startDay
	if !aligned {
		closedFrom = startDay.AddDate(0, 0, 1)
	}

	// 🔴 closedTo is bounded by BOTH "today" (a day never served from the rollup) AND the
	// request's own END — not today alone. A historical range narrower than "everything
	// through yesterday" (the common case: any named period other than "all time") must
	// never sum rollup days the caller did not ask for just because the site has written
	// more of them since.
	localEnd := end.In(loc)
	endDay := time.Date(localEnd.Year(), localEnd.Month(), localEnd.Day(), 0, 0, 0, 0, loc)
	endDayExclusive := endDay.AddDate(0, 0, 1)
	closedTo = todayStart
	if endDayExclusive.Before(closedTo) {
		closedTo = endDayExclusive
	}

	return visitRollupArmsFromSplit(start, end, startDay, todayStart, aligned, closedFrom, closedTo)
}

// visitRollupArmsFromSplit builds the two live arms from an already-decided [closedFrom,
// closedTo).
func visitRollupArmsFromSplit(start, end, startDay, todayStart time.Time, aligned bool, closedFrom, closedTo time.Time) (time.Time, time.Time, [2]visitRange) {
	var live [2]visitRange
	live[0] = disabledVisitRange(todayStart)
	live[1] = disabledVisitRange(todayStart)

	// Arm 0: the partial first day, only when start itself is not site-local midnight.
	if !aligned {
		dayEndInclusive := startDay.AddDate(0, 0, 1).Add(-time.Nanosecond)
		to := dayEndInclusive
		if end.Before(to) {
			to = end
		}
		if !to.Before(start) {
			live[0] = visitRange{from: start, to: to}
		}
	}

	// Arm 1: FROM closedTo onward, whenever the requested range reaches it — "whatever the
	// closed days do not cover, through the end of the request" (today, or nothing for a
	// historical range).
	if !end.Before(closedTo) {
		from := closedTo
		if start.After(from) {
			from = start
		}
		if !end.Before(from) {
			live[1] = visitRange{from: from, to: end}
		}
	}

	return closedFrom, closedTo, live
}

// live is the range as the ClickHouse seam's VisitorLiveRange.
func (r visitRange) live() VisitorLiveRange { return VisitorLiveRange{From: r.from, To: r.to} }
