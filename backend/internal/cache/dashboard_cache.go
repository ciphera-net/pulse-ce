// * Package cache provides Redis-based caching for dashboard data
// * to eliminate N+1 query patterns and improve scalability
package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

const (
	// * DashboardCacheTTL is the cache TTL for unfiltered, open-range dashboard data (60s
	// * matches the frontend's 60s refresh interval) — also the class minimum ResolveDashboardTTL
	// * clamps an open range's cost-proportional TTL to (PULSE-235).
	// *
	// * 🔴 EXPORTED on purpose, same reasoning as LiveWindowCacheTTL below: the dashboard warmer
	// * (internal/api/dashboard_warmer.go) recomputes what TTL ITS OWN writes get, to size its
	// * refresh threshold against the real number rather than a second hard-coded 60s that could
	// * drift from this one.
	DashboardCacheTTL = 60 * time.Second

	// * Cache key prefix for dashboard data.
	// *
	// * 🔴 v2 since PULSE-103 (M4-a): the cached `imported` / `imported_cards` changed shape — a
	// * string with nothing to say is null now, never "". A v1 entry decodes into the new type
	// * without error (a "" becomes a pointer to ""), so a hit written before the deploy would
	// * be served in the OLD shape for up to its TTL. A new prefix makes every pre-deploy entry
	// * unreachable instead. Bump it again whenever a cached field changes shape.
	dashboardCacheKeyPrefix = "pulse:dashboard:v2"

	// * Cache TTL for filtered dashboard data (shorter since filter combos are numerous)
	filteredCacheTTL = 30 * time.Second

	// * Cache TTL for real-time visitor count
	realtimeCacheTTL = 5 * time.Second

	// * LiveWindowCacheTTL is the cache TTL for a ROLLING LIVE WINDOW dashboard (?minutes=N).
	// *
	// * 5s, not 60s, and the difference is the whole feature: a live view refetches
	// * rapidly (the dashboard polls it, PULSE-223), and a 60s entry would hand that
	// * refetch an identical payload for up to a minute — the dashboard would sit
	// * visibly still while the orb pulsed. 5s still collapses a burst of tabs into
	// * one fan-out, which is what the cache is for here.
	// *
	// * ⚠️ The TTL alone is not enough: the ordinary dashboard key formats its dates as
	// * YYYY-MM-DD, so every rolling window on the same day would collide on one key. The
	// * caller must key a live window finely enough to roll with the clock — see the
	// * isLive branch of dashboardCacheKeyParts (internal/api/stats.go).
	// *
	// * 🔴 EXPORTED on purpose (PULSE-223): that isLive branch quantizes its cache key to
	// * exactly this duration (`startDate.Truncate(LiveWindowCacheTTL)`), so the key
	// * changes precisely as often as an entry expires — never more often (which wasted a
	// * full 21-query rebuild on every poll even when the window hadn't moved a whole
	// * bucket) and never less (which would serve a bucket's first build past its own
	// * TTL's promise). Two independent constants that had to "agree" is exactly how this
	// * drifted the first time — one shared constant cannot drift from itself.
	LiveWindowCacheTTL = 5 * time.Second

	// * closedRangeCacheTTL is the TTL for a dashboard entry whose date range ends strictly
	// * before the start of the site's current day (PULSE-232) — a "closed" range, as opposed
	// * to an "open" one that still touches today. It applies to BOTH filtered and unfiltered
	// * closed entries, overriding DashboardCacheTTL/filteredCacheTTL for them: a closed range
	// * cannot gain a new raw event (the tracker cannot backdate a pageview), so the churn that
	// * justifies a 30-60s TTL for an open range does not apply to it.
	// *
	// * A closed range is not IMMUTABLE, though, which is why this is 5 minutes and not longer
	// * (and PULSE-232 caps it there): it can still change through exactly three background
	// * actors, each re-measured here rather than assumed —
	// *
	// *  1. Cerberus's reconciliation sweep (internal/cerberus/evaluator.go: sweepInt = 5 *
	// *     time.Minute, ticked at line ~704, dispatching reconcileQuarantinedSessions at line
	// *     ~750) restores a session from quarantine, or releases a mark, when a late
	// *     engagement signal lands inside "the ordinary appeal window" (evaluator.go:292) —
	// *     this is the sweep that can change which events a closed day's RAW query sees, and
	// *     it cannot do so more than once every 5 minutes.
	// *  2. The rollup writer (internal/aggregator/aggregator.go: NewAggregator* is given
	// *     time.Minute in cmd/server/main.go, and recomputeDays = 3 keeps rewriting today,
	// *     yesterday and the day before every tick) picks up whatever (1) just changed within
	// *     at most a minute — but it has nothing NEW to pick up between two reconciliation
	// *     sweeps, so it never tightens this bound.
	// *  3. An import (PULSE-83) can backfill a closed day's provenance, but it is an
	// *     operator-triggered, aperiodic action with no cadence to bound a TTL against — the
	// *     same 5 minutes a dashboard view would otherwise wait for the reconciliation sweep
	// *     is an acceptable bound on seeing it too.
	// *
	// * So 5 minutes is not an arbitrary "long enough": it is the cadence of the FASTEST
	// * background actor that can change a closed day's numbers (1), and caching for exactly
	// * that long adds no staleness beyond what the system's own correction loop already
	// * allows between two of its own runs.
	closedRangeCacheTTL = 5 * time.Minute
)

