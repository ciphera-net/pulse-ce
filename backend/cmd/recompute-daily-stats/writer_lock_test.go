package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/config"
)

// TestResolveWriterLockWiringCarriesConfigLoadDatabasesRedisURL pins round-3 review finding (1)
// (CRITICAL, 02-10-2026) at the exact seam it lived in: the handoff between config.LoadDatabase()
// and holdWriterLock, not either function tested alone.
//
// The production defect was invisible to a test of either side in isolation: LoadDatabase()
// correctly loaded DATABASE_URL (its own tests passed), and holdWriterLock correctly rejected an
// empty REDIS_URL (its own check passes too) — but LoadDatabase never POPULATED RedisURL on the
// config it returned, so the real value in the environment never reached holdWriterLock at all.
// This test runs a REAL config.LoadDatabase() against a REDIS_URL this process set, then feeds
// the result through resolveWriterLock exactly as realMain() does, and checks which error comes
// back: holdWriterLock's own "REDIS_URL is not set" (the wiring is broken — the env value never
// arrived) vs a Redis connection failure (the wiring carried the real value all the way through;
// there is genuinely no Redis at this unreachable address, which is expected and fine here).
//
// MUTATION CHECK: reverting LoadDatabase's struct literal to `&Config{Env: getEnv("ENV", ...)}`
// (dropping RedisURL) makes this red — the error reverts to "REDIS_URL is not set" even though
// REDIS_URL names a real (if unreachable) address.
func TestResolveWriterLockWiringCarriesConfigLoadDatabasesRedisURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://tool@db/pulse")
	// Port 1 is reserved and nothing listens there — a fast, deterministic connection failure
	// rather than a real network timeout, while still being a Redis URL that PARSES cleanly (so a
	// parse failure cannot be confused with the wiring defect either).
	const unreachableRedisURL = "redis://127.0.0.1:1/0"
	t.Setenv("REDIS_URL", unreachableRedisURL)

	cfg, err := config.LoadDatabase()
	if err != nil {
		t.Fatalf("config.LoadDatabase: %v", err)
	}
	if cfg.RedisURL != unreachableRedisURL {
		t.Fatalf("setup: cfg.RedisURL = %q, want %q — LoadDatabase did not pick up REDIS_URL", cfg.RedisURL, unreachableRedisURL)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err = resolveWriterLock(ctx, cfg)
	if err == nil {
		t.Fatal("resolveWriterLock against an unreachable Redis returned no error")
	}
	if strings.Contains(err.Error(), "REDIS_URL is not set") {
		t.Fatalf("resolveWriterLock said REDIS_URL is not set even though the environment set it to %q — "+
			"the real value never reached holdWriterLock: %v", unreachableRedisURL, err)
	}
	if !strings.Contains(err.Error(), "redis:") {
		t.Errorf("want a Redis connection error (the wiring carried the real address through, and nothing listens there), got: %v", err)
	}
}

// TestResolveWriterLockRejectsAnUnsetRedisURL is the control for the test above: when REDIS_URL
// really is unset, resolveWriterLock must say so in those words, not surface holdWriterLock's old
// opaque "parse REDIS_URL: redis: invalid URL scheme" (what an always-empty cfg.RedisURL used to
// produce in production before this round's fix).
func TestResolveWriterLockRejectsAnUnsetRedisURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://tool@db/pulse")
	t.Setenv("REDIS_URL", "")

	cfg, err := config.LoadDatabase()
	if err != nil {
		t.Fatalf("config.LoadDatabase: %v", err)
	}
	if _, _, err := resolveWriterLock(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "REDIS_URL is not set") {
		t.Fatalf("resolveWriterLock with no REDIS_URL = %v, want an error naming REDIS_URL is not set", err)
	}
}

// TestRollupsReportsLockLossAndHowFarItGot pins round-3 review finding (2): when the write loop's
// context carries aggregator.ErrRollupWriterLockLost as its Cause — holdWriterLock's contract is
// to run the whole -rollups write loop under exactly that context — run() must say the lock was
// lost, not just repeat whatever error the aborted DB call happened to return, and must say how
// far the LOSING kind got before its in-flight transaction rolled back.
//
// MUTATION CHECK: deleting the `errors.Is(cause, aggregator.ErrRollupWriterLockLost)` branch (so
// run() falls through to the generic "rollups[%s]: failed after %d site-days: %v" message) makes
// this red — that generic message never mentions "lock was lost", which this test requires.
func TestRollupsReportsLockLossAndHowFarItGot(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	lockLostCause := fmt.Errorf("%w: renewal failing since 2026-10-02T00:40:00Z, safety margin exhausted", aggregator.ErrRollupWriterLockLost)
	cancel(lockLostCause)

	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

	f := &fakeRecomputer{
		rollupRangeWrote: 3,
		rollupRangeErr: map[aggregator.RollupKind]error{
			aggregator.RollupKindFunnels: fmt.Errorf("write funnels rollup range: context canceled"),
		},
	}
	var out, errOut bytes.Buffer
	code := run(ctx, f, &out, &errOut, options{
		from: from, to: to, apply: true, rollups: true,
		kinds: []aggregator.RollupKind{aggregator.RollupKindFunnels},
	})

	if code != 1 {
		t.Fatalf("exit code %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), aggregator.ErrRollupWriterLockLost.Error()) {
		t.Errorf("stderr does not say the lock was lost:\n%s", errOut.String())
	}
	if !strings.Contains(errOut.String(), "3 site-day") {
		t.Errorf("stderr does not say how far it got (3 site-days written before the loss):\n%s", errOut.String())
	}
}

// TestRollupsOrdinaryFailureIsNotMisreportedAsLockLoss is the control for the test above: an
// ordinary WriteRollupRangeForKind failure on an UNCANCELLED context (no lock loss at all) must
// keep the existing generic message, never the lock-lost wording — so the two paths stay
// distinguishable in both directions.
func TestRollupsOrdinaryFailureIsNotMisreportedAsLockLoss(t *testing.T) {
	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

	f := &fakeRecomputer{
		rollupRangeErr: map[aggregator.RollupKind]error{
			aggregator.RollupKindFunnels: fmt.Errorf("lock contention"),
		},
	}
	var out, errOut bytes.Buffer
	code := run(context.Background(), f, &out, &errOut, options{
		from: from, to: to, apply: true, rollups: true,
		kinds: []aggregator.RollupKind{aggregator.RollupKindFunnels},
	})
	if code != 1 {
		t.Fatalf("exit code %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if strings.Contains(errOut.String(), aggregator.ErrRollupWriterLockLost.Error()) {
		t.Errorf("an ordinary failure on a live context must not claim the lock was lost:\n%s", errOut.String())
	}
	if !strings.Contains(errOut.String(), "lock contention") {
		t.Errorf("stderr does not surface the underlying error:\n%s", errOut.String())
	}
}
