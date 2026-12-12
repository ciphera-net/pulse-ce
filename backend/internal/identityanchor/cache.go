// Package identityanchor caches, for a couple of minutes, the identity slice of a
// pageview that a later request in the same browser tab may inherit from.
//
// ═══ THE DEFECT THIS EXISTS TO FIX (19-09-2026) ═══
//
// The identity anchor (17-09-2026) has the server hand the tracker a pageview id,
// which the tab then names on its next request so the server copies that pageview's
// identity instead of re-deriving it from a client IP that is not stable inside one
// browsing session.
//
// But production does not write events synchronously. `internal/eventbuffer` batches
// them and flushes on a 1-second ticker, so the id is returned to the browser BEFORE
// the row exists in `events`. The anchor lookup reads `events`. Any request that
// arrives inside that window finds nothing, falls back to hashing the current IP,
// and mints a NEW identity — which is the exact thing the anchor was built to stop.
//
// Reproduced on staging: one pageview, then the same anchor named twice from the same
// second address — immediately, and again three seconds later. The immediate one
// forked (session 5f23add5, visitor 01145e5a); the delayed one inherited (cbe2d688 /
// 30acb176). Same parent, same address, same user agent. Only the timing differed.
//
// 🔴 AND THE FAILURE IS BIASED TOWARDS THE CASE THE FEATURE EXISTS FOR. A visitor
// clicking briskly through a site is the one most likely to outrun the flush and
// split their own identity; the idle visitor, who needs no help, is served perfectly.
// Measured on production: a customer navigated /sites/:id → /journeys → back inside
// ONE second and became two rows in their own Visitors list, with every guard
// satisfied — same Chrome, same macOS, same viewport, same network, same city.
//
// ═══ WHY A CACHE, AND WHY REDIS ═══
//
// The server already HOLDS the identity at the moment it mints the id; the database
// read only exists to recover it later. So the fix is to remember it where the next
// request can see it, and keep the database as the durable path for anything older.
//
// Redis rather than process memory because pulse-backend runs TWO replicas and the
// follow-up request can land on the other one — an in-memory map would answer
// correctly about half the time, which is worse than a clean failure because it
// would make the bug intermittent and unreproducible. Redis is already on this exact
// request path for rate limiting, session dedup and realtime tracking.
//
// The same Cache also holds the server's refresh rule (reload.go), which tracker 1.7.0
// left to the server when it stopped keeping anything in the browser.
package identityanchor

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// keyPrefix follows the estate's convention (`pulse:cerberus:…`, `pulse:events:…`).
const keyPrefix = "pulse:anchor:"

// TTL is how long a freshly minted pageview stays inheritable from the cache.
//
// The window it has to cover is the asynchronous write: the buffer's 1-second flush
// plus however long that flush takes — and, when the database arm reads ClickHouse
// (CH_READ_IDENTITY_ANCHOR=on, Phase 4 step 5), pulse-cdc's lag on top: measured on
// production over the 7 days to 11-10-2026, p99 2.2 s, p99.9 9.7 s, max 64 s (30 days:
// max 354 s, one incident). Two minutes covers both in steady state, which is
// deliberate — the cost of being too short is one request falling back to today's
// behaviour (counted on pulse_identity_anchor_not_visible_total when ClickHouse had not
// applied the row yet), and the cost of being too long is below.
//
// ⚠️ A CONVICTION THAT LANDS INSIDE THE TTL IS NOT REFLECTED HERE. The database path
// refuses a marked row (database.GetIdentityAnchor, the same rule on both engines); this
// entry is written at ingest, before
// any verdict can exist, and is never invalidated. The delayed evaluator runs at 60s,
// so a session convicted then stays inheritable from cache for up to another minute.
//
// That is bounded and self-correcting rather than a hole, because conviction marks
// events BY SESSION (`internal/database/mark_convicted.go`: `UPDATE events SET
// cerberus_verdict_id = $1 WHERE site_id = $2 AND session_id = ANY($3)`). A child that
// inherits a convicted session's `session_id` is therefore swept by that very verdict
// — inheriting puts it INSIDE the conviction, not outside it. Every anchor older than
// this TTL takes the database path, where the filter applies in full.
const TTL = 2 * time.Minute

// Cache is a short-lived, best-effort record of recently minted pageview identities.
//
// A nil *Cache, and a Cache built on a nil client, are both usable and simply miss
// every lookup — the caller then reads the database, which is exactly the behaviour
// before this package existed. Redis being down must never cost an event.
type Cache struct {
	rdb *redis.Client
	// guard is rdb with socket timeouts of reloadTimeout, sharing rdb's pool: the refresh
	// rule's client (reload.go). Every pageview pays for the rule's write, so that write
	// costs reloadTimeout on a stalled Redis, not the shared client's seconds. ⚠️ That bounds
	// the RULE's calls only: Put and Get below, the rate limiters and the realtime calls on
	// the same request still use the shared client and still wait its seconds (bounding
	// every ingest call is a change of its own: ContextTimeoutEnabled, or bounded clients
	// throughout). go-redis (v9.18) clones a client WITHOUT its hooks, so the rule's calls
	// make no trace spans and a test's fault hook must go on c.guard; failures are counted
	// on pulse_reload_guard_total.
	guard *redis.Client
	// bound is the refresh rule's per-call bound, in the context and at the socket:
	// reloadTimeout unless a test asks for more.
	bound time.Duration
}

