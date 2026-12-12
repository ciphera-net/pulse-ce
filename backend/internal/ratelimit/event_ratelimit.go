// * Package ratelimit provides event-specific rate limiting for ingestion endpoints
// * Implements per-site and per-session limits to prevent abuse and traffic spikes
package ratelimit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const (
	// * Per-site event limit: 1000 events per minute per site
	// * This prevents a single site from overwhelming the system
	perSiteEventLimit = 1000

	// * Per-session event limit: 60 events per minute per session
	// * This prevents session abuse and bot spam
	perSessionEventLimit = 60

	// * Rate limit window (1 minute sliding window)
	rateLimitWindow = 1 * time.Minute

	// * Key prefixes for Redis
	siteKeyPrefix    = "pulse:events:site"
	sessionKeyPrefix = "pulse:events:session"
)

// * memFallback provides in-memory rate limiting when Redis is unavailable
var memFallback = NewMemoryRateLimiter()

// * EventRateLimiter provides per-site and per-session event rate limiting
type EventRateLimiter struct {
	client *redis.Client

	// entitled scales the per-site limit with the site's organization entitlement
	// (PULSE-166) when attached via WithEntitledLimit. nil means every site is
	// checked against the flat perSiteEventLimit floor, exactly as before PULSE-166.
	entitled *EntitledSiteLimiter
}

// * NewEventRateLimiter creates a new event rate limiter
// * The provided Redis client's lifecycle is managed by the caller
func NewEventRateLimiter(client *redis.Client) *EventRateLimiter {
	return &EventRateLimiter{client: client}
}

// WithEntitledLimit attaches a per-organization entitlement loader so CheckSiteLimit
// scales the per-site cap with the organization's plan (PULSE-166) instead of the
// flat perSiteEventLimit floor. Returns erl for chaining at construction. Optional:
// an EventRateLimiter with none behaves exactly as it did before PULSE-166.
func (erl *EventRateLimiter) WithEntitledLimit(loader EntitlementLimitFunc) *EventRateLimiter {
	erl.entitled = NewEntitledSiteLimiter(loader, entitledLimitCacheTTL)
	return erl
}

// * Close is a no-op; the shared Redis client lifecycle is managed by the caller
func (erl *EventRateLimiter) Close() error {
	return nil
}

// * CheckSiteLimit checks if a site has exceeded its event rate limit.
// *
// * orgID scales the limit to the site's organization entitlement (PULSE-166) when
// * an entitlement loader is attached via WithEntitledLimit; otherwise — and for any
// * site with no organization (orgID == "") — it enforces the flat perSiteEventLimit
// * floor, the only behaviour that existed before PULSE-166.
// * Returns true if allowed, false if rate limited
func (erl *EventRateLimiter) CheckSiteLimit(ctx context.Context, siteID, orgID string) bool {
	key := fmt.Sprintf("%s:%s", siteKeyPrefix, siteID)
	limit := perSiteEventLimit
	if erl.entitled != nil {
		limit = erl.entitled.Limit(ctx, orgID)
	}
	return erl.checkLimit(ctx, key, limit)
}

// * CheckSessionLimit checks if a session has exceeded its event rate limit
// * Returns true if allowed, false if rate limited
func (erl *EventRateLimiter) CheckSessionLimit(ctx context.Context, sessionID string) bool {
	key := fmt.Sprintf("%s:%s", sessionKeyPrefix, sessionID)
	return erl.checkLimit(ctx, key, perSessionEventLimit)
}

// * atomicIncrScript atomically increments a key and sets expiry only on first increment.
// * Prevents orphaned keys that live forever if a crash occurs between INCR and EXPIRE.
var atomicIncrScript = redis.NewScript(`
local count = redis.call("INCR", KEYS[1])
if count == 1 then
	redis.call("EXPIRE", KEYS[1], ARGV[1])
end
return count
`)

// * checkLimit is the internal rate limit check using atomic Lua INCR + EXPIRE
func (erl *EventRateLimiter) checkLimit(ctx context.Context, key string, limit int) bool {
	result, err := atomicIncrScript.Run(ctx, erl.client, []string{key}, int(rateLimitWindow.Seconds())).Int64()

	if err != nil {
		// * Redis is down — fall back to in-memory rate limiting
		slog.Warn("event rate limiter redis error, using in-memory fallback", "error", err)
		return memFallback.Check(key, limit)
	}

	if result > int64(limit) {
		metrics.RateLimitBlocked.Inc()
	}
	return result <= int64(limit)
}

