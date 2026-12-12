// * Package ratelimit — entitled per-site limit (PULSE-166).
// *
// * The flat perSiteEventLimit (1000/min, event_ratelimit.go) was calibrated for the
// * sites Pulse carried when it was written. It refuses legitimate traffic from any
// * site whose plan entitles it to more than ~1000 pageviews/min on average: a site on
// * a 20M pageviews/month plan averages ~463 pageviews/min before custom events, and
// * its spikes run far above that average. This file scales the per-site cap with the organization's OWN plan
// * entitlement instead of one constant shared by every site.
// *
// * Three constraints shape the design (PULSE-166):
// *
// *   - NO per-event database read. CheckSiteLimit calls Limit() on every single
// *     ingested event, so the resolved limit is cached in-process per organization
// *     with a short TTL and refreshed through singleflight — a burst of concurrent
// *     cache misses for the same org loads the entitlement exactly once, not once
// *     per goroutine.
// *
// *   - Fail towards the LAST KNOWN GOOD value. A billing-lookup failure (DB blip,
// *     timeout) must never collapse a site's currently-working limit back to the
// *     floor while a recent value is sitting in the cache — that would turn a
// *     transient database hiccup into a self-inflicted rate-limit incident on the
// *     busiest sites, exactly the customers this change exists to stop throttling.
// *     Only an organization that has NEVER resolved successfully falls back to the
// *     floor.
// *
// *   - A failing loader must be backed off, not hammered, and must never borrow a
// *     caller's own deadline. Once the cache goes stale, singleflight alone only
// *     dedups CONCURRENT misses — it does nothing to stop every SEQUENTIAL request
// *     during an outage from re-entering the loader one at a time. inFailureBackoff
// *     below remembers a recent failure per org and skips the loader entirely while
// *     it is recent, so a billing outage costs at most one load attempt per backoff
// *     window, however many ingest requests arrive. The load itself runs under its
// *     own fixed timeout (entitledLimitLoadTimeout, decoupled from
// *     context.Background(), not any individual caller's ctx) so one caller's short
// *     ingest deadline (events.go wraps CheckSiteLimit in 2s) can never truncate a
// *     load that other callers — joined on the same singleflight key, or arriving
// *     later and hoping to find a fresh cache — are relying on to complete.
package ratelimit

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

const (
	// entitledLimitCacheTTL is how long a resolved per-org limit is trusted before
	// the next check refreshes it. ~60s per PULSE-166: short enough that a plan
	// change (a re-grant in Warden, a Mollie webhook) reaches ingestion within a
	// minute; long enough that the ingest hot path — which calls this on every
	// event — does essentially zero database work.
	entitledLimitCacheTTL = 60 * time.Second

	// entitledLimitLoadTimeout bounds a single entitlement load. It is applied to
	// context.Background(), never to an individual caller's ctx (see load and the
	// package header's third constraint) — a caller's own short ingest deadline
	// must be able to give up on ITS OWN wait without cancelling or truncating a
	// load other callers are joined on. Mirrors internal/database's
	// FastQueryTimeout (3s) in value; kept as its own constant rather than
	// importing internal/database, which this package deliberately stays free of
	// (see EntitlementLimitFunc's doc below — the ingest-path rate limiter stays
	// testable and dependency-light with no database in scope).
	entitledLimitLoadTimeout = 3 * time.Second

	// entitledLimitFailureBackoff is how long a failed load is remembered before
	// Limit allows another one for the same org (NewEntitledSiteLimiter caps it to
	// at most the cache TTL, so it can never outlive the value it is protecting).
	// While a failure is this recent, Limit serves stale-or-floor without calling
	// the loader at all — at most one retry per backoff window per org, however
	// many ingest requests arrive in between.
	entitledLimitFailureBackoff = 10 * time.Second

	// peakToAverageMultiplier converts a plan's AVERAGE per-minute pageview rate
	// (entitled pageviews/month ÷ minutesPerBillingMonth) into the PEAK per-minute
	// allowance the rate limiter enforces. Real traffic is not uniform across a
	// billing period — it has daily and hourly shape — so gating at the bare
	// average would throttle every site during its own busiest hour. 30x is the
	// specified headroom (PULSE-166 build spec): a plan's whole monthly
	// entitlement could, in principle, be spent inside one day at the cap without
	// ever tripping the limiter. Sized for this trial's measured shape ("10 to
	// 200k live users in 10 minutes"), not a generic SRE constant.
	peakToAverageMultiplier = 30

	// minutesPerBillingMonth is the divisor PULSE-166 specifies for "average
	// per-minute rate": a 30-day month in minutes (30 * 24 * 60 = 43,200). It pairs
	// with peakToAverageMultiplier above — together they say "an entitled site may
	// sustain 30x its plan's average per-minute rate, indefinitely, without being
	// refused".
	minutesPerBillingMonth = 30 * 24 * 60
)

