package ratelimit

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestHashSessionID_Deterministic(t *testing.T) {
	id := "session-abc-123"
	h1 := HashSessionID(id)
	h2 := HashSessionID(id)
	if h1 != h2 {
		t.Errorf("HashSessionID not deterministic: %q vs %q", h1, h2)
	}
}

func TestHashSessionID_DifferentInputs(t *testing.T) {
	h1 := HashSessionID("session-1")
	h2 := HashSessionID("session-2")
	if h1 == h2 {
		t.Errorf("HashSessionID produced same hash for different inputs: %q", h1)
	}
}

func TestHashSessionID_Length(t *testing.T) {
	h := HashSessionID("test-session")
	// * SHA256 first 8 bytes = 16 hex chars
	if len(h) != 16 {
		t.Errorf("HashSessionID length: got %d, want 16", len(h))
	}
}

func TestHashSessionID_HexOutput(t *testing.T) {
	h := HashSessionID("test-session")
	for _, c := range h {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			t.Errorf("HashSessionID contains non-hex char: %c in %q", c, h)
		}
	}
}

func TestHashSessionID_EmptyInput(t *testing.T) {
	h := HashSessionID("")
	if h == "" {
		t.Error("HashSessionID returned empty string for empty input")
	}
	if len(h) != 16 {
		t.Errorf("HashSessionID length for empty input: got %d, want 16", len(h))
	}
}

func TestConstants(t *testing.T) {
	if perSiteEventLimit != 1000 {
		t.Errorf("perSiteEventLimit: got %d, want 1000", perSiteEventLimit)
	}
	if perSessionEventLimit != 60 {
		t.Errorf("perSessionEventLimit: got %d, want 60", perSessionEventLimit)
	}
}

func TestKeyPrefixes(t *testing.T) {
	if siteKeyPrefix == "" {
		t.Error("siteKeyPrefix is empty")
	}
	if sessionKeyPrefix == "" {
		t.Error("sessionKeyPrefix is empty")
	}
	if siteKeyPrefix == sessionKeyPrefix {
		t.Error("site and session key prefixes should be different")
	}
}

// ── IsDuplicateEvent: the two directions of the 25-08-2026 key change ────────
//
// The deny direction (same name, same bucket → duplicate) is the bot rule.
// The ALLOW direction is the one only a test can hold in place (mutation
// testing cannot — see denylists-need-allow-direction-tests): two DISTINCT
// events in one bucket MUST both pass, because that is what a legitimate SPA
// route change produces (pageview + on-load custom event, measured 144µs
// apart in production), and the name-blind predecessor ate one of them.

func newEventLimiter(t *testing.T) *EventRateLimiter {
	t.Helper()
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })
	return NewEventRateLimiter(rc)
}

// runInOneBucket retries fn until both its calls land in the same 100ms
// bucket — two immediate calls almost always do, but a boundary can fall
// between them and flake the test.
//
// 🔴 fn RECEIVES THE ATTEMPT NUMBER AND MUST NAMESPACE ITS KEYS WITH IT.
// Do not "simplify" this back to a no-arg func.
//
// fn is SIDE-EFFECTING: every IsDuplicateEvent call SetNX's a dedup key that
// lives for dedupTTL (1s), which outlasts the whole retry loop. So a retry does
// not start from a clean slate — it reads whatever the aborted attempt wrote.
// The straddle case makes that collision certain rather than unlikely:
//
//	attempt 1  call 1 → writes key(…, bucket N)      → false
//	           …clock crosses the boundary…
//	attempt 1  call 2 → writes key(…, bucket N+1)    → false
//	           before != after, so retry — INSIDE bucket N+1
//	attempt 2  call 2 → key(…, bucket N+1) EXISTS    → true  ← not a real duplicate
//
// i.e. the retry runs in exactly the bucket the previous attempt's second call
// already claimed. Measured 27-08-2026 over 60,000 iterations: 230 / 225 / 198
// failures across the three tests below (~0.38% each per run, ≈1.1% per
// full-suite run) — rare enough to be dismissed as "a flake", frequent enough
// to redden CI regularly, and it reads as a bug in IsDuplicateEvent rather than
// in this helper.
//
// Giving each attempt its own session id makes attempts independent, so no
// attempt can observe another's writes. A sleep or a larger retry budget would
// only change the odds.
func runInOneBucket(t *testing.T, fn func(attempt int) (first, second bool)) (bool, bool) {
	t.Helper()
	for i := 0; i < 20; i++ {
		before := time.Now().UnixMilli() / dedupBucketMs
		a, b := fn(i)
		after := time.Now().UnixMilli() / dedupBucketMs
		if before == after {
			return a, b
		}
	}
	t.Fatal("could not land two calls in one 100ms bucket after 20 tries")
	return false, false
}

func TestIsDuplicateEvent_SameNameSameBucketIsDuplicate(t *testing.T) {
	erl := newEventLimiter(t)
	ctx := context.Background()
	first, second := runInOneBucket(t, func(attempt int) (bool, bool) {
		sess := fmt.Sprintf("sess-a-%d", attempt) // per-attempt: see runInOneBucket
		return erl.IsDuplicateEvent(ctx, "site-1", sess, "pageview"),
			erl.IsDuplicateEvent(ctx, "site-1", sess, "pageview")
	})
	if first {
		t.Error("first event of a pair must not be a duplicate")
	}
	if !second {
		t.Error("same name in the same bucket must dedup — the bot rule")
	}
}

func TestIsDuplicateEvent_DistinctNamesSameBucketBothPass(t *testing.T) {
	erl := newEventLimiter(t)
	ctx := context.Background()
	first, second := runInOneBucket(t, func(attempt int) (bool, bool) {
		sess := fmt.Sprintf("sess-b-%d", attempt) // per-attempt: see runInOneBucket
		return erl.IsDuplicateEvent(ctx, "site-1", sess, "pageview"),
			erl.IsDuplicateEvent(ctx, "site-1", sess, "welcome_completed")
	})
	if first || second {
		t.Errorf("distinct events co-fired in one bucket must BOTH pass (first=%v second=%v) — the name-blind key ate one of every signup's completion pair", first, second)
	}
}

func TestIsDuplicateEvent_SessionsDoNotCollide(t *testing.T) {
	erl := newEventLimiter(t)
	ctx := context.Background()
	first, second := runInOneBucket(t, func(attempt int) (bool, bool) {
		// two DIFFERENT sessions, both namespaced per attempt
		sessC := fmt.Sprintf("sess-c-%d", attempt)
		sessD := fmt.Sprintf("sess-d-%d", attempt)
		return erl.IsDuplicateEvent(ctx, "site-1", sessC, "pageview"),
			erl.IsDuplicateEvent(ctx, "site-1", sessD, "pageview")
	})
	if first || second {
		t.Error("different sessions must never dedup against each other")
	}
}

func TestIsDuplicateEvent_RedisDownFailsOpen(t *testing.T) {
	rc := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"}) // nothing listens
	t.Cleanup(func() { _ = rc.Close() })
	erl := NewEventRateLimiter(rc)
	if erl.IsDuplicateEvent(context.Background(), "site-1", "sess-e", "pageview") {
		t.Error("redis unavailable must fail open (allow the event)")
	}
}