// * DashboardTTLClass says how fast a dashboard cache entry's underlying data can change,
// * which is what decides its TTL (SetDashboard) — never the client, and never guessed from
// * the request shape (filtered vs. not) alone. GetDashboardHandler/the warmer resolve it
// * once, from the already-computed date range, before calling SetDashboard.
type DashboardTTLClass int

const (
	// * DashboardRangeOpen is the default: the range touches the site's current day (or is a
	// * custom range whose end has not yet passed site-local midnight), so a raw event can
	// * still land in it before the next refresh. Filtered and unfiltered open entries keep
	// * their existing DashboardCacheTTL/filteredCacheTTL split, unchanged by PULSE-232.
	DashboardRangeOpen DashboardTTLClass = iota
	// * DashboardRangeClosed is a range that ends strictly before the start of the site's
	// * current day (site-local) — see closedRangeCacheTTL for its TTL and the reasoning.
	DashboardRangeClosed
	// * DashboardRangeLive is a rolling live window (?minutes=N): always keeps
	// * LiveWindowCacheTTL, exactly as before PULSE-232. A live window's end is `now`, so it
	// * is never closed — this class exists so the caller does not have to re-derive that.
	DashboardRangeLive
)

// * DashboardCache provides caching for dashboard data
type DashboardCache struct {
	client *redis.Client
}

// * NewDashboardCache creates a new dashboard cache instance
// * The provided Redis client's lifecycle is managed by the caller
func NewDashboardCache(client *redis.Client) *DashboardCache {
	return &DashboardCache{client: client}
}

// * Close is a no-op; the shared Redis client lifecycle is managed by the caller
func (c *DashboardCache) Close() error {
	return nil
}

// * buildDashboardCacheKey creates a cache key for dashboard data.
// * When filterHash is non-empty, it's appended to scope filtered results separately.
// *
// * limit is part of the key because it changes the response body: every breakdown
// * in DashboardCachedData is truncated to it. Two callers asking for the same
// * site/range/interval/filters but different limits are asking for different
// * payloads, and without this they share one entry — whoever misses the cache
// * serves the other's row count with a 200 and no indication of truncation.
func buildDashboardCacheKey(siteID, startDate, endDate, interval string, limit int, filterHash string) string {
	if filterHash != "" {
		return fmt.Sprintf("%s:%s:%s:%s:%s:l:%d:f:%s", dashboardCacheKeyPrefix, siteID, startDate, endDate, interval, limit, filterHash)
	}
	return fmt.Sprintf("%s:%s:%s:%s:%s:l:%d", dashboardCacheKeyPrefix, siteID, startDate, endDate, interval, limit)
}

// * FilterHash produces a short deterministic hash for a set of dimension filters.
// * Filters are sorted by dimension+operator to ensure the same logical filters always
// * produce the same hash regardless of query parameter order.
func FilterHash(filters []database.DimensionFilter) string {
	if len(filters) == 0 {
		return ""
	}
	h := sha256.Sum256([]byte(filterCanonical(filters)))
	return hex.EncodeToString(h[:8]) // * 16-char hex (64-bit) — collision-safe for cache keys
}

