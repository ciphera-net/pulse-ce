package features

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// OptInBus tells every replica at once that a team's beta switch changed, so each one reads the
// set again (OptIns.Kick) instead of waiting for its next refresh. Without it the replica that did
// not make the change keeps the old answer for up to an interval (15 s): a team created with its
// creator's beta switch on (ruling R68, 04-12-2026) would be shown the old setup screens by
// that replica right after "Create team", and a switch turned on in Settings would read as off
// there. The message carries no team and no value, only that something changed: every replica
// re-reads the truth, organizations.beta_features_enabled. Best effort, as the realtime hub's
// signal is: a lost message costs one interval, as before the bus existed.
type OptInBus struct {
	rdb     *redis.Client
	channel string
}

// NewOptInBus builds the bus on Redis. env namespaces the channel, as the realtime hub's is; pass
// cfg.Env. A nil client gives a bus that announces nothing and listens to nothing.
func NewOptInBus(rdb *redis.Client, env string) *OptInBus {
	env = strings.TrimSpace(strings.ToLower(env))
	if env == "" {
		env = "unknown"
	}
	return &OptInBus{rdb: rdb, channel: "pulse:beta-optins:" + env}
}

// Channel is the bus's pub/sub channel. Exported so a test can assert the environment namespacing.
func (b *OptInBus) Channel() string { return b.channel }

// announceTimeout bounds the publish, so a Redis that hangs never holds the request that made the
// change.
const announceTimeout = 2 * time.Second

// Announce says that a team's beta switch changed. Call it after the change is committed: the
// replicas that hear it read the set from Postgres, and must see the change there.
func (b *OptInBus) Announce(ctx context.Context) {
	if b == nil || b.rdb == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, announceTimeout)
	defer cancel()
	if err := b.rdb.Publish(ctx, b.channel, "1").Err(); err != nil {
		slog.Warn("features: could not announce a beta switch change; the other replicas follow at their next refresh", "error", err)
	}
}

// Listen subscribes this replica to the bus and kicks o on every message, its own announcements
// included, until ctx ends. One subscription per replica.
func (b *OptInBus) Listen(ctx context.Context, o *OptIns) {
	if b == nil || b.rdb == nil || o == nil {
		return
	}
	sub := b.rdb.Subscribe(ctx, b.channel)
	defer func() { _ = sub.Close() }()
	slog.Info("features: listening for beta switch changes", "channel", b.channel)
	ch := sub.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ch:
			if !ok {
				return
			}
			o.Kick()
		}
	}
}
