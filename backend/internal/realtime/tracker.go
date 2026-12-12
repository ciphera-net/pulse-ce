// * Package realtime provides efficient real-time visitor tracking using Redis
// * Uses Sorted Sets with TTL to track active sessions without database scanning
// *
// * 🔁 Since 14-11-2026 the live surfaces read ClickHouse first (internal/api/live_presence.go): this
// * list cannot drop a session Cerberus convicts after counting it. It is their fallback, and the
// * Visitors roster's source of active session ids.
package realtime

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/redis/go-redis/v9"
)

const (
	// * Real-time window - track visitors active in last 5 minutes
	realtimeWindow = 5 * time.Minute

	// * Redis key prefix for site real-time sessions
	// * Must not collide with cache keys at pulse:realtime:count:*
	siteKeyPrefix = "pulse:realtime:sessions"

	// * Cleanup interval for removing expired entries
	cleanupInterval = 30 * time.Second

	// * scanCount is the COUNT hint passed to every SCAN call in this package. Redis holds
	// * ~53k pulse:realtime:* keys in production; at the old COUNT 100 a single full-keyspace
	// * scan took ~530 round trips, which is what drove cleanupExpired past its 10s deadline at
	// * 17:06 UTC. 1000 cuts that to ~53 round trips per pattern for the same cursor contract —
	// * SCAN's COUNT is a hint, not a page-size guarantee, so callers still loop on the cursor.
	scanCount = 1000

	// * activeVisitorsByPageTimeout bounds GetActiveVisitorsByPage, which used to run under
	// * context.Background() — an unbounded request-path call that a slow Redis (or a cursor
	// * loop over tens of thousands of keys) could hold open forever. Sized like cleanupExpired's
	// * budget below: generous enough for a full scan at scanCount, short enough that a caller
	// * waiting on a dashboard request gets an error instead of hanging.
	activeVisitorsByPageTimeout = 10 * time.Second
)

// * Tracker provides efficient real-time visitor tracking using Redis
type Tracker struct {
	client *redis.Client
	ctx    context.Context
	cancel context.CancelFunc
}

// * NewTracker creates a new real-time tracker
// * The provided Redis client's lifecycle is managed by the caller
func NewTracker(client *redis.Client) *Tracker {
	ctx, cancel := context.WithCancel(context.Background())
	tracker := &Tracker{
		client: client,
		ctx:    ctx,
		cancel: cancel,
	}

	// * Start background cleanup
	go tracker.cleanupLoop()

	return tracker
}

// * Close stops background tasks; the shared Redis client lifecycle is managed by the caller
func (t *Tracker) Close() error {
	t.cancel()
	return nil
}

// * RedisClient returns the underlying Redis client for shared use (e.g. auto-verification dedup)
func (t *Tracker) RedisClient() *redis.Client {
	return t.client
}

// * TrackSession records an active session for real-time tracking
// * Called during event ingestion to track active visitors
// * path is optional — when non-empty, also records the session in a per-page sorted set
// * The session is scored at the moment of the call; TrackSessionAt takes the instant instead.
func (t *Tracker) TrackSession(siteID, sessionID, path string) error {
	return t.TrackSessionAt(siteID, sessionID, path, time.Now())
}

// * TrackSessionAt is TrackSession with the instant the session was seen supplied by the caller: the score
// * written is at, in unix SECONDS (truncated: a millisecond score would sit above the count's upper bound
// * and never be counted nor pruned), and nothing else differs, the 6-minute expiry included.
// *
// * It is for a writer that records presence for an event carrying its OWN timestamp (the demo site's
// * generator), so the Redis count and the ClickHouse live count are fed by the same instants. Pass the
// * event's instant, never a later one: a score after now stays above the count's upper bound until the
// * clock reaches it. ZADD has no GT flag, so a later call for a session replaces its score even with an
// * earlier instant: call in time order.
func (t *Tracker) TrackSessionAt(siteID, sessionID, path string, at time.Time) error {
	key := fmt.Sprintf("%s:%s", siteKeyPrefix, siteID)
	score := float64(at.Unix())

	// * Add session to sorted set with the event's timestamp as score
	// * This allows us to query sessions by time window
	ctx, cancel := context.WithTimeout(t.ctx, 2*time.Second)
	defer cancel()

	pipe := t.client.Pipeline()
	pipe.ZAdd(ctx, key, redis.Z{
		Score:  score,
		Member: sessionID,
	})
	// * Set expiration on the key (5 minutes + buffer)
	pipe.Expire(ctx, key, realtimeWindow+1*time.Minute)

	// * Also track per-page visitors when a path is provided
	if path != "" {
		pageKey := fmt.Sprintf("pulse:realtime:pages:%s:%s", siteID, path)
		pipe.ZAdd(ctx, pageKey, redis.Z{Score: score, Member: sessionID})
		pipe.Expire(ctx, pageKey, realtimeWindow+1*time.Minute)
	}

	_, err := pipe.Exec(ctx)

	if err == nil {
		metrics.RealtimeSessionsTracked.Inc()
	}

	return err
}

// * PageVisitors holds a page path and its active visitor count
type PageVisitors struct {
	Path     string `json:"path"`
	Visitors int    `json:"visitors"`
}

