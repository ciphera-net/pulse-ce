//go:build !community

package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/identity"
	"github.com/ciphera/pulse-backend/internal/iris"
)

// The §9 truth path: a 15-min level-triggered reconcile pushing EVERY org's
// full membership set through the ghost gate. The fast path (the member-write
// chokepoints calling MemberSync.SyncOrg) keeps the mirror fresh; this sweep
// is what makes drift self-healing — same discipline as everywhere else in
// the estate. Initial backfill IS the first sweep; no special-case import.
const (
	irisMembershipInterval = 15 * time.Minute
	irisMembershipLockName = "iris-membership-reconcile"
	irisMembershipLockTTL  = 5 * time.Minute
)

// StartIrisMembershipReconcile launches the sweep (immediately once at boot —
// the backfill — then every 15 minutes, under the distLock).
func StartIrisMembershipReconcile(ctx context.Context, db *database.Client, client *iris.Client, idc *identity.Client, lock *distributed.Lock) {
	if !client.Enabled() {
		slog.Warn("iris membership reconcile NOT started — iris client unconfigured")
		return
	}
	ms := &iris.MemberSync{Source: db, Iris: client, Identity: idc}
	run := func() {
		if _, err := lock.RunExclusive(ctx, irisMembershipLockName, irisMembershipLockTTL, func(c context.Context) {
			if err := ms.SyncAll(c); err != nil {
				slog.Error("iris membership reconcile: sweep finished with errors", "error", err)
			}
		}); err != nil {
			slog.Warn("iris membership reconcile: lock error", "error", err)
		}
	}
	go func() {
		run() // boot = the backfill
		ticker := time.NewTicker(irisMembershipInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				run()
			}
		}
	}()
	slog.Info("iris membership reconcile started", "interval", irisMembershipInterval.String())
}