// New returns a Cache over rdb. rdb may be nil (Redis not configured), in which case
// the cache is inert.
func New(rdb *redis.Client) *Cache { return NewWithBound(rdb, reloadTimeout) }

// NewWithBound is New with the refresh rule's per-call bound chosen by the caller.
// Production uses New (reloadTimeout); a test that asserts what the rule leaves in Redis
// gives it seconds, so a test process the OS did not schedule for 300 ms cannot turn the
// bound into a result.
func NewWithBound(rdb *redis.Client, bound time.Duration) *Cache {
	c := &Cache{rdb: rdb, bound: bound}
	if rdb != nil {
		c.guard = rdb.WithTimeout(bound)
	}
	return c
}

func (c *Cache) enabled() bool { return c != nil && c.rdb != nil }

// entry is the wire shape. It carries exactly what the inherit guards need and
// nothing else: no IP, no user agent, no raw identifier. `session_id` and
// `visitor_id` are the already-derived pseudonymous hashes that are about to be
// written to the row anyway — this holds a copy of them for two minutes, keyed by an
// id that lives in one browser tab, and then forgets it.
type entry struct {
	SiteID    string    `json:"s"`
	SessionID string    `json:"e"`
	VisitorID *string   `json:"v,omitempty"`
	Browser   *string   `json:"b,omitempty"`
	OS        *string   `json:"o,omitempty"`
	Timestamp time.Time `json:"t"`
}

// Put records a freshly persisted PAGEVIEW so the next request from that tab can
// inherit from it without waiting for the asynchronous write to land.
//
// 🔴 CALL THIS ONLY WHERE THE EVENT IS ACTUALLY PERSISTED. The ingest handler returns
// an event id on several paths that store nothing — the retired-event branch, the
// 100ms same-name dedup drop, and the quarantine branch (which writes to
// `quarantined_events`, a table the anchor deliberately does not read). Caching those
// would let a tab inherit from an event that does not exist, and from a quarantined
// one it would resurrect an identity Cerberus removed. Before this package that hole
// was reachable through the database path too: the tracker anchors to whatever id it
// is handed, so a dropped event left the tab anchored to a row that never appears.
// Writing the cache entry at the persist point is what makes "the server gave me an
// id" and "the server kept the event" the same statement.
//
// Best effort by construction: any error is logged at debug and swallowed. The worst
// case is the lookup missing and the database answering a second later, which is the
// behaviour this package replaces.
func (c *Cache) Put(ctx context.Context, e *database.Event) {
	if !c.enabled() || e == nil || e.EventName != "pageview" || e.ID == "" {
		return
	}
	payload, err := json.Marshal(entry{
		SiteID: e.SiteID, SessionID: e.SessionID, VisitorID: e.VisitorID,
		Browser: e.Browser, OS: e.OS, Timestamp: e.Timestamp,
	})
	if err != nil {
		slog.Debug("identity anchor cache: marshal failed", "error", err)
		return
	}
	if err := c.rdb.Set(ctx, keyPrefix+e.ID, payload, TTL).Err(); err != nil {
		slog.Debug("identity anchor cache: write failed", "error", err)
	}
}

// Get returns the cached anchor for id, or nil when it is absent, expired,
// unreadable or Redis is unavailable. It never returns an error: every failure is a
// miss, and a miss costs one database read.
func (c *Cache) Get(ctx context.Context, id string) *database.IdentityAnchor {
	if !c.enabled() || id == "" {
		return nil
	}
	raw, err := c.rdb.Get(ctx, keyPrefix+id).Bytes()
	if err != nil {
		if err != redis.Nil {
			slog.Debug("identity anchor cache: read failed", "error", err)
		}
		return nil
	}
	var v entry
	if err := json.Unmarshal(raw, &v); err != nil {
		slog.Debug("identity anchor cache: unmarshal failed", "error", err)
		return nil
	}
	metrics.IdentityAnchorSource.WithLabelValues("cache").Inc()
	// * EventName is fixed: Put only ever caches pageviews, which is also the only
	// * kind the inherit guard accepts. Saying so here keeps the two paths returning
	// * the same shape, so the guards downstream cannot behave differently by source.
	return &database.IdentityAnchor{
		SiteID: v.SiteID, SessionID: v.SessionID, VisitorID: v.VisitorID,
		EventName: "pageview", Timestamp: v.Timestamp, Browser: v.Browser, OS: v.OS,
	}
}
