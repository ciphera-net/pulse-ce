package main

import (
	"context"
	"crypto/x509"
	"fmt"
	"os"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/distributed"
)

// holdWriterLock takes the live RollupWriter's distributed lock for the whole -rollups -apply run,
// so the in-cluster writer skips its passes while the backfill writes (aggregator.RollupWriterLockName).
// It connects to Redis the way cmd/server does (REDIS_URL, and the internal CA when the URL is TLS).
//
// The returned context is aggregator.HoldRollupWriterLock's holdCtx — the caller MUST run its
// write loop under it, not under the ctx passed in here, so a lost hold aborts an in-flight write
// instead of racing the live writer (round-3 review finding (2), 02-10-2026). release frees the
// lock and closes the client; call it before exiting (idempotent).
func holdWriterLock(ctx context.Context, redisURL string) (context.Context, func(), error) {
	// 🔴 round-3 review finding (1), CRITICAL: redis.ParseURL("") used to be what a caller with no
	// REDIS_URL actually hit, and its error ("parse REDIS_URL: redis: invalid URL scheme") reads
	// like a malformed URL, not like "nothing was configured at all" — which is what every
	// production run was silently doing before config.LoadDatabase() was fixed to read REDIS_URL.
	// Checked explicitly so the real cause is never ambiguous again, however it recurs.
	if redisURL == "" {
		return nil, nil, fmt.Errorf("REDIS_URL is not set")
	}
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, nil, fmt.Errorf("parse REDIS_URL: %w", err)
	}
	if opt.TLSConfig != nil {
		if caCert, err := os.ReadFile("/vault-secrets/tls/ca.pem"); err == nil {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(caCert)
			opt.TLSConfig.RootCAs = pool
		}
	}
	rdb := redis.NewClient(opt)
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		rdb.Close()
		return nil, nil, fmt.Errorf("redis: %w", err)
	}
	lock, err := distributed.NewLock(distributed.DefaultLockConfig(rdb))
	if err != nil {
		rdb.Close()
		return nil, nil, err
	}
	fmt.Fprintf(os.Stderr, "waiting for the live rollup writer to finish its pass (lock %s)...\n", aggregator.RollupWriterLockName)
	holdCtx, release, err := aggregator.HoldRollupWriterLock(ctx, lock, 5*time.Minute, 2*time.Second)
	if err != nil {
		rdb.Close()
		return nil, nil, err
	}
	fmt.Fprintln(os.Stderr, "holding the rollup writer lock: the live writer skips its passes until this run ends")
	return holdCtx, func() {
		release()
		rdb.Close()
	}, nil
}