// EntitlementLimitFunc resolves an organization's CURRENT plan pageview-limit
// entitlement (billing.ResolveEntitlement's PlanLimit — the commercial plan limit,
// never the 2x hard ceiling) with one call, e.g. one organization_billing row read
// plus ResolveEntitlement.
//
// It is injected as a function rather than this package importing internal/billing
// and internal/database directly — the same split PageviewLimiter uses (see that
// file's header for why): the ingest-path rate limiter stays testable with no
// database, and the composition root (cmd/server/main.go, via
// api.EntitlementLimitLoader) already has both packages in scope to build the
// closure.
type EntitlementLimitFunc func(ctx context.Context, orgID string) (planPageviewLimit int64, err error)

// entitledLimitPerMinute converts an entitled plan's monthly pageview allowance
// into the PEAK per-minute ingest limit:
//
//	max(perSiteEventLimit, ceil(planPageviewLimit * peakToAverageMultiplier / minutesPerBillingMonth))
//
// A non-positive planPageviewLimit (free tier, no resolvable entitlement) returns
// the floor unchanged.
func entitledLimitPerMinute(planPageviewLimit int64) int {
	if planPageviewLimit <= 0 {
		return perSiteEventLimit
	}
	numerator := planPageviewLimit * peakToAverageMultiplier
	limit := numerator / minutesPerBillingMonth
	if numerator%minutesPerBillingMonth != 0 {
		limit++ // ceil
	}
	if limit < perSiteEventLimit {
		return perSiteEventLimit
	}
	return int(limit)
}

// entitledLimitEntry is one organization's cached, already-converted per-minute
// ingest limit.
type entitledLimitEntry struct {
	limit      int
	resolvedAt time.Time
}

// EntitledSiteLimiter resolves and caches the dynamic per-site ingest limit
// (PULSE-166) that CheckSiteLimit enforces. Safe for concurrent use.
type EntitledSiteLimiter struct {
	loader  EntitlementLimitFunc
	ttl     time.Duration
	backoff time.Duration

	mu       sync.RWMutex
	cache    map[string]entitledLimitEntry
	failedAt map[string]time.Time // last failed load per org; see inFailureBackoff

	group singleflight.Group

	logMu        sync.Mutex
	lastLoggedAt map[string]time.Time

	// now is the clock every timestamp comparison in this file reads. Overridable
	// (unexported — tests in this package only) so TTL/backoff behaviour can be
	// exercised deterministically instead of with real sleeps.
	now func() time.Time
}

