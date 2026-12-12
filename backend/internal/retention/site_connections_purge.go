package retention

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
)

// SiteConnectionsPurger deletes the site connections (migration 318, the WordPress plugin's "Connect to Pulse") that
// were revoked more than database.SiteConnectionRetention ago (B7 of
// an internal note). A live connection is never touched. It runs
// whatever the wordpress-connect-disabled switch says: the table exists either way, and a switch flip must not
// strand what is there.
type SiteConnectionsPurger struct {
	db       *database.Client
	interval time.Duration
	lock     *distributed.Lock
	now      func() time.Time
}

// NewSiteConnectionsPurger purges on the interval; lock may be nil (single instance).
func NewSiteConnectionsPurger(db *database.Client, interval time.Duration, lock *distributed.Lock) *SiteConnectionsPurger {
	return &SiteConnectionsPurger{db: db, interval: interval, lock: lock, now: time.Now}
}

// Start runs once immediately, then on the interval, until ctx ends.
func (p *SiteConnectionsPurger) Start(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	p.runWithLock(ctx)
	for {
		select {
		case <-ctx.Done():
			slog.Info("site connections purger stopped")
			return
		case <-ticker.C:
			p.runWithLock(ctx)
		}
	}
}

func (p *SiteConnectionsPurger) runWithLock(ctx context.Context) {
	if p.lock == nil {
		p.purge(ctx)
		return
	}
	const name = "retention:site-connections-purge"
	owner, err := p.lock.Acquire(ctx, name, 30*time.Minute)
	if err != nil {
		slog.Error("failed to acquire site connections purge lock", "error", err)
		return
	}
	if owner == "" {
		return
	}
	p.purge(ctx)
	if err := p.lock.Release(ctx, name, owner); err != nil {
		slog.Error("failed to release site connections purge lock", "error", err)
	}
}

func (p *SiteConnectionsPurger) purge(ctx context.Context) {
	n, err := p.db.PurgeRevokedSiteConnections(ctx, p.now().Add(-database.SiteConnectionRetention))
	if err != nil {
		slog.Error("site connections purge failed", "error", err)
		return
	}
	slog.Info("site connections purge complete", "deleted", n)
}