// filterCanonical is FilterHash's canonical text: each filter as dimension|operator|values (values sorted,
// joined with ";"), the filters sorted, joined with ",".
func filterCanonical(filters []database.DimensionFilter) string {
	parts := make([]string, len(filters))
	for i, f := range filters {
		vals := make([]string, len(f.Values))
		copy(vals, f.Values)
		sort.Strings(vals)
		parts[i] = fmt.Sprintf("%s|%s|%s", f.Dimension, f.Operator, strings.Join(vals, ";"))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// PageFilterHash is FilterHash for a page's filters with their event conditions (database.PageFilters), and
// like FilterHash it is the Redis key's, the singleflight key's and the shared build's filter part. With no
// event condition it is FilterHash(pf.Dimensions), byte for byte, so the key of every filter in use before
// event conditions existed stays where it is. With one, the conditions join the canonical text in a form of
// their own (eventConditionCanonical): every field written, each text and each list with its length, the
// values and the conditions sorted. So two conditions that differ in any one field hash apart, two lists
// cannot run together, and neither the order of the values nor the order of the conditions moves the key
// (any of the values matches, and every condition must hold).
func PageFilterHash(pf database.PageFilters) string {
	if len(pf.Events) == 0 && !pf.Any {
		return FilterHash(pf.Dimensions)
	}
	canonical := filterCanonical(pf.Dimensions)
	if len(pf.Events) > 0 {
		conds := make([]string, len(pf.Events))
		for i, c := range pf.Events {
			conds[i] = eventConditionCanonical(c)
		}
		sort.Strings(conds)
		canonical += "\x00events\x00" + strings.Join(conds, "\x00")
	}
	// "Match any" (database.PageFilters.Any) is another page from "Match all" on the same filters: it leads the
	// canonical text, so the two never share a key, and a page without it keeps the key it always had.
	if pf.Any {
		canonical = "any\x00" + canonical
	}
	h := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(h[:8])
}

// eventConditionCanonical writes every field of c: the negation, the match, the bare form's events, the
// property form's event and key, and the values, each text as <length>:<text> and each list as
// <count>#<items> with its items sorted.
func eventConditionCanonical(c database.EventCondition) string {
	var b strings.Builder
	text := func(s string) {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
	}
	list := func(vs []string) {
		sorted := append([]string(nil), vs...)
		sort.Strings(sorted)
		b.WriteString(strconv.Itoa(len(sorted)))
		b.WriteByte('#')
		for _, v := range sorted {
			text(v)
		}
	}
	if c.Negate {
		b.WriteString("n1")
	} else {
		b.WriteString("n0")
	}
	text(c.Match)
	list(c.Events)
	text(c.Event)
	text(c.Key)
	list(c.Values)
	return b.String()
}

// * DashboardCachedData holds all pre-computed dashboard data
type DashboardCachedData struct {
	Site             *database.Site           `json:"site"`
	Stats            *database.Stats          `json:"stats"`
	RealtimeVisitors int                      `json:"realtime_visitors"`
	DailyStats       []*database.DailyStat    `json:"daily_stats"`
	TopPages         []*database.TopPage      `json:"top_pages"`
	EntryPages       []*database.TopPage      `json:"entry_pages"`
	ExitPages        []*database.TopPage      `json:"exit_pages"`
	TopReferrers     []*database.TopReferrer  `json:"top_referrers"`
	Countries        []*database.CountryStat  `json:"countries"`
	Cities           []*database.CityStat     `json:"cities"`
	Regions          []*database.RegionStat   `json:"regions"`
	Languages        []*database.LanguageStat `json:"languages"`
	// LanguageGroups: see api.DashboardResponse.LanguageGroups. Cached with the other cards —
	// PULSE-173's grouped Languages view is its own query and must not be recomputed on a hit
	// while Languages is served from cache, or the two would disagree about the range.
	LanguageGroups    []*database.LanguageGroupStat     `json:"language_groups"`
	Timezones         []*database.TimezoneStat          `json:"timezones"`
	Browsers          []*database.BrowserStat           `json:"browsers"`
	OS                []*database.OSStat                `json:"os"`
	Devices           []*database.DeviceStat            `json:"devices"`
	ScreenResolutions []*database.ScreenResolutionStat  `json:"screen_resolutions"`
	GoalCounts        []*database.GoalCountStat         `json:"goal_counts,omitempty"`
	ScrollDepth       *database.ScrollDepthDistribution `json:"scroll_depth,omitempty"`
	Channels          []*database.ChannelStat           `json:"channels"`
	// 🔴 Campaigns was ADDED 02-09-2026 the same day the field joined the
	// payload — and its absence here is exactly the bug that shipped that
	// morning: this struct is a hand-enumerated copy of DashboardResponse, so
	// a field added there and not here is silently STRIPPED on every cache
	// hit. First-hit responses carried campaign rows, every hit inside the
	// 60s TTL served them empty, and the flapping read as a data bug. The
	// api package's cache-parity round-trip test now fails on any response
	// field this struct does not carry.
	Campaigns []*database.CampaignStat `json:"campaigns"`
	// Imported is the provenance of the imported history the numbers above include (PULSE-83).
	// Cached WITH them, never recomputed on a hit: a cancel inside the TTL must not leave a
	// field saying "no imported days" beside numbers that still hold them, or the reverse.
	Imported database.ImportedProvenance `json:"imported"`
	// ImportedCards is each breakdown card's own provenance, keyed by its dimension (a card merges
	// only what the import supplied), cached with the numbers for the same reason as Imported.
	ImportedCards map[string]database.ImportedProvenance `json:"imported_cards"`
	// ImportedGoals is the goals card's provenance (PULSE-120 M12), cached with its rows likewise.
	ImportedGoals database.ImportedProvenance `json:"imported_goals"`
	// GoalNativeVisitors carries each goal row's Pulse-measured visitors, keyed by event name
	// (GoalCountStat.NativeVisitors, which the rows' own JSON never serialises), so a cache hit
	// returns the same rows as a miss. Only the share floor acted on it, until 21-10-2026 (D8);
	// nothing acts on it now, and it stays until the floor-plumbing cleanup.
	GoalNativeVisitors map[string]int `json:"goal_native_visitors,omitempty"`
	CachedAt           time.Time      `json:"cached_at"`
	// SnapshotAt is WHEN THE DATA WAS READ — the instant the build that produced this entry
	// took its FIRST query, captured by the caller (internal/api's buildDashboard) before any
	// of its 21 queries ran, not when SetDashboard happened to be called. CachedAt above is the
	// write-time instant and says nothing about the data's age: two builds for the same key can
	// finish (and call SetDashboard) in either order regardless of which one started — and
	// started — earlier, and SetDashboard uses THIS field, not CachedAt, to refuse writing an
	// entry whose snapshot is OLDER than the one already stored (review follow-up, PULSE-223
	// major finding 1). Never serialised back onto an API response; cache-internal only.
	SnapshotAt time.Time `json:"snapshot_at"`
	// BuildDuration is how long THIS entry's own build took — the leader's real build time,
	// never a follower's singleflight wait (PULSE-235): GetDashboardHandler times only its own
	// call to buildDashboard inside the singleflight closure the leader alone executes, and
	// warmOne already timed its own buildDashboard call for its slow-build log. Zero means
	// "not measured" (a caller that has not been updated to set it, or a pre-PULSE-235 entry),
	// which ResolveDashboardTTL and the warmer's refresh threshold both treat identically to
	// "fast": clamp to the class minimum / fall back to the fixed threshold, exactly today's
	// pre-PULSE-235 behaviour, never a longer or shorter TTL than before.
	//
	// 🔴 `json:"-"`, deliberately NOT serialised into the payload (round-2 review correction): this
	// field exists only so SetDashboard's caller can hand it the measured build time in the same
	// struct literal as everything else, and so SetDashboard can read it back to compute the TTL
	// and the companion-key write below. The ACTUAL persisted copy lives at buildDurationKey, a
	// small sibling key written in the SAME compare-and-set script as the payload (see that
	// script's comment) — DashboardBuildDuration reads ONLY that key, never this field off a
	// decoded payload, so a round trip through Redis never needs this field to be in the JSON at
	// all. Kept on the struct (not a bare parameter) purely for caller convenience: every writer
	// already builds a *DashboardCachedData literal before calling SetDashboard.
	//
	// Rollout compatibility is now about the COMPANION KEY, not this field's JSON presence: a
	// pre-round-2 entry (old code, no companion key) reads back as "not measured" from a new pod
	// — a graceful fallback identical to today's pre-PULSE-235 behaviour, never an error. A
	// round-2 entry read by an old (round-1) pod's since-removed full-payload decode would see no
	// `build_duration_ns` key either (this field no longer serialises), so that direction degrades
	// identically — both directions are "not measured," never wrong or unsafe, for as long as a
	// rollout mixes the two.
	BuildDuration time.Duration `json:"-"`
}

// * GetDashboard retrieves cached dashboard data if available.
// * Pass filterHash="" for unfiltered requests, or the result of FilterHash() for filtered ones.
func (c *DashboardCache) GetDashboard(ctx context.Context, siteID, startDate, endDate, interval string, limit int, filterHash string) (*DashboardCachedData, bool) {
	ctx, span := otel.Tracer("pulse").Start(ctx, "cache.GetDashboard")
	defer span.End()

	key := buildDashboardCacheKey(siteID, startDate, endDate, interval, limit, filterHash)

	data, err := c.client.Get(ctx, key).Bytes()
	if err != nil {
		span.SetAttributes(attribute.Bool("hit", false))
		if err != redis.Nil {
			slog.Warn("cache get error", "component", "dashboard", "siteID", siteID, "error", err)
		}
		metrics.CacheMisses.WithLabelValues("dashboard").Inc()
		return nil, false
	}

	var cached DashboardCachedData
	if err := json.Unmarshal(data, &cached); err != nil {
		span.SetAttributes(attribute.Bool("hit", false))
		slog.Warn("cache unmarshal error", "component", "dashboard", "siteID", siteID, "error", err)
		metrics.CacheMisses.WithLabelValues("dashboard").Inc()
		return nil, false
	}

	span.SetAttributes(attribute.Bool("hit", true))
	metrics.CacheHits.WithLabelValues("dashboard").Inc()
	return &cached, true
}

// * asofKey is the sibling key SetDashboard's compare-and-set writes the entry's SnapshotAt
// * into, as a bare unix-nanosecond integer — a second, tiny key rather than requiring every
// * reader to JSON-decode the full payload just to learn its age. Always written with the SAME
// * TTL as the data key, in the SAME script call, so the two can never drift apart: either both
// * exist or (once the TTL passes) neither does.
func asofKey(dataKey string) string { return dataKey + ":asof" }

// * buildDurationKey is asofKey's sibling for BuildDuration (PULSE-235 round 2): a THIRD tiny
// * key, written in the SAME compare-and-set script as the data and asof keys, so
// * DashboardBuildDuration (read on every warmer tick, for every registered key) never has to
// * JSON-decode the full dashboard payload just to learn one field.
// *
// * 🔴 Round-3 review correction: its VALUE is now SELF-DESCRIBING — "<asofUnixNanos>:<buildDurationNanos>",
// * never a bare duration — specifically so a STALE companion can be detected without trusting the
// * script's own all-or-nothing write to have been the only thing that ever touched these keys. The
// * script itself remains all-or-nothing (a CAS rejection still touches NEITHER this key nor the
// * other two), but a POD RUNNING OLDER CODE is not bound by it: a pre-this-change SetDashboard —
// * running during a rolling deploy, on a pod that only knows about the data+asof pair — can still
// * win the CAS (it offers a genuinely newer SnapshotAt) and SET KEYS[1]/KEYS[2] directly, leaving
// * KEYS[3] exactly as it was: describing a payload that is no longer there. Embedding the asof this
// * companion was written FOR lets DashboardBuildDuration catch exactly that split by comparing it
// * against the asof key's CURRENT value (which the old pod DID advance) — a bare integer has
// * nothing to compare against and would silently keep reporting the orphaned duration for the rest
// * of its TTL.
func buildDurationKey(dataKey string) string { return dataKey + ":builddur" }

// * setDashboardIfNewerScript is SetDashboard's compare-and-set, as one atomic Redis EVAL —
// * review follow-up, PULSE-223 major finding 1. KEYS[1] is the data key, KEYS[2] its asof
// * sibling, KEYS[3] its buildDuration sibling (PULSE-235 round 2); ARGV[1] is the new entry's
// * SnapshotAt as unix nanoseconds (a string so Lua's tonumber can parse it without float
// * precision loss at this magnitude), ARGV[2] the new JSON payload, ARGV[3] the TTL in
// * milliseconds, ARGV[4] the new entry's BuildDuration as unix-nanosecond integer STRING, or the
// * empty string for "not measured." It refuses the write (returns 0, touching NONE of the three
// * keys) only when an entry already there carries a STRICTLY NEWER snapshot than the one being
// * offered — an equal or absent existing snapshot always writes, so two builds racing to cache
// * the identical instant both succeed rather than one arbitrarily losing.
// *
// * ARGV[4]==” DELETES KEYS[3] rather than SETting it to an empty/zero value: an accepted write
// * always reflects what THIS entry actually knows, so a build that could not measure its own
// * duration must not leave a PREVIOUS entry's real number sitting there looking current.
// *
// * KEYS[3]'s value (PULSE-235 round 3) is ARGV[1] .. ':' .. ARGV[4] — THIS write's own asof,
// * embedded alongside the duration, never a value computed from anything already sitting in
// * Redis: see buildDurationKey's own comment for why that self-description is what lets a reader
// * detect an old pod's 2-key write.
const setDashboardIfNewerScript = `
local existing = redis.call('GET', KEYS[2])
if existing and tonumber(existing) > tonumber(ARGV[1]) then
  return 0
end
redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
redis.call('SET', KEYS[2], ARGV[1], 'PX', ARGV[3])
if ARGV[4] == '' then
  redis.call('DEL', KEYS[3])
else
  redis.call('SET', KEYS[3], ARGV[1] .. ':' .. ARGV[4], 'PX', ARGV[3])
end
return 1
`

// * ResolveDashboardTTL is the ONE pure function that decides a dashboard cache entry's TTL
// * (PULSE-235, replacing #948/PULSE-232's inline switch). live and closed are unchanged from
// * PULSE-232: LiveWindowCacheTTL and closedRangeCacheTTL respectively, regardless of
// * buildDuration — a live window's freshness promise and a closed range's reconciliation-cadence
// * bound have nothing to do with how expensive either was to build.
// *
// * An OPEN range is where PULSE-235 changes behaviour: its TTL is now cost-proportional —
// * clamp(4 × buildDuration, classMinimum, closedRangeCacheTTL) — so a fast build (most sites,
// * ~0.1s) keeps exactly classMinimum (today's unfiltered 60s / filtered 30s split, unchanged by
// * construction: 4×0.1s is far below either), while a slow build (the busiest site's Today,
// * 32-40s at the 02-10 peak) earns a TTL long enough that the NEXT request is far more likely to
// * hit the cache instead of paying another 13-40s rebuild — which is also what damps load: a
// * slower build directly produces fewer rebuilds of itself, never more. The 5-minute ceiling is
// * shared with closedRangeCacheTTL on purpose: an open range is never LESS fresh-bounded than a
// * closed one just because its own build happened to be extremely slow.
// *
// * buildDuration<=0 (unmeasured — see DashboardCachedData.BuildDuration) clamps to classMinimum
// * exactly as if the 4x term were 0, which is also exactly today's pre-PULSE-235 behaviour: this
// * function introduces no new "missing data" branch for the open case, only arithmetic that
// * happens to be a no-op at zero.
// *
// * classMinimum is the caller's to choose (DashboardCacheTTL unfiltered, filteredCacheTTL
// * filtered, from SetDashboard below) — this function has no opinion on filtering, only on the
// * class and the cost.
func ResolveDashboardTTL(class DashboardTTLClass, buildDuration, classMinimum time.Duration) time.Duration {
	switch class {
	case DashboardRangeLive:
		return LiveWindowCacheTTL
	case DashboardRangeClosed:
		return closedRangeCacheTTL
	default:
		ttl := 4 * buildDuration
		if ttl < classMinimum {
			ttl = classMinimum
		}
		if ttl > closedRangeCacheTTL {
			ttl = closedRangeCacheTTL
		}
		return ttl
	}
}

// * ttlClassLabel names a DashboardTTLClass for the pulse_dashboard_cache_ttl_seconds histogram
// * (PULSE-235) — kept as the one place that spells the three label strings, so a new class added
// * to the iota above cannot silently fall through to the wrong bucket (it instead names itself
// * "unknown", which stands out in the metric rather than being misread as "open").
func ttlClassLabel(class DashboardTTLClass) string {
	switch class {
	case DashboardRangeLive:
		return "live"
	case DashboardRangeClosed:
		return "closed"
	case DashboardRangeOpen:
		return "open"
	default:
		return "unknown"
	}
}

// * SetDashboard caches dashboard data.
// * Pass filterHash="" for unfiltered requests, or the result of FilterHash() for filtered ones.
// * ttlClass decides the TTL class (PULSE-232); ResolveDashboardTTL above turns that class, plus
// * data.BuildDuration and the filter-derived classMinimum, into the actual TTL (PULSE-235). The
// * caller (GetDashboardHandler/the warmer) resolves which class applies and sets BuildDuration —
// * SetDashboard itself never looks at the range or the site, only at what it was given.
// *
// * 🔴 This is a COMPARE-AND-SET, not a plain SET (review follow-up, PULSE-223 major finding 1).
// * The user request path (GetDashboardHandler, both branches) and the background warmer
// * (dashboard_warmer.go) both call this for the SAME cache keys, and nothing serialises their
// * builds against each other: a slower build that started EARLIER (an older SnapshotAt) can
// * finish LATER than a faster build that started AFTER it. A plain SET lets whichever call
// * happens to finish last win regardless of which snapshot is actually newer — reproduced: a
// * 5-pageview entry cached, then overwritten by a 2-pageview snapshot that was taken before it.
// * The write below is refused, not retried or merged, when an entry already cached carries a
// * newer SnapshotAt than data's — the newer entry simply stays, and the caller's own build was
// * not wasted (nothing here undoes it), it is just not the one a reader sees.
// *
// * data.SnapshotAt must be set by the caller to the instant ITS build actually read the data
// * from (before the build's first query), never left zero: a zero SnapshotAt would lose this
// * compare-and-set to literally any real entry forever (the zero time is always "older"). A
// * caller that has not been updated to thread one through gets CachedAt (the write-time
// * instant) instead of silently caching with a zero value — strictly worse than a real
// * snapshot stamp, never worse than writing nothing at all.
// *
// * ⚠️ CLOCK SKEW: SnapshotAt is each pod's OWN wall clock, and this compares timestamps minted
// * by potentially different pods (a user request's pod vs. the warmer's pod). Every pod in the
// * cluster is NTP-synced, so skew is sub-second in practice; the failure mode if it were not is
// * bounded and never silent-wrong-data: a pod running meaningfully BEHIND can stamp a build it
// * genuinely finishes later with an earlier instant, lose the compare-and-set to a real (just
// * not-as-fresh) entry from a correctly-clocked pod, and the dashboard serves that
// * still-correct entry for up to its remaining TTL (<=60s) rather than the marginally newer
// * one — a staleness bound, not corruption, and the SAME exposure every TTL-based cache
// * already has.
func (c *DashboardCache) SetDashboard(ctx context.Context, siteID, startDate, endDate, interval string, limit int, filterHash string, data *DashboardCachedData, ttlClass DashboardTTLClass) {
	key := buildDashboardCacheKey(siteID, startDate, endDate, interval, limit, filterHash)

	data.CachedAt = time.Now()
	if data.SnapshotAt.IsZero() {
		data.SnapshotAt = data.CachedAt
	}

	jsonData, err := json.Marshal(data)
	if err != nil {
		slog.Warn("cache marshal error", "component", "dashboard", "siteID", siteID, "error", err)
		return
	}

	classMinimum := DashboardCacheTTL
	if filterHash != "" {
		classMinimum = filteredCacheTTL
	}
	ttl := ResolveDashboardTTL(ttlClass, data.BuildDuration, classMinimum)

	// * Recorded on EVERY write attempt, hit or refused by the compare-and-set below — this is
	// * the TTL this call DECIDED, which is what production needs to verify the busiest site's
	// * entries actually earn a long TTL while small sites stay at classMinimum (PULSE-235).
	metrics.DashboardCacheTTLSeconds.WithLabelValues(ttlClassLabel(ttlClass)).Observe(ttl.Seconds())

	// * buildDurationArg is '' (DELETE the companion key) for "not measured" rather than the
	// * string "0" — see setDashboardIfNewerScript's own comment: a build that could not measure
	// * itself must not leave a PREVIOUS entry's real number looking current.
	buildDurationArg := ""
	if data.BuildDuration > 0 {
		buildDurationArg = strconv.FormatInt(int64(data.BuildDuration), 10)
	}

	res, err := c.client.Eval(ctx, setDashboardIfNewerScript, []string{key, asofKey(key), buildDurationKey(key)},
		strconv.FormatInt(data.SnapshotAt.UnixNano(), 10), jsonData, ttl.Milliseconds(), buildDurationArg,
	).Result()
	if err != nil {
		slog.Warn("cache set error", "component", "dashboard", "siteID", siteID, "error", err)
		return
	}
	if wrote, _ := res.(int64); wrote == 0 {
		metrics.CacheStaleWritesRejected.WithLabelValues("dashboard").Inc()
		slog.Debug("dashboard cache write skipped: a cached entry already carries a newer snapshot",
			"siteID", siteID, "attempted_snapshot_at", data.SnapshotAt)
	}
}

// * buildRealtimeCacheKey creates a cache key for real-time visitor count
func buildRealtimeCacheKey(siteID string) string {
	return fmt.Sprintf("pulse:realtime:count:%s", siteID)
}

// * GetRealtimeVisitors retrieves cached real-time visitor count
func (c *DashboardCache) GetRealtimeVisitors(ctx context.Context, siteID string) (int, bool) {
	key := buildRealtimeCacheKey(siteID)

	count, err := c.client.Get(ctx, key).Int()
	if err != nil {
		if err != redis.Nil {
			slog.Warn("cache get error", "component", "realtime", "siteID", siteID, "error", err)
		}
		metrics.CacheMisses.WithLabelValues("realtime").Inc()
		return 0, false
	}

	metrics.CacheHits.WithLabelValues("realtime").Inc()
	return count, true
}

// * SetRealtimeVisitors caches real-time visitor count
func (c *DashboardCache) SetRealtimeVisitors(ctx context.Context, siteID string, count int) {
	key := buildRealtimeCacheKey(siteID)

	if err := c.client.Set(ctx, key, count, realtimeCacheTTL).Err(); err != nil {
		slog.Warn("cache set error", "component", "realtime", "siteID", siteID, "error", err)
	}
}

// * dataWindowCacheTTL bounds how stale the view switcher's per-site data window may be.
// * The window moves at most once a day per surface (a sync landing, midnight), and the
// * key carries the site-local day, so a day rollover is never served from yesterday's
// * entry. Five minutes keeps a fresh Search Console sync visible quickly.
const dataWindowCacheTTL = 5 * time.Minute

func buildDataWindowCacheKey(key string) string {
	return "pulse:datawindow:v1:" + key
}

// * GetDataWindows returns a cached per-site data window. A miss or any Redis failure is a
// * miss — the caller computes it fresh; the cache is never the source of truth.
func (c *DashboardCache) GetDataWindows(ctx context.Context, key string) (database.SiteDataWindows, bool) {
	data, err := c.client.Get(ctx, buildDataWindowCacheKey(key)).Bytes()
	if err != nil {
		if err != redis.Nil {
			slog.Warn("cache get error", "component", "data_window", "key", key, "error", err)
		}
		metrics.CacheMisses.WithLabelValues("data_window").Inc()
		return nil, false
	}
	var w database.SiteDataWindows
	if err := json.Unmarshal(data, &w); err != nil {
		slog.Warn("cache unmarshal error", "component", "data_window", "key", key, "error", err)
		metrics.CacheMisses.WithLabelValues("data_window").Inc()
		return nil, false
	}
	metrics.CacheHits.WithLabelValues("data_window").Inc()
	return w, true
}

// * SetDataWindows caches a per-site data window. Best-effort: failures are logged.
func (c *DashboardCache) SetDataWindows(ctx context.Context, key string, w database.SiteDataWindows) {
	data, err := json.Marshal(w)
	if err != nil {
		slog.Warn("cache marshal error", "component", "data_window", "key", key, "error", err)
		return
	}
	if err := c.client.Set(ctx, buildDataWindowCacheKey(key), data, dataWindowCacheTTL).Err(); err != nil {
		slog.Warn("cache set error", "component", "data_window", "key", key, "error", err)
	}
}

// * HealthCheck verifies the cache connection is healthy
func (c *DashboardCache) HealthCheck(ctx context.Context) error {
	return c.client.Ping(ctx).Err()
}

// ═══════════════════════════════════════════════════════════════════════════
// Today-dashboard registry (PULSE-201, the dashboard warmer)
// ═══════════════════════════════════════════════════════════════════════════
//
// A Redis sorted set naming every unfiltered, non-live Today dashboard that some
// pod has served recently — shared by every pod, which is the point: the warmer
// keeps an entry warm regardless of which pod a given visitor's next request
// lands on. The set's SCORE is the touch's unix-seconds timestamp, which is what
// lets ListTodayDashboards answer "seen in the last N minutes, most recent
// first" with one command and prune everything older in the same round trip.
//
// Key prefix is deliberately its own namespace (dashwarm, not dashboard) so it
// can never collide with an actual dashboard payload key — the two are shaped
// differently (a hash-free member string vs. a JSON blob) and a collision would
// be silent until something tried to JSON-decode the wrong value.

// * todayDashboardRegistryKey is the ONE sorted set every pod touches and lists.
const todayDashboardRegistryKey = "pulse:dashwarm:v1:today"

// * touchTimeout bounds TouchTodayDashboard so a Redis hiccup can cost the request
// * that triggered it at most this long — well under the ≤100ms the design calls for.
const touchTimeout = 80 * time.Millisecond

// TodayDashboardKey identifies one Today dashboard the warmer may need to keep
// warm: a site, at a given chart interval and row limit (the two axes that change
// the cached payload's shape for an otherwise-fixed "today" window).
type TodayDashboardKey struct {
	SiteID   string
	Interval string
	Limit    int
}

// todayDashboardMember encodes a TodayDashboardKey as the registry's sorted-set
// member. siteID is a UUID and interval is one of the fixed allowlisted interval
// names, so neither can contain ':' — the SplitN(…, 3) that decodes this is safe.
func todayDashboardMember(siteID, interval string, limit int) string {
	return fmt.Sprintf("%s:%s:%d", siteID, interval, limit)
}

// TouchTodayDashboard records that siteID's Today dashboard (at this interval and
// row limit) was just requested, so the warmer knows to keep it warm. Best-effort
// by design: it must never fail or slow the request that calls it, so it runs
// under its own short deadline regardless of what the caller's context allows,
// and every error is logged at Debug and otherwise ignored.
func (c *DashboardCache) TouchTodayDashboard(ctx context.Context, siteID, interval string, limit int) {
	ctx, cancel := context.WithTimeout(ctx, touchTimeout)
	defer cancel()

	err := c.client.ZAdd(ctx, todayDashboardRegistryKey, redis.Z{
		Score:  float64(time.Now().Unix()),
		Member: todayDashboardMember(siteID, interval, limit),
	}).Err()
	if err != nil {
		slog.Debug("today-dashboard registry touch failed", "component", "dashboard_warmer", "siteID", siteID, "error", err)
	}
}

// ListTodayDashboards returns every Today-dashboard key touched at or after
// seenSince, ORDERED MOST-RECENTLY-TOUCHED FIRST, and prunes (ZREMRANGEBYSCORE)
// every member touched strictly before it in the same call — so the registry
// self-trims and a site that stops being viewed eventually drops out instead of
// being warmed forever.
//
// 🔴 The ordering is load-bearing, not cosmetic: runPass (internal/api) caps a
// pass at dashboardWarmerMaxKeys by slicing `keys[:cap]` with no re-sort of its
// own, so whatever order this returns IS the keep/drop decision once the
// registry exceeds the cap. Before PULSE-225 this read ascending (ZRangeByScore,
// oldest first), which is harmless while the registry stays under the cap and
// silently backwards once it does not: a slice of the front of an ascending list
// keeps the LEAST recently touched entries and drops whatever somebody is
// looking at right now. PULSE-225 made that the common case by registering live
// viewers too, roughly doubling the registrant population. ZRevRangeByScore
// (descending) makes "keep the first N" mean "keep the N most recent", which is
// the only reading that makes sense for a cap on a warmer.
//
// A member the decoder cannot parse (only possible if something else wrote to
// this key) is skipped rather than failing the whole list — one bad entry must
// not blind the warmer to every other site's Today dashboard.
func (c *DashboardCache) ListTodayDashboards(ctx context.Context, seenSince time.Time) ([]TodayDashboardKey, error) {
	cutoff := seenSince.Unix()

	// * "(cutoff" is Redis's EXCLUSIVE range syntax: this removes every score
	// * strictly less than cutoff, leaving a member touched exactly at the
	// * boundary eligible for the read below.
	if err := c.client.ZRemRangeByScore(ctx, todayDashboardRegistryKey, "-inf", "("+strconv.FormatInt(cutoff, 10)).Err(); err != nil {
		return nil, fmt.Errorf("prune today-dashboard registry: %w", err)
	}

	// * ZRevRangeByScore takes the SAME ZRangeBy{Min,Max} fields as ZRangeByScore
	// * (go-redis reorders them into "max min" on the wire for the "rev" command) —
	// * only the traversal direction changes, not which members match the range.
	members, err := c.client.ZRevRangeByScore(ctx, todayDashboardRegistryKey, &redis.ZRangeBy{
		Min: strconv.FormatInt(cutoff, 10),
		Max: "+inf",
	}).Result()
	if err != nil {
		return nil, fmt.Errorf("list today-dashboard registry: %w", err)
	}

	out := make([]TodayDashboardKey, 0, len(members))
	for _, m := range members {
		parts := strings.SplitN(m, ":", 3)
		if len(parts) != 3 {
			continue
		}
		limit, err := strconv.Atoi(parts[2])
		if err != nil {
			continue
		}
		out = append(out, TodayDashboardKey{SiteID: parts[0], Interval: parts[1], Limit: limit})
	}
	return out, nil
}

// DashboardTTL reports the remaining TTL of a cached dashboard entry, built from
// the SAME key builder GetDashboard/SetDashboard use — so the warmer's freshness
// check can never name an entry the handler would fail to recognise as the same
// one. Returns false when the entry is missing (or on any Redis error, which the
// warmer must treat identically to "missing": warm it rather than risk never
// warming a site whose reads happen to be failing).
func (c *DashboardCache) DashboardTTL(ctx context.Context, siteID, startDate, endDate, interval string, limit int, filterHash string) (time.Duration, bool) {
	key := buildDashboardCacheKey(siteID, startDate, endDate, interval, limit, filterHash)

	ttl, err := c.client.PTTL(ctx, key).Result()
	if err != nil {
		return 0, false
	}
	// * PTTL shares time.Duration's type with two negative sentinels: -2 (key absent)
	// * and -1 (key exists with no expiry). This cache never SETs a dashboard entry
	// * without a TTL (SetDashboard always passes one), so -1 cannot legitimately occur
	// * here — but treating ANY non-positive value as "missing" rather than special-
	// * casing -2 is the safer read: whatever produced it, the entry is not known-fresh,
	// * so the warmer rebuilds it rather than risk treating it as permanently warm.
	if ttl <= 0 {
		return 0, false
	}
	return ttl, true
}

// DashboardBuildDuration returns the BuildDuration an existing dashboard cache entry was last
// written with (PULSE-235) — a separate read from DashboardTTL's plain PTTL because the warmer
// needs the stored VALUE, not just the key's lifetime, to size its own refresh threshold to how
// expensive this site's build actually is. Returns (0, false) on a miss, a Redis error, a decode
// failure, or a STALE companion (see below), which the caller must treat exactly like "not
// measured": today's fixed threshold, never a reason to force or skip a rebuild on its own.
//
// 🔴 Round-2 review correction: this used to GET the DATA key and json.Unmarshal the WHOLE cached
// dashboard payload (every breakdown card, every daily stat) just to decode one field — paid on
// EVERY warmer tick, for every registered key whose TTL check did not already rule out a rebuild.
// It now reads only the small asof and buildDuration companion keys SetDashboard writes alongside
// the data key (see setDashboardIfNewerScript's own comment) — one Redis round trip transferring a
// handful of bytes instead of a full dashboard's worth of JSON, and nothing here ever touches the
// data key at all.
//
// 🔴 Round-3 review correction: a single GET of the companion key is not enough during a rolling
// deploy. The companion's value is "<asofUnixNanos>:<buildDurationNanos>" (buildDurationKey's own
// comment), so this issues ONE MGET of [asofKey, companionKey] and refuses the companion unless its
// embedded asof still equals the asof key's CURRENT value — an old pod's two-key write (data+asof,
// no companion touch) advances the asof key while leaving the companion exactly as it was,
// describing a payload that is no longer there. Comparing the two catches that split without ever
// reading the data key either.
//
// A missing companion key (a pre-round-2 entry, or an entry whose winning write was itself
// unmeasured — see setDashboardIfNewerScript's ARGV[4]==” branch) decodes as "not measured",
// identically to a decode failure or a stale companion: all three are ordinary misses, never an
// error worth logging.
func (c *DashboardCache) DashboardBuildDuration(ctx context.Context, siteID, startDate, endDate, interval string, limit int, filterHash string) (time.Duration, bool) {
	dataKey := buildDashboardCacheKey(siteID, startDate, endDate, interval, limit, filterHash)

	vals, err := c.client.MGet(ctx, asofKey(dataKey), buildDurationKey(dataKey)).Result()
	if err != nil || len(vals) != 2 {
		return 0, false
	}

	currentAsof, ok := vals[0].(string)
	if !ok {
		return 0, false
	}
	companion, ok := vals[1].(string)
	if !ok {
		return 0, false
	}

	writtenAsof, durationPart, found := strings.Cut(companion, ":")
	if !found {
		return 0, false
	}
	// * The companion describes whichever entry was current when IT was written — refuse it the
	// * moment that no longer matches the asof key's CURRENT value, rather than trust that nothing
	// * else could have moved the data+asof pair out from under it. See buildDurationKey's comment.
	if writtenAsof != currentAsof {
		return 0, false
	}

	raw, err := strconv.ParseInt(durationPart, 10, 64)
	if err != nil || raw <= 0 {
		return 0, false
	}
	return time.Duration(raw), true
}
