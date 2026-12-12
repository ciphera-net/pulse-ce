// PULSE-282 Track A, Foundation lane (F4 "one build, many readers") — plan doc
// an internal note §2 F4.
//
// Today, a dashboard view issues one ClickHouse build (the response GetDashboardCH/
// GetDashboardCHFiltered already serve) PLUS four to eight Postgres requests for the SAME
// (site, range, filters) — Peak Hours, the full-list card overflow routes, campaigns, goals (plan
// §1.1). F4's whole point: the dashboard statement already computes every one of those cards (it
// always has — the statement is one scan, every card derived from the same `visits`/`nu`
// CTEs) — what was missing is somewhere to keep the FULL-SIZE typed result so a second route
// asking for the same (site, range, filters) a moment later reads it instead of re-running the
// four-stage statement from scratch.
//
// SharedBuildStore is that place. It is deliberately NOT keyed or sized by the caller's own
// requested `limit` — every list card (and campaigns, and the language-group derivation) the
// dashboard statement computes is bound by exactly ONE shared SQL parameter (`limit_n`,
// chLimitParam's own doc comment: every todaySinglePassDims entry except `country` uses "$6"/
// limit_n, including city/region/language/timezone, which read AS SMALL cards on the dashboard
// but up to 250 on their own full-list routes, Locations.tsx), so building "big enough for
// whoever asks" and truncating per-reader is the only shape that lets ONE statement execution
// serve a 10-row dashboard card and a 250-row full list identically. SharedBuildListLimit is that
// floor; GetOrBuild escalates past it on demand (a caller that legitimately wants more than the
// floor still gets a correct, if uncached-until-now, answer — never a short result).
//
// This package owns no HTTP, no Gin, no site/filter-compilation logic — a caller supplies its own
// BuildFunc (which already knows how to call GetDashboardCH or GetDashboardCHFiltered with the
// right TodaySinglePassInput and filter) and SharedBuildStore's only job is "have I already built
// this, recently enough, big enough — if not, build it once even under concurrent callers, keep
// it a bounded while, and hand every caller an accessor it can truncate down to its own need".
package chdash

