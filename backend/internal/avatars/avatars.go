// Package avatars resolves other people's avatar seeds for the dashboard
// (PUL-21 step 2, an internal note §6).
//
// Every Ciphera app draws a person as a generated avatar seeded by
// `avatar_seed ?? user id`. The seed is stored on the Ciphera ID account; a
// person who never pressed "Generate a new avatar" has none and is drawn from
// their user id. Pulse shows OTHER people (team members, audit actors, MCP
// grant owners), so it asks id-backend for their seeds.
//
// 🔑 PULSE DECIDES WHO, ID SUPPLIES THE SEED. id-backend holds no teams and
// cannot judge who may see whom, so a route asks only for the ids it already
// returns to the caller under its own permission check. The seeds inherit that
// check; nothing here authorises anything.
//
// 🔑 FRESH ON EVERY READ, REDIS ONLY FOR FAILURE. id-backend is asked on every
// call, so a new avatar shows on the next fetch with no TTL to wait out and no
// invalidation to build. Redis keeps the last good answer per person
// (`pulse:avatar:<user id>`) and is read ONLY when id-backend fails, so an
// outage serves the avatar a person had rather than flipping everyone back to
// their default. Every successful answer rewrites the copies to mirror it:
// present seeds are stored, and ids that came back without one are DELETED —
// which is also how an erased account's copy disappears.
package avatars

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

const (
	keyPrefix = "pulse:avatar:"
	// copyTTL bounds how long a stale-if-error copy can outlive the last time
	// anybody looked that person up.
	copyTTL = 30 * 24 * time.Hour
	// lookupTimeout keeps a slow id-backend from slowing the members list: past
	// it, the copies answer.
	lookupTimeout = 800 * time.Millisecond
)

// SeedSource is where avatar seeds come from: Ciphera ID in Cloud (*identity.Client), the Community Edition's own
// accounts later.
type SeedSource interface {
	AvatarSeeds(ctx context.Context, userIDs []string) (map[string]string, error)
}

// Resolver looks avatar seeds up. A nil *Resolver is usable and answers an
// empty map, so every caller draws user-id avatars (local development without
// ciphera-id configured).
type Resolver struct {
	src SeedSource
	rdb *redis.Client
}

// New returns a Resolver over src, or nil when there is none: a nil src, or one
// that reports itself not configured (a nil *identity.Client says so through
// Enabled). rdb may be nil: lookups then work without the outage copy.
func New(src SeedSource, rdb *redis.Client) *Resolver {
	if src == nil {
		return nil
	}
	if e, ok := src.(interface{ Enabled() bool }); ok && !e.Enabled() {
		return nil
	}
	return newResolver(src, rdb)
}

func newResolver(src SeedSource, rdb *redis.Client) *Resolver {
	return &Resolver{src: src, rdb: rdb}
}

// Seeds returns the stored seed of every listed person who has one. Ids that
// are not uuids are ignored; duplicates collapse. Never an error: a failure is
// served from the copies, and a person with neither is simply absent (drawn
// from their user id), counted on pulse_avatar_seed_lookup_total.
func (r *Resolver) Seeds(ctx context.Context, userIDs []string) map[string]string {
	out := map[string]string{}
	if r == nil {
		return out
	}
	ids := canonical(userIDs)
	if len(ids) == 0 {
		return out
	}

	lookupCtx, cancel := context.WithTimeout(ctx, lookupTimeout)
	seeds, err := r.src.AvatarSeeds(lookupCtx, ids)
	cancel()
	if err == nil {
		for _, id := range ids {
			if s, ok := seeds[id]; ok {
				out[id] = s
			}
		}
		r.mirror(ctx, ids, out)
		metrics.AvatarSeedLookupTotal.WithLabelValues("ok").Inc()
		return out
	}

	slog.Warn("avatar seeds: id-backend lookup failed; serving the last good copies", "error", err, "ids", len(ids))
	r.readCopies(ctx, ids, out)
	if len(out) > 0 {
		metrics.AvatarSeedLookupTotal.WithLabelValues("stale").Inc()
	} else {
		metrics.AvatarSeedLookupTotal.WithLabelValues("miss").Inc()
	}
	return out
}

// Forget deletes one person's copy. The erase cascade calls it, so no copy
// outlives the account even if nobody looks that person up again.
func (r *Resolver) Forget(ctx context.Context, userID string) {
	if r == nil || r.rdb == nil {
		return
	}
	if err := r.rdb.Del(ctx, keyPrefix+userID).Err(); err != nil {
		slog.Warn("avatar seeds: could not delete a copy", "error", err)
	}
}

// mirror makes the copies match id-backend's answer: store what came back,
// delete what did not. Best effort: a Redis failure only costs the outage copy.
func (r *Resolver) mirror(ctx context.Context, ids []string, seeds map[string]string) {
	if r.rdb == nil {
		return
	}
	pipe := r.rdb.Pipeline()
	for _, id := range ids {
		if s, ok := seeds[id]; ok {
			pipe.Set(ctx, keyPrefix+id, s, copyTTL)
		} else {
			pipe.Del(ctx, keyPrefix+id)
		}
	}
	if _, err := pipe.Exec(ctx); err != nil {
		slog.Debug("avatar seeds: could not refresh the copies", "error", err)
	}
}

func (r *Resolver) readCopies(ctx context.Context, ids []string, out map[string]string) {
	if r.rdb == nil {
		return
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = keyPrefix + id
	}
	vals, err := r.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		slog.Debug("avatar seeds: could not read the copies", "error", err)
		return
	}
	for i, v := range vals {
		if s, ok := v.(string); ok && s != "" {
			out[ids[i]] = s
		}
	}
}

func canonical(userIDs []string) []string {
	seen := make(map[string]struct{}, len(userIDs))
	ids := make([]string, 0, len(userIDs))
	for _, raw := range userIDs {
		u, err := uuid.Parse(raw)
		if err != nil {
			continue
		}
		s := u.String()
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		ids = append(ids, s)
	}
	return ids
}
