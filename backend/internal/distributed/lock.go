package distributed

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// * Lua script: only delete the key if the caller still owns it.
// * Prevents releasing a lock that was acquired by another instance after TTL expiry.
var releaseScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("del", KEYS[1])
end
return 0
`)

// * Lua script: only extend TTL if the caller still owns the lock.
var extendScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("pexpire", KEYS[1], ARGV[2])
end
return 0
`)

// * Lock provides distributed locking using Redis (Fix 8.1: Horizontal Scaling Support)
// * This ensures that when running multiple backend instances, only one instance
// * runs scheduled jobs like aggregation and retention purging.
type Lock struct {
	client *redis.Client
	prefix string
}

// * LockConfig holds configuration for distributed locks
type LockConfig struct {
	// * Client is the shared Redis client (lifecycle managed by caller)
	Client *redis.Client

	// * KeyPrefix is the prefix for all lock keys
	// * Default: "pulse:distributed:lock"
	KeyPrefix string
}

// * DefaultLockConfig returns sensible defaults
func DefaultLockConfig(client *redis.Client) LockConfig {
	return LockConfig{
		Client:    client,
		KeyPrefix: "pulse:distributed:lock",
	}
}

// * NewLock creates a new distributed lock manager
func NewLock(cfg LockConfig) (*Lock, error) {
	if cfg.Client == nil {
		return nil, fmt.Errorf("Redis client is required")
	}

	return &Lock{
		client: cfg.Client,
		prefix: cfg.KeyPrefix,
	}, nil
}

// * Acquire attempts to acquire a distributed lock.
// * Returns a non-empty owner token on success (pass it to Release/Extend),
// * or an empty string if the lock is already held by another instance.
func (l *Lock) Acquire(ctx context.Context, lockName string, ttl time.Duration) (string, error) {
	key := fmt.Sprintf("%s:%s", l.prefix, lockName)

	// * Generate a cryptographically random owner token so that only the
	// * instance that acquired the lock can release or extend it.
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate lock owner token: %w", err)
	}
	owner := hex.EncodeToString(b)

	// * Use SET NX EX for atomic lock acquisition
	// * NX = Only set if not exists
	// * EX = Set expiry
	ok, err := l.client.SetNX(ctx, key, owner, ttl).Result()
	if err != nil {
		return "", fmt.Errorf("failed to acquire lock: %w", err)
	}

	if ok {
		slog.Info("distributed lock acquired", "lockName", lockName)
		return owner, nil
	}

	return "", nil
}

// * Release releases a distributed lock only if the caller still owns it.
// * Uses a Lua script to atomically check-and-delete, preventing an instance
// * from accidentally releasing a lock that was re-acquired by another instance
// * after TTL expiry.
// releaseTimeout bounds a release, which runs detached from the caller's cancellation (see Release).
const releaseTimeout = 5 * time.Second

// Release deletes the lock if owner still holds it. It runs on a context DETACHED from ctx's
// cancellation (bounded by releaseTimeout): graceful shutdown is exactly the moment a holder
// releases, and SIGTERM has already cancelled the server context by then. On the cancelled context
// the Redis call failed, so the lock stayed held until its TTL, and every pulse-backend restart
// paused the job behind it. Measured 02-10-2026 (UTC): a pod took the rollup writer's lock at
// 00:35:56 and was stopped by a rollout two minutes later; the lock (10-minute TTL) expired at
// 00:45:56, and no rollup was written estate-wide from 00:35:58 to 00:46:02.
func (l *Lock) Release(ctx context.Context, lockName string, owner string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	key := fmt.Sprintf("%s:%s", l.prefix, lockName)

	result, err := releaseScript.Run(ctx, l.client, []string{key}, owner).Int64()
	if err != nil {
		return fmt.Errorf("failed to release lock: %w", err)
	}

	if result == 1 {
		slog.Info("distributed lock released", "lockName", lockName)
	} else {
		slog.Info("distributed lock already expired or owned by another instance", "lockName", lockName)
	}

	return nil
}

// * Extend extends the TTL of an existing lock only if the caller still owns it.
// * Use this to keep the lock while long-running operations are in progress.
// ErrLockNotHeld is what Extend returns when its compare-and-extend ran and found the key gone,
// expired, or held by another owner: the caller no longer holds the lock. Any other Extend error
// means the Redis call itself failed, and the lock may still be held. Callers tell the two apart
// with errors.Is, never by the message text.
var ErrLockNotHeld = errors.New("lock does not exist, has expired, or is owned by another instance")

