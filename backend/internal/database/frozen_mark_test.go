package database_test

// Phase 4 §4A.15: on ClickHouse the session hold is the only conviction record. After the ingest cut
// no conviction marks a row and no release clears one, so a mark a row carried from before the cut is
// FROZEN: it may name a verdict long released. A dashboard read that still read the mark would keep a
// released session hidden. This test pins that none does.

import (
	"context"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/cdc/precut"
)

// TestClickHouseConvictionReadsIgnoreAFrozenMark runs the dashboards' visibility against one site
// holding three sessions: one with a FROZEN mark and no hold (released after the cut), one held with no
// mark (convicted after the cut), and one with neither. Only the held session is hidden.
func TestClickHouseConvictionReadsIgnoreAFrozenMark(t *testing.T) {
	ch := chRawConn(t)
	cc := chClient(t)
	ctx := context.Background()
	site := uuid.NewString()
	t.Cleanup(func() {
		for _, table := range []string{"pulse.events", "pulse.conviction_holds"} {
			_, _ = ch.ExecContext(ctx, `ALTER TABLE `+table+` DELETE WHERE site_id = {s:UUID} SETTINGS mutations_sync = 2`, chdriver.Named("s", site))
		}
	})
	at := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Microsecond)
	released, held := uuid.NewString(), uuid.NewString()
	for i, row := range []struct {
		session string
		verdict any
	}{{"frozen", released}, {"held", nil}, {"plain", nil}} {
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events
			(id, site_id, session_id, event_name, path, device_type, timestamp, created_at, excluded, cerberus_verdict_id, _version, _deleted)
			VALUES (?, ?, ?, 'pageview', '/', 'desktop', ?, ?, false, ?, 1, 0)`,
			uuid.NewString(), site, row.session, at.Add(time.Duration(i)*time.Minute), at, row.verdict); err != nil {
			t.Fatalf("seed %s: %v", row.session, err)
		}
	}
	if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.conviction_holds
		(site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted) VALUES (?, 'held', ?, ?, ?, ?, 1, 0)`,
		site, held, at, at.Add(time.Hour), at); err != nil {
		t.Fatalf("seed the hold: %v", err)
	}
	if err := precut.StampAhead(ctx, ch, 0); err != nil {
		t.Fatalf("seed the watermark: %v", err)
	}

	// The dashboards' visibility: the frozen and the plain session count, the held one does not.
	n, err := cc.VisiblePageviewsCH(ctx, site, at.Add(-time.Hour), at.Add(time.Hour), 5*time.Second)
	if err != nil {
		t.Fatalf("VisiblePageviewsCH: %v", err)
	}
	if n != 2 {
		t.Errorf("visible pageviews = %d, want 2: a frozen mark hides nothing, the hold hides its session", n)
	}
}
