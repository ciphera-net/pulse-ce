package ratelimit

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestLimiter(t *testing.T) (*PageviewLimiter, *miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })
	return NewPageviewLimiter(rc), mr, rc
}

// TestHardLimitUsesItsOwnKey is the regression test for the rollout hazard the key
// rename exists to close.
//
// The pre-15-08-2026 key `pulse:org_over_limit` meant "at 100% of the PLAN limit" and
// ingestion refused on it. The new key means "at the HARD CEILING". If the new
// reader looked at the old key, an old pod's flag — written under the old meaning
// during a rollout — would refuse traffic the new rules say must be stored, which is
// precisely the data destruction this whole change removes.
//
// The old key is seeded here with a STAMP-SHAPED value on purpose. Seeding the
// legacy literal "1" proves nothing: it fails to parse and so fails open by
// accident, which would let a reader pointed at the wrong key pass this test.
func TestHardLimitUsesItsOwnKey(t *testing.T) {
	limiter, _, rc := newTestLimiter(t)
	ctx := context.Background()
	const orgID = "org-1"

	stamp, err := json.Marshal(HardLimitStamp{SetAt: time.Now().UTC(), Usage: 99_999, Ceiling: 10_000})
	if err != nil {
		t.Fatalf("marshal stamp: %v", err)
	}
	if err := rc.Set(ctx, "pulse:org_over_limit:"+orgID, stamp, time.Hour).Err(); err != nil {
		t.Fatalf("seed legacy key: %v", err)
	}

	if limiter.IsOverHardLimit(ctx, orgID) {
		t.Error("a flag at the PRE-15-08 key must never enforce the hard ceiling")
	}

	// And the legacy literal the old code actually wrote is ignored too.
	if err := rc.Set(ctx, "pulse:org_over_limit:"+orgID, "1", time.Hour).Err(); err != nil {
		t.Fatalf("seed legacy literal: %v", err)
	}
	if limiter.IsOverHardLimit(ctx, orgID) {
		t.Error(`the legacy "1" flag must not enforce the new meaning`)
	}
}

func TestHardLimitWritesTheNewKeyWithATTL(t *testing.T) {
	limiter, mr, _ := newTestLimiter(t)
	ctx := context.Background()
	const orgID = "org-1"

	limiter.SetOverHardLimit(ctx, orgID, 12_345, 10_000)

	key := "pulse:org_over_hard_limit:" + orgID
	if !mr.Exists(key) {
		t.Fatalf("want the flag at %q; keys present: %v", key, mr.Keys())
	}
	if ttl := mr.TTL(key); ttl <= 0 || ttl > 24*time.Hour {
		// Expiry is the freshness mechanism: without it a flag set by a checker that
		// then stopped running would block an org forever.
		t.Errorf("TTL: want (0, 24h], got %v", ttl)
	}
}

// TestHardLimitStampCarriesItsEvidence: the flag it replaced was the bare string
// "1", which could answer "is this org blocked" and nothing else. When ingestion
// started refusing a customer's traffic, that key was the entire audit trail.
func TestHardLimitStampCarriesItsEvidence(t *testing.T) {
	limiter, _, _ := newTestLimiter(t)
	ctx := context.Background()
	const orgID = "org-1"

	before := time.Now().Add(-time.Second)
	limiter.SetOverHardLimit(ctx, orgID, 12_345, 10_000)

	got := limiter.GetHardLimitStamp(ctx, orgID)
	if got == nil {
		t.Fatal("no stamp stored")
	}
	if got.Usage != 12_345 || got.Ceiling != 10_000 {
		t.Errorf("stamp: want usage=12345 ceiling=10000, got usage=%d ceiling=%d", got.Usage, got.Ceiling)
	}
	if got.SetAt.Before(before) {
		t.Errorf("SetAt not recorded: %v", got.SetAt)
	}
	if !limiter.IsOverHardLimit(ctx, orgID) {
		t.Error("a stamp whose usage is at or above its ceiling must enforce")
	}
}

