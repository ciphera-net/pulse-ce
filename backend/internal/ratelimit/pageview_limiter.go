// Package ratelimit provides event-specific rate limiting for ingestion endpoints.
// PageviewLimiter enforces the per-organization HARD CEILING — the runaway backstop
// — using a Redis flag set and cleared by the billing usage checker.
//
// It does not enforce plan limits. Crossing a plan limit is a billing event that
// costs money, not data; only the hard ceiling refuses an event. See
// internal/billing/entitlement.go for why that split exists.
package ratelimit

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// orgOverHardLimitPrefix keys the hard-ceiling flag.
	//
	// 🔴 This is a DIFFERENT key from the pre-15-08-2026 `pulse:org_over_limit`, and
	// the rename is load-bearing rather than cosmetic. The old key meant "at 100% of
	// plan" and ingestion refused on it; the new one means "at the hard ceiling". A
	// shared key would let an old pod's flag, written under the old meaning, enforce
	// the new one for up to a rollout's length — refusing traffic that the new rules
	// say must be stored. Old keys are read by nobody after this deploy and expire on
	// their own 24h TTL.
	orgOverHardLimitPrefix = "pulse:org_over_hard_limit"

	// orgOverHardLimitTTL auto-expires the flag as a safety net so a stale one cannot
	// persist if the usage checker stops running. The checker ticks every 6h, so this
	// is 4x headroom. Expiry is the freshness mechanism; the stamp below is the
	// evidence of WHY a flag is set, for a human reading the key.
	orgOverHardLimitTTL = 24 * time.Hour
)

// HardLimitStamp is the value stored behind the hard-ceiling flag.
//
// The flag it replaces was the bare string "1", which could answer "is this org
// blocked" and nothing else: not when the decision was taken, not what usage it was
// taken on, not what ceiling it was compared against. When ingestion started
// refusing a customer's traffic, that key was the whole audit trail.
type HardLimitStamp struct {
	// SetAt is when the checker took this decision.
	SetAt time.Time `json:"set_at"`
	// Usage is the metered pageview count the decision was taken on.
	Usage int64 `json:"usage"`
	// Ceiling is the hard ceiling that usage was compared against.
	Ceiling int64 `json:"ceiling"`
}

// PageviewLimiter checks whether an organization has exceeded its hard ceiling.
// The flag is set by the billing usage checker (background goroutine) and read on
// the event ingestion hot path.
type PageviewLimiter struct {
	client *redis.Client
}

// NewPageviewLimiter creates a new limiter. The Redis client lifecycle is managed by the caller.
func NewPageviewLimiter(client *redis.Client) *PageviewLimiter {
	return &PageviewLimiter{client: client}
}

func hardLimitKey(orgID string) string {
	return fmt.Sprintf("%s:%s", orgOverHardLimitPrefix, orgID)
}

// IsOverHardLimit reports whether the org has been flagged at its hard ceiling.
//
// Fails OPEN on every error — a missing key, a Redis outage, or a value this build
// cannot parse. Refusing a customer's traffic because we could not read Redis, or
// because a future build wrote a stamp shape this one does not know, would destroy
// data on an infrastructure fault. The ceiling is a backstop against runaway volume;
// it is not a security control, and it is not worth a single dropped pageview of
// uncertainty.
func (pl *PageviewLimiter) IsOverHardLimit(ctx context.Context, orgID string) bool {
	val, err := pl.client.Get(ctx, hardLimitKey(orgID)).Result()
	if err != nil {
		// redis.Nil (not flagged) and a genuine Redis failure both mean "allow".
		return false
	}
	var stamp HardLimitStamp
	if err := json.Unmarshal([]byte(val), &stamp); err != nil {
		slog.Error("hard-limit flag is unparseable; failing open",
			"component", "billing", "orgID", orgID, "error", err)
		return false
	}
	return stamp.Ceiling > 0 && stamp.Usage >= stamp.Ceiling
}

// GetHardLimitStamp returns the stamp behind an org's flag, for diagnostics and
// tests. Returns nil when the org is not flagged.
func (pl *PageviewLimiter) GetHardLimitStamp(ctx context.Context, orgID string) *HardLimitStamp {
	val, err := pl.client.Get(ctx, hardLimitKey(orgID)).Result()
	if err != nil {
		return nil
	}
	var stamp HardLimitStamp
	if err := json.Unmarshal([]byte(val), &stamp); err != nil {
		return nil
	}
	return &stamp
}

// SetOverHardLimit flags an org at its hard ceiling, recording the evidence.
func (pl *PageviewLimiter) SetOverHardLimit(ctx context.Context, orgID string, usage, ceiling int64) {
	payload, err := json.Marshal(HardLimitStamp{SetAt: time.Now().UTC(), Usage: usage, Ceiling: ceiling})
	if err != nil {
		slog.Error("failed to marshal hard-limit stamp", "component", "billing", "orgID", orgID, "error", err)
		return
	}
	if err := pl.client.Set(ctx, hardLimitKey(orgID), payload, orgOverHardLimitTTL).Err(); err != nil {
		slog.Error("failed to set org hard-limit flag", "component", "billing", "orgID", orgID, "error", err)
	}
}

// HoldOverHardLimit re-arms an EXISTING hard-ceiling flag's TTL without changing it, and creates
// nothing when there is no flag. The usage checker calls it when an org's usage could not be
// measured (PUL-16: a ClickHouse failure is no longer hidden by a Postgres re-read), so a missed
// measurement keeps the last known state instead of letting the 24h TTL lift a ceiling the org is
// still over. The TTL stays the safety net for a checker that stops running altogether.
func (pl *PageviewLimiter) HoldOverHardLimit(ctx context.Context, orgID string) {
	if err := pl.client.Expire(ctx, hardLimitKey(orgID), orgOverHardLimitTTL).Err(); err != nil {
		slog.Error("failed to hold org hard-limit flag", "component", "billing", "orgID", orgID, "error", err)
	}
}

// ClearOverHardLimit removes an org's flag — on the next checker pass that finds it
// under the ceiling, and synchronously the moment a plan change or renewal raises
// the ceiling. The synchronous call is what closes the paid-but-still-blocked window
// that used to last until the next 6h tick.
func (pl *PageviewLimiter) ClearOverHardLimit(ctx context.Context, orgID string) {
	if err := pl.client.Del(ctx, hardLimitKey(orgID)).Err(); err != nil {
		slog.Error("failed to clear org hard-limit flag", "component", "billing", "orgID", orgID, "error", err)
	}
}
