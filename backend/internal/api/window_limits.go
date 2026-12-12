package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/redis/go-redis/v9"
)

// siteScanHostKey hashes a host for a counter key: the key only buckets a count, so plain SHA-256 is enough.
func siteScanHostKey(host string) string {
	sum := sha256.Sum256([]byte(host))
	return hex.EncodeToString(sum[:])
}

// incrWithin counts one under key for window and reports the new count. A Redis error is returned,
// and every caller treats it as a refusal (review C11): an unlimited scanner is the wrong failure.
func incrWithin(ctx context.Context, rdb *redis.Client, key string, window time.Duration) (int64, error) {
	return atomicIncrScript.Run(ctx, rdb, []string{key}, int(window.Seconds())).Int64()
}