import (
	"context"
	"sort"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// SharedBuildListLimit is the floor every shared build is made at, regardless of what the FIRST
// caller for a given key actually asked for — large enough to cover every known real reader's own
// full-list size (pulse-frontend `lib/swr/dashboard.ts`'s `fullListFetchers`, read at
// `origin/main` 04-10-2026: ContentStats/Sources/TechSpecs request 100 for pages, entry/exit
// pages, referrers, browsers, OS, devices and screen resolutions; Locations.tsx requests 250 for
// countries, cities, regions, languages, languages-grouped and timezones — the single larger of
// the two, since every one of those dimensions except `country` shares the SAME `limit_n`
// statement parameter with the 100-sized group, chLimitParam's own doc comment). A caller needing
// more than this (GetOrBuild's minLimit argument) still gets a correct answer — see its own doc
// comment — this constant only sets how big the FIRST, unconditional build is.
const SharedBuildListLimit = 250

// sharedBuildMaxEntries bounds SharedBuildStore's own memory footprint. Sized for the handful of
// (site, range, filters) combinations actually being actively viewed at once on a busy pod, not
// "every site" — see the package's own memory-cost note in this file's Go doc at the top of
// GetOrBuild for the worked-out per-entry byte estimate this bound is based on.
const sharedBuildMaxEntries = 64

// sharedBuildOpenTTL/sharedBuildClosedTTL implement plan §4.2 point 5's own freshness envelope
// ("closed days up to 5 min old, the open day up to 60s") for this cache specifically — the SAME
// envelope the dashboard's own Redis response cache already promises for the identical build, so
// this layer never serves staler data than that one would for the same request shape. Which TTL
// applies is a property of the REQUEST'S OWN RANGE (isOpenRange, computed by the caller: does
// `end` extend past "now"), not of this package's clock.
const (
	sharedBuildOpenTTL   = 60 * time.Second
	sharedBuildClosedTTL = 5 * time.Minute
)

// SharedBuildRetainLimit is the largest list size a build keeps the full freshness envelope at: the most any dashboard,
// public API or MCP list reads (internal/api's LimitMaxPages, 1,000). Only the member export asks for more (up to
// 50,001 rows per card for "All rows", R63 of 16-11-2026), and a build that large is kept for sharedBuildOversizeTTL
// at most: long enough for the export's own tables, read four at a time, to share it, and short enough that a few
// exports in a row cannot hold many megabytes of rows in a pod past the memory note above.
const SharedBuildRetainLimit = 1000

// sharedBuildOversizeTTL is how long a build over SharedBuildRetainLimit rows is served (see SharedBuildRetainLimit).
const sharedBuildOversizeTTL = 60 * time.Second

// SharedBuildKey identifies one canonical ClickHouse dashboard build: every input that can change
// its ANSWER. Deliberately excludes `limit` (SharedBuildListLimit's own doc comment: the whole
// point is that one build serves every limit up to however big it was made) and `interval`
// (SeriesHour/SeriesDay — today_single_pass.go's own doc comment — mean a single build already
// carries both grains, so a caller wanting "hour" and a caller wanting "day" for the identical
// range share one entry, never two).
type SharedBuildKey struct {
	SiteID string
	// Start/End are UTC UnixNano — a plain, comparable, zero-allocation map key component. Two
	// time.Time values representing the identical instant are NOT guaranteed == in Go (monotonic
	// reading, differing Location) so the raw time.Time type is never used as a map key anywhere
	// in this codebase's own dashboard cache either (cache.buildDashboardCacheKey formats to a
	// string for the same reason) — UnixNano sidesteps both problems without a string's own
	// allocation and formatting cost on every lookup.
	Start, End int64
	// FilterHash is cache.FilterHash(filters)'s own output, computed by the caller — this package
	// takes it as an opaque string rather than importing internal/cache (which itself imports
	// internal/database; chdash already does, so there is no cycle risk either way, but the hash
	// function belongs with the OTHER cache that already defines "how a filter set becomes one
	// short string", not duplicated here).
	FilterHash string
	// Live mirrors the dashboard build's own live/non-live split (dashboardBuildInput.live) — see
	// this field's own doc note in the plan: data is identical either way (both read the exact
	// same [Start, End)), this exists so a live-polling view's rapid-fire rebuilds never contend
	// in the SAME cache bucket as a slower-polling plain view of the identical range, which would
	// otherwise make one's eviction/TTL churn affect the other's hit rate for no data-correctness
	// reason at all.
	Live bool
	// MinuteSeries marks a build that carries the minute series (TodaySinglePassInput.
	// WantsMinuteSeries): every live build, and a non-live interval=minute build (the first three
	// hours of a site-local Today). Part of the key so a reader that needs the minute grain never
	// joins, or reads back, a build made without it (SeriesForInterval("minute") would be nil).
	MinuteSeries bool
	// Imported (PUL-17) is the build's imported-history merge (database.ImportedMerge.CacheKey):
	// "" for a build that merges nothing. Two readers of one (site, range, filters) whose import
	// gates decided differently — one with a ready copy to merge, one on a surface that withholds
	// the import's source (MCP), or one from before the copy went ready — get different answers,
	// so they must never share an entry or a flight.
	Imported string
}

// WithImported returns k keyed to the merge identified by importedKey ("" merges nothing).
func (k SharedBuildKey) WithImported(importedKey string) SharedBuildKey {
	k.Imported = importedKey
	return k
}

// WithMinuteSeries returns k marked as a build that carries the minute series.
func (k SharedBuildKey) WithMinuteSeries() SharedBuildKey {
	k.MinuteSeries = true
	return k
}

// NewSharedBuildKey builds a SharedBuildKey from the caller's own already-resolved range. start/
// end are normalised to UTC UnixNano here, once, so every caller (the dashboard build path, the
// Track A6 full-list arm) derives the identical key for the identical [start, end) regardless of
// which *time.Location each happened to be carrying.
func NewSharedBuildKey(siteID string, start, end time.Time, filterHash string, live bool) SharedBuildKey {
	return SharedBuildKey{SiteID: siteID, Start: start.UTC().UnixNano(), End: end.UTC().UnixNano(), FilterHash: filterHash, Live: live}
}

// SharedBuild is one cached build: the full-size typed result plus the bookkeeping every reader
// needs to know whether it can trust it for their OWN, possibly smaller or larger, request.
type SharedBuild struct {
	// Dash is the typed result, built at BuiltLimit (never less). Never mutate any slice or
	// pointee reachable from Dash — it is shared, read concurrently, by every caller holding this
	// *SharedBuild until it expires; every accessor below returns a freshly allocated slice of
	// POINTERS INTO Dash's own rows for a reader that wants a struct it owns, never Dash itself.
	Dash *database.TodayDashboard
	// SnapshotAt is the instant through which this build is known complete: the build's own
	// BuildResult.SnapshotAt when it reported one (a per-day-state merge reports its pinned
	// snapshot, min(watermark, every served-stale day's commit time)), otherwise the instant the
	// build finished (a raw build waited for the watermark to pass the request's own instant
	// before reading). Carried through so a reader that cares about freshness provenance (the
	// dashboard's Redis compare-and-set, the public surfaces' Q1 bounded-freshness ruling, plan §7
	// Q3) can use it without this package needing to know what a caller does with it.
	SnapshotAt time.Time
	// BuiltLimit is the TodaySinglePassInput.Limit this build actually ran with — never smaller
	// than SharedBuildListLimit (GetOrBuild's own floor) and never smaller than any minLimit a
	// caller has ever asked this entry to satisfy.
	BuiltLimit int
	// FromDaystate reports that per-day state answered this build (BuildResult.FromDaystate), not
	// the raw multi-stage build. A reader joining or hitting the entry learns which source served
	// it without having run the build itself (PULSE-338: the dashboard route's own
	// pulse_daystate_read_total outcome).
	FromDaystate bool
}

// truncate returns the first n elements of rows as a NEW slice — never rows itself, and never
// panics on n <= 0 or n >= len(rows) (both simply return the full/empty slice, the same
// defensive-slicing convention every ParseLimit-bounded caller in this codebase already relies
// on elsewhere: a limit this package did not itself validate must never be able to crash a
// shared, concurrently-read cache entry's reader).
//
// 🔑 rows == nil returns nil, never a non-nil empty slice (PULSE-282 Track A7/A10, found while
// wiring the goals card onto this same accessor shape): every Postgres leaf this router falls
// back to (GetTopPages, GetCampaigns, GetGoalCounts, …) declares its result slice as `var out
// []*T` and never assigns it when zero rows match, so a genuinely empty answer is nil on the
// Postgres side ALWAYS — `make([]T, 0)` is a real, observable divergence (`[]` vs `null` on the
// wire, and database.ShadowDiff's own `.nilness` check, chread_shadow_compare.go, catches exactly
// this) for the one input shape (rows is nil) this function used to special-case wrong.
func truncate[T any](rows []T, n int) []T {
	if rows == nil {
		return nil
	}
	if n < 0 {
		n = 0
	}
	if n >= len(rows) {
		out := make([]T, len(rows))
		copy(out, rows)
		return out
	}
	out := make([]T, n)
	copy(out, rows[:n])
	return out
}

// ─── Per-card accessors (PULSE-282 Track A6 and the other Track A build lanes) ───────────────────
//
// Every accessor truncates to limit — a lane building A5 (Peak Hours)/A7 (campaigns)/A10 (goals)
// on top of this file calls the matching one rather than reaching into b.Dash directly, so a
// later change to how rows are copied (e.g. pooling) only has one call site per card to update.

func (b *SharedBuild) TopPages(limit int) []*database.TopPage {
	return truncate(b.Dash.TopPages, limit)
}
func (b *SharedBuild) EntryPages(limit int) []*database.TopPage {
	return truncate(b.Dash.EntryPages, limit)
}
func (b *SharedBuild) ExitPages(limit int) []*database.TopPage {
	return truncate(b.Dash.ExitPages, limit)
}
func (b *SharedBuild) TopReferrers(limit int) []*database.TopReferrer {
	return truncate(b.Dash.TopReferrers, limit)
}
func (b *SharedBuild) Countries(limit int) []*database.CountryStat {
	return truncate(b.Dash.Countries, limit)
}
func (b *SharedBuild) Cities(limit int) []*database.CityStat { return truncate(b.Dash.Cities, limit) }
func (b *SharedBuild) Regions(limit int) []*database.RegionStat {
	return truncate(b.Dash.Regions, limit)
}
func (b *SharedBuild) Languages(limit int) []*database.LanguageStat {
	return truncate(b.Dash.Languages, limit)
}
func (b *SharedBuild) LanguageGroups(limit int) []*database.LanguageGroupStat {
	return truncate(b.Dash.LanguageGroups, limit)
}
func (b *SharedBuild) Timezones(limit int) []*database.TimezoneStat {
	return truncate(b.Dash.Timezones, limit)
}
func (b *SharedBuild) Browsers(limit int) []*database.BrowserStat {
	return truncate(b.Dash.Browsers, limit)
}
func (b *SharedBuild) OS(limit int) []*database.OSStat { return truncate(b.Dash.OS, limit) }
func (b *SharedBuild) Devices(limit int) []*database.DeviceStat {
	return truncate(b.Dash.Devices, limit)
}
func (b *SharedBuild) ScreenResolutions(limit int) []*database.ScreenResolutionStat {
	return truncate(b.Dash.ScreenResolutions, limit)
}
func (b *SharedBuild) Campaigns(limit int) []*database.CampaignStat {
	return truncate(b.Dash.Campaigns, limit)
}
func (b *SharedBuild) GoalCounts() []*database.GoalCountStat {
	// GoalCounts has its own independent statement parameter (GoalsLimit — internal/api's
	// chGoalsBuiltLimit, 1,000 since PUL-17), never limit_n, so there is nothing to truncate further here: a
	// reader that wants fewer truncates Dash.GoalCounts itself (PULSE-282 Track A10 does, down to
	// its own request's limit — chGoalsArm, internal/api/chread_goals.go).
	//
	// nil in, nil out (truncate's own doc comment on why this matters: GetGoalCounts' Postgres
	// leaf is nil, never `[]*GoalCountStat{}`, on zero rows) — this accessor predates truncate()
	// and had its own copy-loop with the identical always-non-nil bug; reusing truncate() here
	// both fixes that and keeps one definition of "copy, preserving nilness" for every accessor.
	return truncate(b.Dash.GoalCounts, len(b.Dash.GoalCounts))
}

// SeriesForInterval returns SeriesHour, SeriesDay or SeriesMinute (today_single_pass.go's own doc
// comment) for interval "hour"/"day"/"minute" respectively — the Peak Hours lane's (A5) own
// accessor; "minute" only on a build keyed SharedBuildKey.MinuteSeries; "week"/"month" (SeriesWeek/
// SeriesMonth) only on a per-day-state build of a range past the day grain's cap. Any other value
// (including "") returns nil: this package has no opinion on what a caller should do with an
// unrecognised interval, the same "never silently default" principle DailyStats' own
// Interval-gated population already follows.
func (b *SharedBuild) SeriesForInterval(interval string) []*database.DailyStat {
	switch interval {
	case "hour":
		return truncate(b.Dash.SeriesHour, len(b.Dash.SeriesHour))
	case "day":
		return truncate(b.Dash.SeriesDay, len(b.Dash.SeriesDay))
	case "minute":
		// Present only on a build keyed MinuteSeries (SharedBuildKey.MinuteSeries); every caller
		// that asks for "minute" builds or reads under that key, so this is never a build made
		// without the minute arm.
		return truncate(b.Dash.SeriesMinute, len(b.Dash.SeriesMinute))
	case "week":
		// Present only on a per-day-state build whose range is past the day grain's cap and
		// resolves to weeks (database.LongRangeInterval); nil on every other build, which a
		// reader must treat as "not built".
		return truncate(b.Dash.SeriesWeek, len(b.Dash.SeriesWeek))
	case "month":
		return truncate(b.Dash.SeriesMonth, len(b.Dash.SeriesMonth))
	default:
		return nil
	}
}

// BuildFunc runs ONE ClickHouse dashboard build at exactly limit (TodaySinglePassInput.Limit —
// CountryLimit/GoalsLimit are the caller's own concern, unrelated to this package's floor) and
// returns its typed result. The caller already knows whether this is an unfiltered
// (GetDashboardCH) or filtered (GetDashboardCHFiltered) build, which snapshotAt/watermarkBudget to
// use, and which *Client to call — SharedBuildStore never constructs any of that itself, so it has
// no dependency on CompiledDashboardFilter or any other internal/api-only type.
type BuildFunc func(ctx context.Context, limit int) (BuildResult, error)

// BuildResult is one BuildFunc run's output.
type BuildResult struct {
	Dash *database.TodayDashboard
	// SnapshotAt is the instant through which Dash is known complete, when the build knows it (a
	// per-day-state merge: its pinned snapshot). Zero means "not known": GetOrBuild then stamps
	// the instant the build finished, as it always has. A value after that instant is clamped to
	// it — a build never claims to be fresher than the moment it returned.
	SnapshotAt time.Time
	// FromDaystate: per-day state answered the build (SharedBuild.FromDaystate).
	FromDaystate bool
}

type sharedBuildEntry struct {
	build     *SharedBuild
	expiresAt time.Time
}

// SharedBuildStore is the bounded, in-process (pod-local, never Redis) cache GetOrBuild reads and
// writes. Pod-local is a deliberate choice, not a corner cut: every entry is reproducible from
// ClickHouse at any time (it is a cache of a read, never of record), the key space windows apply
// (sharedBuildOpenTTL/sharedBuildClosedTTL) are short enough that cross-pod staleness would never
// exceed what plan §4.2 point 5 already promises for the SAME data through the Redis dashboard
// cache, and a pod-local map needs no serialisation of database.TodayDashboard's pointer-heavy
// shape — the existing Redis DashboardCache already carries the JSON-encoded, FINAL, per-request
// response; this cache exists one layer below that, to avoid the ClickHouse round trip itself, not
// to replace the Redis cache's own cross-pod sharing.
//
// Memory cost at production shape (plan's own request: "state its memory cost... and bound it"):
// chDashboardRangeEligible admits only ranges <= DASHBOARD_CH_MAX_RANGE (default 25h — plan §1.2.4),
// so SeriesHour is at most ~25 rows and SeriesDay 1-2; every list card is capped at
// SharedBuildListLimit (250) rows of a few string/float fields each, roughly 150-250 bytes per
// row once the Go struct's own pointers and slice headers are counted — about 12 such cards, so
// ~250 * 250B * 12 ≈ 750 KB per entry at the worst case (every card at its own ceiling
// simultaneously, which no real site hits on every card at once), call it ~1 MB/entry rounding
// generously for goals/campaigns/series/scroll/stats. At sharedBuildMaxEntries (64) that is a
// ~64 MB ceiling — a small, fixed addition against the server's existing several-GiB budget (R2),
// and strictly SMALLER per-entry than #960's own measured per-query ch_marks cost (~0.6-0.73 GiB
// transient, never retained) this cache's whole purpose is to avoid re-paying.
type SharedBuildStore struct {
	mu      sync.Mutex
	entries map[SharedBuildKey]*sharedBuildEntry
	sf      singleflight.Group
}

// NewSharedBuildStore constructs an empty store. Called once at boot (cmd/server/main.go) and
// threaded through DashboardEngineConfig.SharedBuilds — never per-request.
func NewSharedBuildStore() *SharedBuildStore {
	return &SharedBuildStore{entries: make(map[SharedBuildKey]*sharedBuildEntry)}
}

// lookup returns an unexpired entry for key whose BuiltLimit already covers minLimit, or
// (nil, false). Callers hold s.mu is NOT required/taken here — lookup takes it itself, so it is
// safe to call both from GetOrBuild's own fast path and again from inside the singleflight
// closure (the "did someone else just finish while I was queued" re-check).
func (s *SharedBuildStore) lookup(key SharedBuildKey, minLimit int) (*SharedBuild, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(e.expiresAt) {
		delete(s.entries, key)
		return nil, false
	}
	if e.build.BuiltLimit < minLimit {
		// Limit escalation (this file's own package doc comment): a cached build exists but was
		// never asked to carry enough rows for THIS caller. Left in place (not evicted) — a
		// concurrent smaller-limit reader can still use it — the eventual store() call below with
		// the bigger limit simply overwrites this key once the escalated build completes.
		return nil, false
	}
	return e.build, true
}

// Peek returns the cached build for key when one is live and carries at least minLimit rows per
// list card, WITHOUT building on a miss and without joining an in-flight build: a reader that
// needs one small card (the narrow /stats and /daily day-state reads, PULSE-338) uses an existing
// build for free and otherwise reads only what it needs, never the whole dashboard.
func (s *SharedBuildStore) Peek(key SharedBuildKey, minLimit int) (*SharedBuild, bool) {
	return s.lookup(key, minLimit)
}

// store installs build under key with the freshness envelope isOpenRange selects
// (sharedBuildOpenTTL/sharedBuildClosedTTL), evicting first if the store is at its bound. A build over
// SharedBuildRetainLimit rows (the member export's large lists) is kept for sharedBuildOversizeTTL at most.
func (s *SharedBuildStore) store(key SharedBuildKey, build *SharedBuild, isOpenRange bool) {
	ttl := sharedBuildTTL(build.BuiltLimit, isOpenRange)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictLocked()
	s.entries[key] = &sharedBuildEntry{build: build, expiresAt: sharedBuildExpiry(build.SnapshotAt, time.Now(), ttl)}
}

// sharedBuildTTL is how long a build made at builtLimit rows is served: the open or closed range's envelope, and never
// longer than sharedBuildOversizeTTL for a build over SharedBuildRetainLimit rows.
func sharedBuildTTL(builtLimit int, isOpenRange bool) time.Duration {
	ttl := sharedBuildClosedTTL
	if isOpenRange {
		ttl = sharedBuildOpenTTL
	}
	if builtLimit > SharedBuildRetainLimit && ttl > sharedBuildOversizeTTL {
		ttl = sharedBuildOversizeTTL
	}
	return ttl
}

// sharedBuildExpiry is when an entry stored at now stops being served: ttl after the build's own
// SnapshotAt, never later than ttl after now. A raw build's SnapshotAt is the instant it finished,
// so nothing changes for it; a per-day-state build's is its pinned snapshot, which on the open day
// can already be up to chdash.DaystateOpenFreshnessBound old — counting the TTL from storage would
// let such an entry be served up to TTL + bound after its data, outside the open-range envelope
// sharedBuildOpenTTL exists to keep. A zero SnapshotAt counts from now.
func sharedBuildExpiry(snapshotAt, now time.Time, ttl time.Duration) time.Time {
	if snapshotAt.IsZero() || snapshotAt.After(now) {
		return now.Add(ttl)
	}
	return snapshotAt.Add(ttl)
}

// evictLocked bounds s.entries to sharedBuildMaxEntries, called with s.mu already held. First
// drops every already-expired entry (a lookup()-independent sweep — an entry nobody has read
// since it expired would otherwise sit in the map until its own key is looked up again, which may
// never happen for a range nobody revisits). If that alone is not enough, drops the single entry
// with the EARLIEST expiresAt — a plain O(n) scan over at most sharedBuildMaxEntries (64) items,
// which costs nothing measurable next to a ClickHouse round trip and needs no separate
// linked-list/LRU bookkeeping on the hot path.
func (s *SharedBuildStore) evictLocked() {
	if len(s.entries) < sharedBuildMaxEntries {
		return
	}
	now := time.Now()
	for k, e := range s.entries {
		if now.After(e.expiresAt) {
			delete(s.entries, k)
		}
	}
	if len(s.entries) < sharedBuildMaxEntries {
		return
	}
	var oldestKey SharedBuildKey
	var oldestAt time.Time
	first := true
	for k, e := range s.entries {
		if first || e.expiresAt.Before(oldestAt) {
			oldestKey, oldestAt, first = k, e.expiresAt, false
		}
	}
	if !first {
		delete(s.entries, oldestKey)
		metrics.DashboardSharedBuildTotal.WithLabelValues("evicted").Inc()
	}
}

// sharedBuildSFKey is the singleflight key: siteID + the numeric key fields + the ESCALATED limit
// (never the raw minLimit) + shadow + the ESCALATED limit — two callers racing for the same key
// but different minLimits must still share ONE build when their escalated limits agree (the
// common case: almost every real caller's minLimit is <= SharedBuildListLimit, so they all
// escalate to the identical floor and share one flight), and must NOT share when one genuinely
// needs a bigger build than the other (a rare caller asking for limit > SharedBuildListLimit gets
// its own flight at its own size, never silently capped to a smaller in-flight build).
//
// 🔑 PULSE-291 review finding 1 (pulse-backend#1005): `shadow` keeps a SHADOW-originated flight
// (routeRead's detached, non-blocking Track A comparison) from EVER being the one a LIVE caller
// joins, and vice versa. SharedBuildKey itself (the cache key `store`/`lookup` use) deliberately
// carries no such dimension — a build, once it exists, is equally valid data for either caller,
// and splitting the CACHE by shadow/live would pointlessly double ClickHouse load for the common
// case where both arrive to a hit. The bug this guards against is narrower and only bites a
// concurrent MISS: `gatedBuild` (dashboard_engine.go) branches on `analytics.IsShadowRead(bctx)`
// to choose a non-blocking, yield-to-live admission for a shadow attempt vs the ordinary blocking
// wait for a live one — but `bctx` here is the ONE goroutine singleflight.Group.Do actually runs
// the closure with, i.e. whichever caller's own GetOrBuild call happened to register first for a
// given key. Before this field existed, a shadow attempt that won that race became the sole
// caller of `gatedBuild`, and EVERY follower waiting on the same flight — including an ordinary
// live `/dashboard` request for the identical site/range/filters, which hardcodes the same `live`
// key field as every Track A shadow arm — inherited the shadow admission policy's own
// non-blocking decline (analytics.ErrShadowLiveBusy) as if it were its OWN gate result, even
// though that live caller never itself touched acquireDashboardCHLiveSlot's blocking wait at all.
// Folding `shadow` in here means a shadow-led flight can only ever be joined by another shadow
// caller, and a live-led flight only by another live caller — each still dedupes among its own
// kind exactly as before, and a successfully built, CACHED entry is still shared across both the
// moment either kind asks for it again (lookup() happens before sf.Do, unaffected by this key).
//
// The caller's build SOURCE (api's sharedBuildDaystateFirst vs sharedBuildRawOnly) is deliberately
// NOT in this key (PULSE-349 review): unlike shadow admission, it changes no error a follower
// inherits — a day-state-first leader that cannot use state builds raw — only which engine
// produced an equivalent answer (TestOpenDayStateMatchesRawBuildForToday), at most
// DaystateOpenFreshnessBound old, which is exactly what a cache HIT already hands a raw-only
// caller. Splitting the flight would build the same key twice concurrently.
func sharedBuildSFKey(key SharedBuildKey, limit int, shadow bool) string {
	live := int8(0)
	if key.Live {
		live = 1
	}
	shadowFlag := int8(0)
	if shadow {
		shadowFlag = 1
	}
	// A fixed-shape numeric encoding, not fmt.Sprintf: this runs on every GetOrBuild miss and the
	// field values are never attacker-controlled free text (siteID is a UUID string, FilterHash is
	// this codebase's own hash output), so there is nothing here worth the extra allocation a
	// format string costs for no additional safety.
	// * PUL-17: the imported merge is part of the flight's identity too — a flight is joined only
	// * by readers whose answer it is (SharedBuildKey.Imported).
	return key.SiteID + "\x00" + itoa64(key.Start) + "\x00" + itoa64(key.End) + "\x00" + key.FilterHash + "\x00" + itoa64(int64(live)) + "\x00" + itoa64(int64(limit)) + "\x00" + itoa64(int64(shadowFlag)) + "\x00" + key.Imported
}

// itoa64 avoids importing strconv's whole surface for one call site — kept trivial and dependency
// free on purpose (base-10, handles negative, no leading zeros).
func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// GetOrBuild returns a build for key that is guaranteed to carry at least minLimit rows per
// limit_n-bound card (SharedBuildListLimit's own doc comment on which cards those are): a cached,
// unexpired, big-enough entry (a "hit" — no ClickHouse call at all), or the result of running
// build at max(minLimit, SharedBuildListLimit) — once, even under concurrent callers for the
// identical key (singleflight), after which it is cached under isOpenRange's own TTL class for
// the next reader. isOpenRange is the caller's own "does this range extend past now" — F4's plan
// text's own open/closed freshness split, computed once by the caller (which already knows its
// own EndDate vs time.Now()) rather than re-derived here from a possibly-already-UTC-converted
// key.
//
// Never returns fewer rows than minLimit's own caller asked for: a key whose cached entry was
// built smaller is treated as a miss and rebuilt bigger (limit escalation, lookup's own doc
// comment) — this is the ONE thing GetOrBuild refuses to short-change a caller on, in exchange for
// potentially re-running the statement when a later caller's own need grows.
//
// shadow is folded into the SINGLEFLIGHT key only (sharedBuildSFKey's own doc comment, PULSE-291
// review finding 1) — never into the cache key, so a build either kind completes still satisfies
// a later caller of the OTHER kind on the very next lookup() hit. Every caller passes its own
// analytics.IsShadowRead(ctx) (sharedBuildOrDirect does; every direct test caller that is not
// exercising this split passes false, i.e. "behaves as a live caller for flight-sharing purposes").
func (s *SharedBuildStore) GetOrBuild(ctx context.Context, key SharedBuildKey, minLimit int, isOpenRange bool, shadow bool, build BuildFunc) (*SharedBuild, error) {
	limit := minLimit
	if limit < SharedBuildListLimit {
		limit = SharedBuildListLimit
	}

	if cached, ok := s.lookup(key, minLimit); ok {
		metrics.DashboardSharedBuildTotal.WithLabelValues("hit").Inc()
		return cached, nil
	}

	sfKey := sharedBuildSFKey(key, limit, shadow)
	// ran is set true ONLY inside the closure below, and the closure runs on, at most, ONE of the
	// (possibly many) concurrent GetOrBuild calls racing for sfKey — singleflight.Group.Do's own
	// contract. Every OTHER call's own closure (a fresh one, created fresh per GetOrBuild
	// invocation) is simply never invoked, so ITS OWN `ran` stays false — a precise, local way to
	// tell "I am the one goroutine that actually called build()" from "I merely waited for it",
	// independent of singleflight's own `shared` return value below (which, by its own doc
	// comment, reports whether the result was shared with ANYONE, so it can read true even for the
	// one goroutine that DID run the closure, whenever a follower joined before it returned).
	ran := false
	v, err, shared := s.sf.Do(sfKey, func() (interface{}, error) {
		ran = true
		// Re-check under singleflight: a build for this exact (key, limit) may have completed
		// between this goroutine's own lookup() miss above and winning the flight.
		if cached, ok := s.lookup(key, minLimit); ok {
			return cached, nil
		}
		res, buildErr := build(ctx, limit)
		if buildErr != nil {
			metrics.DashboardSharedBuildTotal.WithLabelValues("miss_build_error").Inc()
			return nil, buildErr
		}
		sb := &SharedBuild{Dash: res.Dash, SnapshotAt: BuildSnapshotAt(res.SnapshotAt, time.Now()), BuiltLimit: limit, FromDaystate: res.FromDaystate}
		s.store(key, sb, isOpenRange)
		metrics.DashboardSharedBuildTotal.WithLabelValues("miss_build_ok").Inc()
		return sb, nil
	})
	if err != nil {
		if !ran {
			// 🔑 F4 review major finding 3: this goroutine never called build() itself (ran is
			// false) — it only blocked on singleflight.Do waiting for the ONE goroutine that did,
			// which failed. Every follower waiting on that same flight gets the IDENTICAL error for
			// a reason that is the LEADER's own (its ctx, its chTimeout), never its own request's —
			// counted separately from miss_build_error (which fires exactly once per failed build,
			// inside the closure, regardless of how many followers were waiting on it) so this new
			// cross-request failure-correlation channel is visible on its own, rather than silently
			// inflating whichever ordinary fallback-reason metric the caller attributes this error
			// to. Deliberately NOT keyed on the `shared` return value above: shared can be true for
			// the leader itself too (a follower joining before the leader's own call returns), which
			// would double-count the one goroutine that already has its own miss_build_error sample.
			metrics.DashboardSharedBuildTotal.WithLabelValues("joined_error").Inc()
		}
		return nil, err
	}
	if shared {
		// This goroutine did not itself call build() — singleflight.Do handed it the LEADER's own
		// result. Counted separately from miss_build_ok/hit so "how often did a build actually run
		// vs just get shared" is visible without conflating it with either.
		metrics.DashboardSharedBuildTotal.WithLabelValues("joined").Inc()
	}
	return v.(*SharedBuild), nil
}

// BuildSnapshotAt is the SharedBuild.SnapshotAt of a build that finished at done: its own
// BuildResult.SnapshotAt (reported) when it gave one no later than done, otherwise done. Exported
// so internal/api's uncached path (no SharedBuildStore) stamps a reported snapshot the same way.
func BuildSnapshotAt(reported, done time.Time) time.Time {
	if reported.IsZero() || reported.After(done) {
		return done
	}
	return reported
}

// Keys returns the current entries' keys, sorted for determinism — test-only introspection (no
// production caller needs this; GetOrBuild is the whole public surface otherwise), kept here
// rather than in a _test.go file so a test in ANY package that imports chdash (internal/api's own
// shared-build tests, for example) can assert on store contents without reaching into unexported
// fields across a package boundary.
func (s *SharedBuildStore) Keys() []SharedBuildKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]SharedBuildKey, 0, len(s.entries))
	for k := range s.entries {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SiteID != out[j].SiteID {
			return out[i].SiteID < out[j].SiteID
		}
		return out[i].Start < out[j].Start
	})
	return out
}

// Len reports the current entry count — test/metrics introspection, same rationale as Keys.
func (s *SharedBuildStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}
