package eventbuffer

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestFlush_PersistsDetectionColumns guards against a column being silently dropped from the
// event-buffer INSERT.
//
// This is not hypothetical. `raw_referrer` was absent from that column list, so it was NULL on
// effectively every event ever ingested — the async buffer is the production write path, while
// the sync database.CreateEvent path (which did include it) is barely used. The delayed
// evaluator reads raw_referrer to decide whether a session was direct, known-good or unknown,
// so with it always NULL the evaluator fell back to the DISPLAY label and the entire
// corroboration gate never fired once in production.
//
// A missing column produces no error and no log line — the INSERT simply succeeds without it —
// so only an assertion on the stored row can catch it.
func TestFlush_PersistsDetectionColumns(t *testing.T) {
	c := dbtesting.OpenDB(t)

	if _, err := c.DB().Exec(`SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create current-month partition: %v", err)
	}
	orgID := dbtesting.SeedOrg(t, c)
	siteID := dbtesting.SeedSite(t, c, orgID).ID
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID) })

	eb := New(c, nil)
	eb.Start()

	now := time.Now().UTC()
	rawRef := "https://news.ycombinator.com/item?id=1"
	dc := true
	id := uuid.New().String()
	if !eb.Enqueue(&database.Event{
		ID:           id,
		SiteID:       siteID,
		SessionID:    uuid.New().String(),
		EventName:    "pageview",
		Path:         "/",
		DeviceType:   "desktop",
		Timestamp:    now,
		CreatedAt:    now,
		RawReferrer:  &rawRef,
		IsDatacenter: &dc,
	}) {
		t.Fatal("Enqueue rejected the event (buffer full)")
	}
	eb.Stop()

	var gotRaw *string
	var gotDC *bool
	if err := c.DB().QueryRow(
		`SELECT raw_referrer, is_datacenter FROM events WHERE id = $1`, id,
	).Scan(&gotRaw, &gotDC); err != nil {
		t.Fatalf("read back flushed event: %v", err)
	}

	if gotRaw == nil || *gotRaw != rawRef {
		t.Fatalf("raw_referrer not persisted by the buffer INSERT: got %v, want %q — the delayed evaluator classifies on this column", gotRaw, rawRef)
	}
	if gotDC == nil || *gotDC != dc {
		t.Fatalf("is_datacenter not persisted: got %v, want %v", gotDC, dc)
	}
}
