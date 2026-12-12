//go:build community

package ceauth

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/privacy"
	"github.com/ciphera/pulse-backend/internal/sessionmark"
	"github.com/redis/go-redis/v9"
)

// The "session ended" marks. The API's middleware refuses an access token whose session has ended
// (internal/sessionmark); in Cloud Ciphera ID writes the marks, here this package does. They live as long as an
// access token can (AccessTokenTTL, plus the middleware's minute of leeway and one more): after that every token
// issued before them has expired anyway.
const markTTL = AccessTokenTTL + 2*time.Minute

// markSessionEnded makes every access token of session sid stop working at once.
func markSessionEnded(ctx context.Context, rdb redis.Cmdable, sid string) {
	if rdb == nil || sid == "" {
		return
	}
	if err := rdb.Set(ctx, sessionmark.SessionKey(sid), "1", markTTL).Err(); err != nil {
		slog.Warn("ceauth: session-ended mark not written; the access token lives out its 15 minutes", "error", err)
	}
}

// markAllEnded makes every access token of userID issued before now stop working at once (a token from the same
// second survives: the sign-in that follows a password change).
func markAllEnded(ctx context.Context, rdb redis.Cmdable, userID string, now time.Time) {
	if rdb == nil || userID == "" {
		return
	}
	if err := rdb.Set(ctx, sessionmark.UserKey(userID), strconv.FormatInt(now.Unix(), 10), markTTL).Err(); err != nil {
		slog.Warn("ceauth: sessions-ended mark not written; access tokens live out their 15 minutes", "error", err)
	}
}

// Failed sign-ins are limited three ways within failWindow. Only failures count.
//   - one account from one network address: failsPerPair. Guessing one person's password from one place is slow.
//   - one network address, any account: failsPerAddress. Trying many accounts from one place is slow.
//   - one account, from anywhere: failsPerAccount, far higher, so it slows a guess spread over many places while
//     one person elsewhere cannot lock the account's owner out with a handful of wrong passwords.
const (
	failWindow      = 15 * time.Minute
	failsPerPair    = 10
	failsPerAddress = 50
	failsPerAccount = 100
)

type failLimiter struct {
	rdb redis.Cmdable
	// local counts when there is no Redis (and is what tests use).
	mu    sync.Mutex
	local map[string]localCount
	now   func() time.Time
}

type localCount struct {
	n     int
	until time.Time
}

func newFailLimiter(rdb redis.Cmdable) *failLimiter {
	return &failLimiter{rdb: rdb, local: map[string]localCount{}, now: time.Now}
}

type failKey struct {
	key   string
	limit int
}

// failKeys are the three counts a sign-in attempt belongs to. The identifiers are HMAC-hashed (privacy), so Redis
// holds neither the address typed nor the network address.
func failKeys(email, ip string) []failKey {
	account := privacy.HashIdentifier(normalizeLower(email))
	address := privacy.HashIdentifier(ip)
	return []failKey{
		{"ceauth:signin-fail:pair:" + privacy.HashIdentifier(account+"|"+address), failsPerPair},
		{"ceauth:signin-fail:address:" + address, failsPerAddress},
		{"ceauth:signin-fail:account:" + account, failsPerAccount},
	}
}

// addressKey is the count of failures from one network address, whatever account they named.
func addressKey(ip string) failKey {
	return failKey{"ceauth:signin-fail:address:" + privacy.HashIdentifier(ip), failsPerAddress}
}

// blockedAddress reports whether one network address is at its failure limit: a passkey sign-in names no account,
// so only the address's count applies to it.
func (l *failLimiter) blockedAddress(ctx context.Context, ip string) (bool, time.Duration) {
	k := addressKey(ip)
	n, ttl := l.get(ctx, k.key)
	if n >= k.limit {
		if ttl <= 0 {
			ttl = failWindow
		}
		return true, ttl
	}
	return false, 0
}

// failAddress counts one failed passkey sign-in against its network address.
func (l *failLimiter) failAddress(ctx context.Context, ip string) {
	l.incr(ctx, addressKey(ip).key)
}

// allow counts one request of a kind (a passkey sign-in started, an account made) from a network address and answers
// whether it is within limit for the window.
func (l *failLimiter) allow(ctx context.Context, kind, ip string, limit int) bool {
	key := "ceauth:" + kind + ":address:" + privacy.HashIdentifier(ip)
	if n, _ := l.get(ctx, key); n >= limit {
		return false
	}
	l.incr(ctx, key)
	return true
}

// blocked reports whether any count is at its limit, and how long until that window ends.
func (l *failLimiter) blocked(ctx context.Context, email, ip string) (bool, time.Duration) {
	for _, k := range failKeys(email, ip) {
		n, ttl := l.get(ctx, k.key)
		if n >= k.limit {
			if ttl <= 0 {
				ttl = failWindow
			}
			return true, ttl
		}
	}
	return false, 0
}

// fail counts one failed sign-in in each of its three counts.
func (l *failLimiter) fail(ctx context.Context, email, ip string) {
	for _, k := range failKeys(email, ip) {
		l.incr(ctx, k.key)
	}
}

func (l *failLimiter) get(ctx context.Context, key string) (int, time.Duration) {
	if l.rdb != nil {
		n, err := l.rdb.Get(ctx, key).Int()
		if err == nil {
			ttl, _ := l.rdb.TTL(ctx, key).Result()
			return n, ttl
		}
		if err != redis.Nil {
			// * Fails open, as the session marks do: Redis down must not lock every person out.
			slog.Warn("ceauth: sign-in limit not read", "error", err)
		}
		return 0, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.local[key]
	if !l.now().Before(c.until) {
		return 0, 0
	}
	return c.n, c.until.Sub(l.now())
}

func (l *failLimiter) incr(ctx context.Context, key string) {
	if l.rdb != nil {
		if _, err := l.rdb.Incr(ctx, key).Result(); err != nil {
			slog.Warn("ceauth: sign-in limit not counted", "error", err)
			return
		}
		// * The window starts at the first failure. A key left without one (a crash between the two calls) gets it
		// * at the next failure instead of counting forever.
		if ttl, err := l.rdb.TTL(ctx, key).Result(); err == nil && ttl < 0 {
			_ = l.rdb.Expire(ctx, key, failWindow).Err()
		}
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.local[key]
	if !l.now().Before(c.until) {
		c = localCount{until: l.now().Add(failWindow)}
	}
	c.n++
	l.local[key] = c
}