// * GetActiveVisitorsByPage returns the top pages by active visitor count in the last 5 minutes.
// * Uses SCAN to iterate over per-page keys (non-blocking) and ZCount for each page.
func (t *Tracker) GetActiveVisitorsByPage(siteID string, limit int) ([]PageVisitors, error) {
	ctx, cancel := context.WithTimeout(t.ctx, activeVisitorsByPageTimeout)
	defer cancel()
	pattern := fmt.Sprintf("pulse:realtime:pages:%s:*", siteID)
	now := float64(time.Now().Unix())
	min := fmt.Sprintf("%f", now-realtimeWindow.Seconds())
	max := fmt.Sprintf("%f", now)

	prefix := fmt.Sprintf("pulse:realtime:pages:%s:", siteID)
	var results []PageVisitors
	var cursor uint64

	for {
		keys, next, err := t.client.Scan(ctx, cursor, pattern, scanCount).Result()
		if err != nil {
			return nil, fmt.Errorf("scan realtime pages: %w", err)
		}
		for _, key := range keys {
			count, err := t.client.ZCount(ctx, key, min, max).Result()
			if err != nil || count == 0 {
				continue
			}
			path := key[len(prefix):]
			results = append(results, PageVisitors{Path: path, Visitors: int(count)})
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}

	sort.Slice(results, func(i, j int) bool { return results[i].Visitors > results[j].Visitors })
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// * GetActiveVisitorsCount returns the number of unique active visitors in the last 5 minutes
// * This replaces the expensive PostgreSQL query with a fast Redis ZCount
func (t *Tracker) GetActiveVisitorsCount(siteID string) (int, error) {
	key := fmt.Sprintf("%s:%s", siteKeyPrefix, siteID)

	ctx, cancel := context.WithTimeout(t.ctx, 2*time.Second)
	defer cancel()

	// * Calculate time window (last 5 minutes)
	now := float64(time.Now().Unix())
	min := now - realtimeWindow.Seconds()

	// * Count unique sessions in the time window
	// * ZCount is O(log(N)) vs PostgreSQL COUNT(DISTINCT) which is O(N)
	count, err := t.client.ZCount(ctx, key, fmt.Sprintf("%f", min), fmt.Sprintf("%f", now)).Result()
	if err == redis.Nil {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	metrics.RealtimeActiveVisitors.Set(float64(count))
	return int(count), nil
}

// GetActiveSessionIDs returns the session ids active in the same five-minute window
// GetActiveVisitorsCount counts, rather than just their number.
//
// It exists for the Visitors surface, which needs to put a live dot on the ROWS that are
// active — a count cannot say which. The set is small by construction (it is bounded by
// the window, not by the site's history), so returning it whole is cheap; there is no
// pagination here on purpose, because a partial set would silently render a live visitor
// as idle, which is worse than the extra members.
//
// Membership is not a privacy widening: session_id never leaves the server. The caller
// maps these onto visitor keys in SQL and the ids themselves are discarded.
func (t *Tracker) GetActiveSessionIDs(siteID string) ([]string, error) {
	key := fmt.Sprintf("%s:%s", siteKeyPrefix, siteID)

	ctx, cancel := context.WithTimeout(t.ctx, 2*time.Second)
	defer cancel()

	now := float64(time.Now().Unix())
	min := now - realtimeWindow.Seconds()

	ids, err := t.client.ZRangeByScore(ctx, key, &redis.ZRangeBy{
		Min: fmt.Sprintf("%f", min),
		Max: fmt.Sprintf("%f", now),
	}).Result()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// * cleanupLoop periodically removes expired entries from Redis
func (t *Tracker) cleanupLoop() {
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-t.ctx.Done():
			return
		case <-ticker.C:
			t.cleanupExpired()
		}
	}
}

// * cleanupExpired removes sessions older than 5 minutes from all site keys
// * and from per-page keys under the pulse:realtime:pages:* prefix.
func (t *Tracker) cleanupExpired() {
	ctx, cancel := context.WithTimeout(t.ctx, 10*time.Second)
	defer cancel()

	cutoff := fmt.Sprintf("%f", float64(time.Now().Add(-realtimeWindow).Unix()))

	// * scanAndClean finds all keys matching pattern and removes expired entries in one pipeline pass.
	scanAndClean := func(pattern string) {
		var keys []string
		var cursor uint64
		for {
			var batch []string
			var err error
			batch, cursor, err = t.client.Scan(ctx, cursor, pattern, scanCount).Result()
			if err != nil {
				slog.Error("realtime tracker failed to scan keys", "error", err, "pattern", pattern)
				return
			}
			keys = append(keys, batch...)
			if cursor == 0 {
				break
			}
		}

		if len(keys) == 0 {
			return
		}

		pipe := t.client.Pipeline()
		for _, key := range keys {
			pipe.ZRemRangeByScore(ctx, key, "-inf", cutoff)
		}
		if _, execErr := pipe.Exec(ctx); execErr != nil {
			slog.Error("realtime tracker cleanup failed", "error", execErr, "pattern", pattern)
		}
	}

	// * Clean site-level session keys
	scanAndClean(fmt.Sprintf("%s:*", siteKeyPrefix))

	// * Clean per-page session keys
	scanAndClean("pulse:realtime:pages:*")
}

// * HealthCheck verifies the Redis connection is working
func (t *Tracker) HealthCheck(ctx context.Context) error {
	return t.client.Ping(ctx).Err()
}