// NewEntitledSiteLimiter builds a cache around loader. loader must not be nil —
// callers with no entitlement source should leave an EventRateLimiter without one
// instead (CheckSiteLimit then enforces the flat perSiteEventLimit floor exactly as
// it did before PULSE-166).
func NewEntitledSiteLimiter(loader EntitlementLimitFunc, ttl time.Duration) *EntitledSiteLimiter {
	if ttl <= 0 {
		ttl = entitledLimitCacheTTL
	}
	return &EntitledSiteLimiter{
		loader:       loader,
		ttl:          ttl,
		backoff:      minDuration(entitledLimitFailureBackoff, ttl),
		cache:        make(map[string]entitledLimitEntry),
		failedAt:     make(map[string]time.Time),
		lastLoggedAt: make(map[string]time.Time),
		now:          time.Now,
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// Limit returns the per-minute ingest cap for orgID: the cached value when fresh
// (the hot path — one RLock, no loader, no singleflight); otherwise a load through
// singleflight so concurrent misses for the same org trigger exactly one
// entitlement read, backed off per inFailureBackoff so a sustained failure doesn't
// turn into one load attempt per ingest request. ctx should already carry the
// caller's short ingest timeout: Limit never lets it delay or cancel the load
// itself (see load) — it only decides how long THIS caller waits for the load's
// result before falling back per the header's "last known good" rule.
func (l *EntitledSiteLimiter) Limit(ctx context.Context, orgID string) int {
	if l == nil || orgID == "" {
		return perSiteEventLimit
	}

	if cached, fresh := l.freshCached(orgID); fresh {
		return cached
	}

	if l.inFailureBackoff(orgID) {
		return l.fallbackValue(orgID)
	}

	resultCh := l.group.DoChan(orgID, func() (interface{}, error) {
		return l.load(orgID)
	})

	select {
	case res := <-resultCh:
		if res.Err != nil {
			return l.fallbackValue(orgID)
		}
		return res.Val.(int)
	case <-ctx.Done():
		// This caller's own deadline ended first. The load keeps running — it was
		// started against context.Background() with its own fixed timeout, not
		// this ctx — and will still store() a fresh value for the next caller to
		// find if it succeeds; giving up here only decides what THIS request sees.
		return l.fallbackValue(orgID)
	}
}

// load performs exactly one entitlement lookup for orgID. group.DoChan in Limit
// ensures only one goroutine per orgID, per singleflight window, ever reaches this
// function, so the timeout and any failure bookkeeping below happen once per
// actual load attempt — never once per request, and never once per caller waiting
// on a shared result.
func (l *EntitledSiteLimiter) load(orgID string) (interface{}, error) {
	// Re-check: another goroutine may have refreshed the cache while this one
	// waited to be scheduled as the singleflight leader.
	if cached, fresh := l.freshCached(orgID); fresh {
		return cached, nil
	}
	// Re-check the backoff for the same reason. Limit checks it before entering
	// singleflight, but that check and the join are not one step: a caller can
	// pass it while another flight is still loading, then arrive after that flight
	// has failed, recorded the failure and been forgotten by the group, and so
	// lead a second flight into the loader inside the backoff it just missed.
	// Measured before this check: 25 concurrent requests at the backoff boundary
	// reached the loader twice in about 3 of 5 runs.
	if l.inFailureBackoff(orgID) {
		return nil, errInFailureBackoff
	}

	loadCtx, cancel := context.WithTimeout(context.Background(), entitledLimitLoadTimeout)
	defer cancel()
	planLimit, err := l.loader(loadCtx, orgID)
	if err != nil {
		l.recordFailure(orgID)
		// Incremented here — once per failed LOAD — not in Limit/fallbackValue,
		// which run once per REQUEST served from the failure state. Those would
		// scale with ingest volume during an outage (exactly the flood this
		// backoff exists to stop) and turn the counter into a measure of traffic,
		// not of the health of the billing lookup it is meant to signal.
		metrics.EntitledLimitLoadFailures.Inc()
		l.logFailureOncePerTTL(orgID, err)
		return nil, err
	}

	limit := entitledLimitPerMinute(planLimit)
	l.store(orgID, limit)
	return limit, nil
}

// errInFailureBackoff is what load returns when it finds a failure recorded after
// its caller passed Limit's backoff check. Limit only tests it for non-nil and
// serves fallbackValue, like any failed load; it is not recorded as a failure,
// counted or logged, because no load was attempted.
var errInFailureBackoff = errors.New("entitled site limit: in failure backoff")

func (l *EntitledSiteLimiter) freshCached(orgID string) (int, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	entry, ok := l.cache[orgID]
	if !ok || l.now().Sub(entry.resolvedAt) >= l.ttl {
		return 0, false
	}
	return entry.limit, true
}

// staleCached returns the last resolved limit regardless of age. Read only from
// fallbackValue, per the header's fallback order: stale cache, then the floor.
func (l *EntitledSiteLimiter) staleCached(orgID string) (int, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	entry, ok := l.cache[orgID]
	return entry.limit, ok
}

// inFailureBackoff reports whether a load failed for orgID within the last
// backoff window. Checked in Limit BEFORE entering singleflight: singleflight
// only collapses misses that are concurrently in flight, so without this check a
// sustained outage would still re-enter (and re-fail) the loader once per
// sequential request for as long as the cache stays stale.
func (l *EntitledSiteLimiter) inFailureBackoff(orgID string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	failedAt, ok := l.failedAt[orgID]
	if !ok {
		return false
	}
	return l.now().Sub(failedAt) < l.backoff
}

func (l *EntitledSiteLimiter) recordFailure(orgID string) {
	l.mu.Lock()
	l.failedAt[orgID] = l.now()
	l.mu.Unlock()
}

func (l *EntitledSiteLimiter) store(orgID string, limit int) {
	l.mu.Lock()
	l.cache[orgID] = entitledLimitEntry{limit: limit, resolvedAt: l.now()}
	delete(l.failedAt, orgID) // a fresh success clears any remembered failure
	l.mu.Unlock()
}

// fallbackValue is the header's "stale cache, then the floor" order — served
// whenever Limit has nothing fresh and either a load is backed off, a load just
// failed, or this caller's own ctx ended before a shared load returned.
func (l *EntitledSiteLimiter) fallbackValue(orgID string) int {
	if limit, ok := l.staleCached(orgID); ok {
		return limit
	}
	return perSiteEventLimit
}

// logFailureOncePerTTL rate-limits the log line itself, per organization, to the
// same TTL as the cache — a billing outage must be visible, not a log flood on
// the hottest endpoint in the system.
func (l *EntitledSiteLimiter) logFailureOncePerTTL(orgID string, err error) {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	if last, ok := l.lastLoggedAt[orgID]; ok && l.now().Sub(last) < l.ttl {
		return
	}
	l.lastLoggedAt[orgID] = l.now()
	slog.Error("entitled site limit: failed to load organization entitlement, using cached/floor value",
		"component", "ratelimit", "orgID", orgID, "error", err)
}
