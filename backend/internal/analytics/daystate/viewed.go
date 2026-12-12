package daystate

import (
	"sync"
	"time"
)

// RecordViewed/LastViewed/RecentlyViewedSites (PULSE-260) are the shared, in-process primitive
// the design's own scheduling rule depends on: "Priority: the open day of recently viewed sites,
// then yesterday, recent closed days, and the backfill" (schema.go's package doc; design §4.1
// "Scheduling"). This package owns no scheduler of its own — nothing here decides WHEN to build
// anything — only the shared record a read path writes to and a future builder/scheduler (not
// part of this change) would read from, so the two sides agree on one shape from day one instead
// of the scheduler inventing its own tracking the day it is built.
//
// In-process and UNPERSISTED, deliberately: a pod restart losing "recently viewed" is harmless —
// it only ever narrows a PRIORITY (which site's open day is worth keeping warm), never a
// correctness fact. The read path's own on-demand build (chdash's daystate read path) is what
// keeps every response exact regardless of whether this record is warm, cold, or has just been
// wiped by a restart.

var (
	viewedMu    sync.Mutex
	viewedSites = map[string]time.Time{}
)

// RecordViewed marks siteID as viewed at `at`, keeping the latest instant if called more than
// once (a flood of requests for the same site must not regress its own last-viewed time via
// out-of-order goroutine completion).
func RecordViewed(siteID string, at time.Time) {
	viewedMu.Lock()
	defer viewedMu.Unlock()
	if prev, ok := viewedSites[siteID]; !ok || at.After(prev) {
		viewedSites[siteID] = at
	}
}

// LastViewed returns the last RecordViewed instant for siteID, or the zero time if this process
// has never recorded one (either genuinely never viewed, or lost to a restart — the two are
// indistinguishable here on purpose, since neither one should ever be read as a correctness
// signal, only a priority hint).
func LastViewed(siteID string) time.Time {
	viewedMu.Lock()
	defer viewedMu.Unlock()
	return viewedSites[siteID]
}

// RecentlyViewedSites returns every site RecordViewed has seen within `within` of now, in no
// particular order — the enumeration a future scheduler's "recently viewed sites" priority
// (design §4.1) would walk. Returns an empty, non-nil slice when nothing qualifies.
func RecentlyViewedSites(now time.Time, within time.Duration) []string {
	viewedMu.Lock()
	defer viewedMu.Unlock()
	cutoff := now.Add(-within)
	out := make([]string, 0, len(viewedSites))
	for id, at := range viewedSites {
		if at.After(cutoff) {
			out = append(out, id)
		}
	}
	return out
}

// resetViewedForTest clears every recorded site — test-only, so one test's RecordViewed calls
// can never leak into another's RecentlyViewedSites assertions (package-level state shared by
// every test in this package otherwise would).
func resetViewedForTest() {
	viewedMu.Lock()
	defer viewedMu.Unlock()
	viewedSites = map[string]time.Time{}
}
