package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestEventSiteIDsCHHonoursTheWindow: the producers' ClickHouse site discovery (chdash
// EventSiteIDsCH, cut gate 9b and the page_daily aggregator) returns a site with a row in [from, to)
// — its first instant included, its end excluded — and no other; ever (zero window) returns every
// site with a row; a row whose only version is a tombstone counts for neither.
//
// MUTATION CHECKS: `timestamp <= {to}` (the row at the end is counted); the window ignored (the
// sites outside it are returned); `_deleted = 0` dropped (the tombstone-only site is returned).
func TestEventSiteIDsCHHonoursTheWindow(t *testing.T) {
	ch := chRawConn(t)
	cc := chClient(t)
	ctx := context.Background()
	from := time.Now().UTC().Truncate(time.Hour).Add(-48 * time.Hour)
	to := from.Add(24 * time.Hour)
	atFrom, before, atTo, tomb := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	ver := uint64(time.Now().UnixNano())
	row := func(site string, ts time.Time, deleted uint8) {
		t.Helper()
		ver++
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, device_type, timestamp, _version, _deleted)
			VALUES (?, ?, 's', 'pageview', '/', 'desktop', ?, ?, ?)`, uuid.NewString(), site, chMicros(ts), ver, deleted); err != nil {
			t.Fatal(err)
		}
	}
	row(atFrom, from, 0)
	row(before, from.Add(-time.Microsecond), 0)
	row(atTo, to, 0)
	row(tomb, from.Add(time.Hour), 1)
	t.Cleanup(func() {
		for _, s := range []string{atFrom, before, atTo, tomb} {
			_, _ = ch.ExecContext(context.Background(), `DELETE FROM pulse.events WHERE site_id = ?`, s)
		}
	})

	window, err := cc.EventSiteIDsCH(ctx, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if !window[atFrom] || window[before] || window[atTo] || window[tomb] {
		t.Fatalf("[from, to): at-from %v, before %v, at-to %v, tombstone-only %v; want only the row at from",
			window[atFrom], window[before], window[atTo], window[tomb])
	}
	ever, err := cc.EventSiteIDsCH(ctx, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !ever[atFrom] || !ever[before] || !ever[atTo] || ever[tomb] {
		t.Fatalf("ever: at-from %v, before %v, at-to %v, tombstone-only %v; want every site with a live row",
			ever[atFrom], ever[before], ever[atTo], ever[tomb])
	}
}