func (l *Lock) Extend(ctx context.Context, lockName string, owner string, ttl time.Duration) error {
	key := fmt.Sprintf("%s:%s", l.prefix, lockName)

	result, err := extendScript.Run(ctx, l.client, []string{key}, owner, ttl.Milliseconds()).Int64()
	if err != nil {
		return fmt.Errorf("failed to extend lock: %w", err)
	}

	if result == 0 {
		return ErrLockNotHeld
	}

	return nil
}

// * IsLocked checks if a lock is currently held
func (l *Lock) IsLocked(ctx context.Context, lockName string) (bool, error) {
	key := fmt.Sprintf("%s:%s", l.prefix, lockName)

	exists, err := l.client.Exists(ctx, key).Result()
	if err != nil {
		return false, fmt.Errorf("failed to check lock status: %w", err)
	}

	return exists > 0, nil
}

// * backoffKey names the TTL'd marker SetBackoff/IsBackingOff/ClearBackoff share for name,
// * in the SAME key family as an ordinary lock (":backoff" appended to the same prefix:name
// * shape) so the two sit next to each other for anyone reading Redis directly — even though,
// * unlike an acquired lock, a backoff marker has no owner token and nothing it protects:
// * it is a plain fleet-visible flag, set by whichever pod's build last failed and read by
// * every pod (including that one) on its own next due-check.
func (l *Lock) backoffKey(name string) string {
	return fmt.Sprintf("%s:%s:backoff", l.prefix, name)
}

// SetBackoff marks name as backing off for ttl, fleet-wide: every instance sharing this Lock's
// Redis client sees the same marker on its own next IsBackingOff call, not just the pod that
// called SetBackoff. value is freeform (the caller's own attempt duration/reason, as text) and is
// never parsed back by this package — it exists purely for a human reading Redis directly to see
// why a key is backing off without cross-referencing a log line.
func (l *Lock) SetBackoff(ctx context.Context, name, value string, ttl time.Duration) error {
	if err := l.client.Set(ctx, l.backoffKey(name), value, ttl).Err(); err != nil {
		return fmt.Errorf("failed to set backoff marker: %w", err)
	}
	return nil
}

// IsBackingOff reports whether name currently carries a backoff marker — SET by ANY instance
// sharing this Lock's Redis client, not only this one's own prior SetBackoff calls. A marker with
// no remaining TTL (expired, or never set) reports false; Redis's own TTL eviction is what retires
// it, so there is nothing here to clean up on read.
func (l *Lock) IsBackingOff(ctx context.Context, name string) (bool, error) {
	n, err := l.client.Exists(ctx, l.backoffKey(name)).Result()
	if err != nil {
		return false, fmt.Errorf("failed to check backoff marker: %w", err)
	}
	return n > 0, nil
}

// ClearBackoff removes name's backoff marker, if any — called on a recovery (a build that had
// been failing now succeeds) so every instance's next IsBackingOff call sees the key as due again
// immediately, rather than waiting out a window a fix already made unnecessary.
func (l *Lock) ClearBackoff(ctx context.Context, name string) error {
	if err := l.client.Del(ctx, l.backoffKey(name)).Err(); err != nil {
		return fmt.Errorf("failed to clear backoff marker: %w", err)
	}
	return nil
}

// * Close is a no-op; the shared Redis client lifecycle is managed by the caller
func (l *Lock) Close() error {
	return nil
}

// * WithLock executes a function with distributed locking.
// * Automatically acquires lock before executing and releases after.
// * If lock cannot be acquired, returns immediately without executing.
func (l *Lock) WithLock(ctx context.Context, lockName string, ttl time.Duration, fn func() error) error {
	owner, err := l.Acquire(ctx, lockName, ttl)
	if err != nil {
		return fmt.Errorf("failed to acquire lock: %w", err)
	}

	if owner == "" {
		slog.Info("distributed lock not acquired, another instance holds it", "lockName", lockName)
		return nil
	}

	// * Ensure lock is released even if fn panics
	defer func() {
		if err := l.Release(ctx, lockName, owner); err != nil {
			slog.Error("failed to release lock", "lockName", lockName, "error", err)
		}
	}()

	return fn()
}