// * GetRetryAfter returns the seconds until the rate limit resets
func (erl *EventRateLimiter) GetRetryAfter(ctx context.Context, key string) int {
	ttl, err := erl.client.TTL(ctx, key).Result()
	if err != nil {
		return int(rateLimitWindow.Seconds())
	}
	if ttl < 0 {
		return int(rateLimitWindow.Seconds())
	}
	return int(ttl.Seconds())
}

// * Middleware creates a Gin middleware for event rate limiting
// * Must be used after the site is resolved (has access to site_id)
func (erl *EventRateLimiter) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// * Try to get site_id from context (set by handler after domain resolution)
		siteID, siteExists := c.Get("siteID")
		if siteExists && siteID != nil && siteID != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			// * organizationID is optional context set by the same handler; an absent
			// * value (PULSE-166) falls back to the flat perSiteEventLimit floor inside
			// * CheckSiteLimit, exactly as every site was checked before PULSE-166.
			var orgID string
			if v, ok := c.Get("organizationID"); ok && v != nil {
				orgID = fmt.Sprintf("%v", v)
			}

			if !erl.CheckSiteLimit(ctx, fmt.Sprintf("%v", siteID), orgID) {
				retryAfter := erl.GetRetryAfter(ctx, fmt.Sprintf("%s:%v", siteKeyPrefix, siteID))
				c.Header("Retry-After", fmt.Sprintf("%d", retryAfter))
				c.JSON(http.StatusTooManyRequests, gin.H{
					"error": "Site event rate limit exceeded. Try again later.",
				})
				c.Abort()
				return
			}
		}

		c.Next()
	}
}

// * HashSessionID creates a hashed version of session ID for rate limiting keys
// * This avoids storing raw session IDs in Redis
func HashSessionID(sessionID string) string {
	hash := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(hash[:8]) // * Use first 8 bytes for shorter keys
}

const (
	// * dedupKeyPrefix for Redis dedup keys
	dedupKeyPrefix = "pulse:dedup"

	// * dedupBucketMs is the time bucket width for dedup (100ms)
	dedupBucketMs = 100

	// * dedupTTL is how long dedup keys live in Redis
	dedupTTL = 1 * time.Second
)

// * IsDuplicateEvent checks if a near-identical event was already received
// * within the same 100ms time bucket for the same site+session+event name.
// * Returns true if duplicate (should be dropped), false if unique.
// * Gracefully skips dedup if Redis is unavailable.
//
// 🔑 THE EVENT NAME IS PART OF THE KEY (25-08-2026). The rule exists for bot
// farms firing THE SAME event twice with identical timestamps — but a
// name-blind key made any two DISTINCT events in one bucket mutually
// exclusive, which is exactly what legitimate instrumented pages produce: an
// SPA route change fires its pageview and its on-load custom event (a goal,
// an onboarding step) microseconds apart, and one of them silently died with
// a uniform 202. Measured in production 25-08: the signup funnel's two
// completion events landed 144µs apart and lost one on every pass, while the
// name-blind rule's own target barely registers (21 same-name <100ms pairs
// STORED in a 24h day — bucket-straddling makes it porous anyway). The name
// is hashed like the session id: it is client-supplied text with no length
// guarantee, and Redis keys should not inherit that.
func (erl *EventRateLimiter) IsDuplicateEvent(ctx context.Context, siteID, sessionHash, eventName string) bool {
	bucket := time.Now().UnixMilli() / dedupBucketMs
	nameHash := HashSessionID(eventName) // same 8-byte sha256 shape; generic string hash
	key := fmt.Sprintf("%s:%s:%s:%s:%d", dedupKeyPrefix, siteID, sessionHash, nameHash, bucket)

	// * SET NX (only set if not exists) with TTL — atomic check-and-set
	set, err := erl.client.SetNX(ctx, key, 1, dedupTTL).Result()
	if err != nil {
		// * Redis unavailable — skip dedup, allow event through
		slog.Warn("dedup redis error, skipping dedup", "error", err)
		return false
	}

	// * set == true means key was new (not a duplicate)
	// * set == false means key already existed (duplicate)
	if !set {
		metrics.RateLimitDuplicates.Inc()
	}
	return !set
}
