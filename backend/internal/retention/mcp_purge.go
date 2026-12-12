package retention

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
)

// * MCPPurger bounds the MCP authorization server's tables (migration 192):
// * access tokens mint hourly and refresh tokens on every rotation, so
// * without a purge mcp_tokens grows for as long as an assistant is
// * connected. What is kept, and why, is on database.PurgeMCPExpired.
type MCPPurger struct {
	db       *database.Client
	interval time.Duration
	lock     *distributed.Lock
}

// * NewMCPPurger purges on the interval; lock may be nil (single instance).
func NewMCPPurger(db *database.Client, interval time.Duration, lock *distributed.Lock) *MCPPurger {
	return &MCPPurger{db: db, interval: interval, lock: lock}
}

// * Start runs once immediately, then on the interval, until ctx ends.
func (p *MCPPurger) Start(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	p.runWithLock(ctx)
	for {
		select {
		case <-ctx.Done():
			slog.Info("mcp purger stopped")
			return
		case <-ticker.C:
			p.runWithLock(ctx)
		}
	}
}

func (p *MCPPurger) runWithLock(ctx context.Context) {
	if p.lock == nil {
		p.purge(ctx)
		return
	}
	const name = "retention:mcp-purge"
	owner, err := p.lock.Acquire(ctx, name, 30*time.Minute)
	if err != nil {
		slog.Error("failed to acquire mcp purge lock", "error", err)
		return
	}
	if owner == "" {
		return
	}
	p.purge(ctx)
	if err := p.lock.Release(ctx, name, owner); err != nil {
		slog.Error("failed to release mcp purge lock", "error", err)
	}
}

func (p *MCPPurger) purge(ctx context.Context) {
	n, err := p.db.PurgeMCPExpired(ctx, time.Now())
	if err != nil {
		slog.Error("mcp purge failed", "error", err)
		return
	}
	slog.Info("mcp purge complete", "tokens", n.Tokens, "connections", n.Grants, "dcr_clients", n.DCRClients)
}
