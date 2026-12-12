package eventbuffer

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// Regression test for the shutdown data-loss bug: Stop() used to cancel the
// buffer's context BEFORE the worker's final flush, so any batch still queued
// at shutdown failed BeginTx with "context canceled" — dropping up to a full
// batch of real events and firing a CRITICAL DBConnectionFailed alert on
// every deploy that caught events in flight. Stop() must persist everything
// that Enqueue accepted.
func TestStop_FlushesQueuedEvents(t *testing.T) {
	c := dbtesting.OpenDB(t)

	// The events table is partitioned by month; in production the partition
	// manager creates the current partition at boot, which doesn't run here.
	// months_ahead = 0 → current month (idempotent, IF NOT EXISTS inside).
	if _, err := c.DB().Exec(`SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create current-month partition: %v", err)
	}

	// events.site_id is FK-constrained to sites — seed a real org + site.
	orgID := dbtesting.SeedOrg(t, c)
	siteID := dbtesting.SeedSite(t, c, orgID).ID
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID)
	})

	eb := New(c, nil)
	eb.Start()

	// One full mid-run batch plus a final partial batch, so both the
	// batch-size flush path and the shutdown drain path are exercised.
	const n = defaultBatchSize + 50
	now := time.Now().UTC()
	for i := 0; i < n; i++ {
		event := &database.Event{
			ID:         uuid.New().String(),
			SiteID:     siteID,
			SessionID:  uuid.New().String(),
			EventName:  "pageview",
			Path:       "/",
			DeviceType: "desktop",
			Timestamp:  now,
			CreatedAt:  now,
		}
		if !eb.Enqueue(event) {
			t.Fatalf("Enqueue rejected event %d (buffer full)", i)
		}
	}

	// Stop immediately after enqueueing: the worker must drain the channel
	// and flush the final partial batch even though shutdown has begun.
	eb.Stop()

	var got int
	err := c.DB().QueryRow(`SELECT COUNT(*) FROM events WHERE site_id = $1`, siteID).Scan(&got)
	if err != nil {
		t.Fatalf("count persisted events: %v", err)
	}
	if got != n {
		t.Fatalf("events persisted after Stop(): got %d, want %d (shutdown flush lost events)", got, n)
	}

	_, _, dropped := eb.Stats()
	if dropped != 0 {
		t.Fatalf("dropped counter after clean shutdown: got %d, want 0", dropped)
	}
}
