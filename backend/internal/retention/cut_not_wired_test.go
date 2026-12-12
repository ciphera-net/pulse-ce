package retention

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/eventstore"
)

// requireStoreWithoutOne is the boot-order window: ClickHouse declared the system of record, no event
// store installed yet.
func requireStoreWithoutOne(t *testing.T) {
	t.Helper()
	eventstore.SetTarget(nil)
	eventstore.Require(true)
	t.Cleanup(func() { eventstore.Require(false) })
}

// TestRetentionPurgeRefusesWhenTheStoreIsNotInstalled: before the boot-order fix the purger's first
// pass (it runs at once on start) could precede SetTarget and delete from Postgres `events` instead.
// Now the site's purge fails this pass and is retried — and no database is touched (a nil db would
// panic on the Postgres delete).
func TestRetentionPurgeRefusesWhenTheStoreIsNotInstalled(t *testing.T) {
	requireStoreWithoutOne(t)
	p := &Purger{}
	if _, err := p.purgeSiteEvents(context.Background(), purgeJob{siteID: "site", cutoff: time.Now()}); !errors.Is(err, eventstore.ErrNotInstalled) {
		t.Fatalf("purgeSiteEvents = %v; want eventstore.ErrNotInstalled", err)
	}
}

// TestEventDeletionWorkerRefusesWhenTheStoreIsNotInstalled: a pass with no store used to answer
// "Postgres is the system of record, nothing to do", silently skipping the cut's deletions.
func TestEventDeletionWorkerRefusesWhenTheStoreIsNotInstalled(t *testing.T) {
	requireStoreWithoutOne(t)
	w := &EventDeletionWorker{}
	if _, err := w.RunOnce(context.Background()); !errors.Is(err, eventstore.ErrNotInstalled) {
		t.Fatalf("RunOnce = %v; want eventstore.ErrNotInstalled", err)
	}
	if _, err := w.SweepOrphans(context.Background()); !errors.Is(err, eventstore.ErrNotInstalled) {
		t.Fatalf("SweepOrphans = %v; want eventstore.ErrNotInstalled", err)
	}
}