func TestHardLimitClearRemovesTheFlag(t *testing.T) {
	limiter, _, _ := newTestLimiter(t)
	ctx := context.Background()
	const orgID = "org-1"

	limiter.SetOverHardLimit(ctx, orgID, 12_345, 10_000)
	limiter.ClearOverHardLimit(ctx, orgID)

	if limiter.IsOverHardLimit(ctx, orgID) {
		t.Error("cleared flag still enforcing — this is the paid-but-still-blocked bug")
	}
	if limiter.GetHardLimitStamp(ctx, orgID) != nil {
		t.Error("stamp survived the clear")
	}
}

// TestHardLimitFailsOpen covers every way the read can go wrong. Refusing a
// customer's traffic because Redis held something we could not parse would destroy
// data on an infrastructure fault; the ceiling is a backstop, not a security control.
func TestHardLimitFailsOpen(t *testing.T) {
	limiter, _, rc := newTestLimiter(t)
	ctx := context.Background()

	t.Run("no flag at all", func(t *testing.T) {
		if limiter.IsOverHardLimit(ctx, "never-seen") {
			t.Error("an org with no flag must be allowed")
		}
	})

	t.Run("unparseable value", func(t *testing.T) {
		if err := rc.Set(ctx, "pulse:org_over_hard_limit:garbage", "{not json", time.Hour).Err(); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if limiter.IsOverHardLimit(ctx, "garbage") {
			t.Error("an unreadable stamp must fail open")
		}
	})

	t.Run("stamp with a zero ceiling", func(t *testing.T) {
		// A ceiling of 0 would make every org "over" it. Absence of a number must
		// never read as "refuse everything".
		stamp, _ := json.Marshal(HardLimitStamp{SetAt: time.Now().UTC(), Usage: 0, Ceiling: 0})
		if err := rc.Set(ctx, "pulse:org_over_hard_limit:zeroed", stamp, time.Hour).Err(); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if limiter.IsOverHardLimit(ctx, "zeroed") {
			t.Error("a zero ceiling must not enforce")
		}
	})

	t.Run("redis unreachable", func(t *testing.T) {
		dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
		defer func() { _ = dead.Close() }()
		if NewPageviewLimiter(dead).IsOverHardLimit(ctx, "org-1") {
			t.Error("a Redis outage must not start dropping pageviews")
		}
	})

	t.Run("usage below the recorded ceiling", func(t *testing.T) {
		stamp, _ := json.Marshal(HardLimitStamp{SetAt: time.Now().UTC(), Usage: 9_999, Ceiling: 10_000})
		if err := rc.Set(ctx, "pulse:org_over_hard_limit:under", stamp, time.Hour).Err(); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if limiter.IsOverHardLimit(ctx, "under") {
			t.Error("a stale stamp recording usage under its ceiling must not enforce")
		}
	})
}

// TestHardLimitHoldReArmsOnlyAnExistingFlag (PUL-16): the usage checker holds the flag of an org it
// could not measure. Holding re-arms an existing flag's TTL, keeps its evidence, and never creates a
// flag for an org that has none (that would refuse traffic on no evidence at all).
func TestHardLimitHoldReArmsOnlyAnExistingFlag(t *testing.T) {
	limiter, mr, _ := newTestLimiter(t)
	ctx := context.Background()

	limiter.SetOverHardLimit(ctx, "flagged", 12_345, 10_000)
	key := "pulse:org_over_hard_limit:flagged"
	mr.FastForward(20 * time.Hour)
	if ttl := mr.TTL(key); ttl > 5*time.Hour {
		t.Fatalf("setup: TTL after 20h = %v, want <= 4h", ttl)
	}
	limiter.HoldOverHardLimit(ctx, "flagged")
	if ttl := mr.TTL(key); ttl < 23*time.Hour {
		t.Errorf("TTL after hold = %v, want re-armed to ~24h", ttl)
	}
	if stamp := limiter.GetHardLimitStamp(ctx, "flagged"); stamp == nil || stamp.Usage != 12_345 {
		t.Errorf("hold changed the flag's evidence: %+v", stamp)
	}

	limiter.HoldOverHardLimit(ctx, "never-flagged")
	if mr.Exists("pulse:org_over_hard_limit:never-flagged") {
		t.Error("holding an org with no flag created one")
	}
}
