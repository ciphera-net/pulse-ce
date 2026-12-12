package eventbuffer

import (
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestFlush_StoresInvalidUTF8AsReplacementAndKeepsTheBatch is the 02-10-2026 11:36:40 UTC loss
// (PULSE-212): one event whose path held invalid UTF-8 failed its insert, aborted the flush's
// transaction, and took the other five events of its batch with it. The bytes are what url.Parse
// makes of a URL whose percent-encoding was cut mid-character, as ingest does. Every event of the
// flush must now be stored, the bad path with U+FFFD in place of the broken bytes.
func TestFlush_StoresInvalidUTF8AsReplacementAndKeepsTheBatch(t *testing.T) {
	c := dbtesting.OpenDB(t)
	if _, err := c.DB().Exec(`SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create current-month partition: %v", err)
	}
	siteID := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c)).ID
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID) })

	u, err := url.Parse("https://example.com/%E5%87")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if u.Path != "/\xe5\x87" {
		t.Fatalf("url.Parse no longer yields the raw bytes (%q): the test no longer reproduces the incident", u.Path)
	}
	referrer := "https://ref.example/" + string([]byte{0xe5, 0x87})

	eb := New(c, nil)
	eb.Start()
	now := time.Now().UTC()
	badID := uuid.New().String()
	for i := 0; i < 6; i++ {
		e := &database.Event{
			ID: uuid.New().String(), SiteID: siteID, SessionID: uuid.New().String(),
			EventName: "pageview", Path: "/fine", DeviceType: "desktop", Timestamp: now, CreatedAt: now,
		}
		if i == 2 {
			e.ID, e.Path, e.Referrer = badID, u.Path, &referrer
		}
		if !eb.Enqueue(e) {
			t.Fatalf("Enqueue rejected event %d", i)
		}
	}
	eb.Stop()

	var n int
	if err := c.DB().QueryRow(`SELECT COUNT(*) FROM events WHERE site_id = $1`, siteID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 6 {
		t.Fatalf("stored %d of 6 events; one invalid path must not drop its batch", n)
	}
	var path, ref string
	if err := c.DB().QueryRow(`SELECT path, referrer FROM events WHERE id = $1`, badID).Scan(&path, &ref); err != nil {
		t.Fatalf("read the bad event: %v", err)
	}
	if path != "/�" || ref != "https://ref.example/�" {
		t.Errorf("stored path %q, referrer %q; want the broken bytes replaced by U+FFFD", path, ref)
	}
}
