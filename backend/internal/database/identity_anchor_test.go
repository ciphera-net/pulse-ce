package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The anchor lookup is the one database read on the identity path, and its
// properties are load-bearing in ways a green "found it" test would not show:
// it must return NOTHING for a row older than the widest identity window (the
// bound is what keeps it a pruned index lookup rather than a scan of every
// partition), it must read `events` only (a quarantined pageview must not be
// able to anchor a clean-looking request), only on the request's site, and never
// from a row a conviction marked. An unmarked row of a held session stays an anchor
// (the anchor is exempt from Phase 3's held set: design §4A.12).
//
// MUTATION CHECK: drop the timestamp predicate and the "too old" case goes red.
// The ClickHouse arm is held to the same answers by TestIdentityAnchorGuardsAgreeOnBothEngines
// (internal/api).
func TestGetIdentityAnchorReadsRecentEventsOnly(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	for _, m := range []int{-2, -1, 0} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, m); err != nil {
			t.Fatalf("create partition %d: %v", m, err)
		}
	}
	ctx := context.Background()

	var insertID func(id string, ts time.Time, name string) string
	insert := func(ts time.Time, name string) string {
		t.Helper()
		return insertID(uuid.New().String(), ts, name)
	}
	insertID = func(id string, ts time.Time, name string) string {
		t.Helper()
		visitor := "v" + id[:31]
		_, err := c.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, browser, os, timestamp, excluded)
			VALUES ($1, $2, $3, $4, $5, '/', 'desktop', 'Chrome', 'macOS', $6, false)`,
			id, site.ID, "s"+id[:31], visitor, name, ts)
		if err != nil {
			t.Fatalf("seed event: %v", err)
		}
		t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
		return id
	}

	t.Run("a recent pageview is returned with the fields the guards need", func(t *testing.T) {
		id := insert(time.Now().Add(-2*time.Hour), "pageview")
		a, err := c.GetIdentityAnchor(ctx, site.ID, id)
		if err != nil {
			t.Fatalf("GetIdentityAnchor: %v", err)
		}
		if a == nil {
			t.Fatal("got nil, want the anchor")
		}
		if a.SiteID != site.ID || a.EventName != "pageview" || a.SessionID == "" || a.VisitorID == nil {
			t.Errorf("anchor fields wrong: %+v", a)
		}
		if a.Browser == nil || *a.Browser != "Chrome" || a.OS == nil || *a.OS != "macOS" {
			t.Errorf("device profile not carried: browser=%v os=%v", a.Browser, a.OS)
		}
	})

	t.Run("a row older than the widest identity window is not found", func(t *testing.T) {
		id := insert(time.Now().Add(-40*24*time.Hour), "pageview")
		a, err := c.GetIdentityAnchor(ctx, site.ID, id)
		if err != nil {
			t.Fatalf("GetIdentityAnchor: %v", err)
		}
		if a != nil {
			t.Fatalf("got %+v, want nil — nothing older than 32 days can be inherited, so nothing older may be read", a)
		}
	})

	// * A convicted pageview must not anchor anything: a session Cerberus decided was a
	// * bot would otherwise keep its identity alive through a request that looks clean.
	// * Same filter as every other events read; the visibility guard enforces it too.
	t.Run("a convicted pageview is not an anchor", func(t *testing.T) {
		id := insert(time.Now().Add(-time.Hour), "pageview")
		verdict := previousVerdict(t, c, site.ID)
		if _, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = $2 WHERE id = $1`, id, verdict); err != nil {
			t.Fatalf("convict: %v", err)
		}
		a, err := c.GetIdentityAnchor(ctx, site.ID, id)
		if err != nil {
			t.Fatalf("GetIdentityAnchor: %v", err)
		}
		if a != nil {
			t.Fatalf("got %+v, want nil — a convicted pageview must not be inheritable", a)
		}
	})

	t.Run("an unknown id is nil, not an error", func(t *testing.T) {
		a, err := c.GetIdentityAnchor(ctx, site.ID, uuid.New().String())
		if err != nil || a != nil {
			t.Fatalf("got (%+v, %v), want (nil, nil)", a, err)
		}
	})

	t.Run("another site's pageview is not found", func(t *testing.T) {
		id := insert(time.Now().Add(-time.Hour), "pageview")
		other := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
		a, err := c.GetIdentityAnchor(ctx, other.ID, id)
		if err != nil || a != nil {
			t.Fatalf("got (%+v, %v), want (nil, nil) — the read is on the request's site", a, err)
		}
	})

	// * The anchor is EXEMPT from Phase 3's held set (decision 11-10-2026, design §4A.12): a held
	// * session's marked row is refused, but a pageview that arrived after it is still an anchor —
	// * the request that inherits it joins the held session, which the holds rule hides whole.
	t.Run("an unmarked pageview of a held session is still an anchor; its marked one is not", func(t *testing.T) {
		marked := insert(time.Now().Add(-2*time.Hour), "pageview")
		later := uuid.New().String()
		insertID(later, time.Now().Add(-time.Hour), "pageview")
		session := "s" + marked[:31]
		if _, err := c.DB().Exec(`UPDATE events SET session_id = $2 WHERE id = $1`, later, session); err != nil {
			t.Fatalf("join the session: %v", err)
		}
		verdict := previousVerdict(t, c, site.ID)
		if a, err := c.GetIdentityAnchor(ctx, site.ID, later); err != nil || a == nil {
			t.Fatalf("before the conviction: got (%+v, %v), want the anchor", a, err)
		}
		if _, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = $2 WHERE id = $1`, marked, verdict); err != nil {
			t.Fatalf("convict: %v", err)
		}
		holdPreviousSession(t, c, site.ID, session, verdict, time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour))
		var held int
		if err := c.DB().QueryRow(`SELECT count(*) FROM cerberus_session_holds WHERE site_id = $1 AND session_id = $2`, site.ID, session).Scan(&held); err != nil || held != 1 {
			t.Fatalf("fixture: the session must be held (holds %d, %v)", held, err)
		}
		if a, err := c.GetIdentityAnchor(ctx, site.ID, later); err != nil || a == nil || a.SessionID != session {
			t.Fatalf("unmarked row of the held session: got (%+v, %v), want the anchor", a, err)
		}
		if a, err := c.GetIdentityAnchor(ctx, site.ID, marked); err != nil || a != nil {
			t.Fatalf("marked row: got (%+v, %v), want (nil, nil)", a, err)
		}
	})

	// * A v7 id carries its own instant: the read is that instant ± the mint slack, so a row far
	// * from it (a client idempotency key minted elsewhere in time) is not found, and one inside it is.
	t.Run("a v7 anchor is read around its own instant", func(t *testing.T) {
		near := database.NewEventID()
		insertID(near, time.Now().Add(time.Second), "pageview")
		if a, err := c.GetIdentityAnchor(ctx, site.ID, near); err != nil || a == nil {
			t.Fatalf("row 1 s after its id: got (%+v, %v), want the anchor", a, err)
		}
		far := database.NewEventID()
		insertID(far, time.Now().Add(-2*time.Hour), "pageview")
		if a, err := c.GetIdentityAnchor(ctx, site.ID, far); err != nil || a != nil {
			t.Fatalf("row 2 h from its id: got (%+v, %v), want (nil, nil)", a, err)
		}
	})

	t.Run("the kind is reported so the handler can refuse a non-pageview", func(t *testing.T) {
		id := insert(time.Now().Add(-time.Hour), "outbound_link")
		a, err := c.GetIdentityAnchor(ctx, site.ID, id)
		if err != nil || a == nil {
			t.Fatalf("got (%+v, %v)", a, err)
		}
		if a.EventName != "outbound_link" {
			t.Errorf("event_name = %q, want outbound_link", a.EventName)
		}
	})
}
