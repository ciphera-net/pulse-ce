package dataimport

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
)

// Hooks for the external test package (dataimport_test). Its tests need dataimporttest, which
// imports this package, so they cannot live inside it.

func (w *Worker) RunImportForTest(ctx context.Context, deadline time.Time, imp *database.DataImport) {
	w.runImport(ctx, deadline, imp)
}

func (w *Worker) SweepExpiredForTest(ctx context.Context) { w.sweepExpired(ctx) }

func (w *Worker) StepDueForTest(ctx context.Context) { w.stepDue(ctx, time.Now().Add(time.Minute)) }

func (w *Worker) TickForTest(ctx context.Context) { w.tick(ctx) }

func (w *Worker) SetLockTTLForTest(d time.Duration) { w.lockTTL = d }

const LockNameForTest = lockName

func (w *Worker) SweepAbandonedUploadsForTest(ctx context.Context) { w.sweepAbandonedUploads(ctx) }

// NewNotifierForTest makes a Notifier whose produce is `produce` and whose clock is `now`.
func NewNotifierForTest(db *database.Client, flags features.Flags, frontendURL string, produce ProduceFunc, now func() time.Time) *Notifier {
	n := NewNotifier(db, flags, frontendURL)
	n.produce = produce
	if now != nil {
		n.now = now
	}
	return n
}
