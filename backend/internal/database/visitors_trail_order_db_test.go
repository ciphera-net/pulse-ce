package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The visit trail's step order must be TOTAL, not merely `ORDER BY timestamp`.
//
// 🔴 Measured on production 11-09-2026: there are 81 (session, timestamp) pairs
// carrying two events at the same MICROSECOND, and every one is the same shape —
// a site's own `404` event and the pageview it fired on, stamped in one tick.
// `Timestamp: now` is assigned per request at ingest and Postgres stores
// microseconds, so two concurrent POSTs can genuinely collide.
//
// With no tie-break the two failures below are both real and both were observed:
// the same two rows came back `pageview, 404` from this query and `404, pageview`
// from a plain SELECT over them on the same afternoon — and whichever wins decides
// whether the trail nests the event under its page or prints an ORPHAN row above
// it, which reads as the page appearing twice.
//
// 🔴 THE SEED ORDER IS PART OF THE TEST. The `404` is inserted FIRST so the heap
// hands it back first, which is what makes the mutation below go red rather than
// pass by luck.
//
// MUTATION CHECK: put `ORDER BY timestamp ASC` back in ListVisitEvents and this
// goes red — the first step is the 404, not the pageview it fired on.
func TestVisitTrailStepOrderIsTotalAtAnExactTie(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })
	ctx := context.Background()

	// 🔴 A FRESHLY MIGRATED `events` HAS ZERO PARTITIONS. The migrations define
	// create_monthly_partition() and never call it — the caller is the server's
	// partition manager, which CI does not start. Both months, because -30h
	// crosses a month boundary on the 1st and 2nd.
	for _, m := range []int{0, -1} {
		if _, err := db.DB().Exec(`SELECT create_monthly_partition($1)`, m); err != nil {
			t.Fatalf("create_monthly_partition(%d): %v", m, err)
		}
	}

	base := time.Now().UTC().Add(-30 * time.Hour).Truncate(time.Hour)
	sess := "vt-order-session"
	vid := "vt-order-visitor-key-00000000"

	seed := func(at time.Time, name, path string) {
		t.Helper()
		_, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, 'desktop', $6)`,
			site.ID, sess, vid, name, path, at)
		if err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}

	// The tie, seeded WRONG-WAY-ROUND on purpose.
	seed(base, "404", "/pricing")
	seed(base, "pageview", "/pricing")
	// A later step, so the trail has somewhere to go and pagination has three rows.
	seed(base.Add(3*time.Second), "outbound_link", "/pricing")

	from, to := base.Add(-time.Hour), base.Add(3*time.Hour)

	events, total, err := db.ListVisitEvents(ctx, site.ID, vid, sess, 1, from, to, 50, 0)
	if err != nil {
		t.Fatalf("ListVisitEvents: %v", err)
	}
	if total != 3 || len(events) != 3 {
		t.Fatalf("expected 3 steps, got total=%d len=%d", total, len(events))
	}

	// 1. A pageview sorts FIRST at an equal instant — it is the row the others hang under.
	if events[0].EventName != "pageview" {
		names := []string{}
		for _, e := range events {
			names = append(names, e.EventName)
		}
		t.Fatalf("a pageview must sort first at an equal instant, got %v", names)
	}
	if events[1].EventName != "404" {
		t.Fatalf("the tied custom event must follow its pageview, got %q", events[1].EventName)
	}
	if !events[0].Timestamp.Equal(events[1].Timestamp) {
		t.Fatalf("the fixture must actually be an exact tie: %v vs %v", events[0].Timestamp, events[1].Timestamp)
	}

	// 2. The order must be STABLE across repeated executions. A non-total order is
	//    free to differ per execution, and a single call cannot show that.
	for i := 0; i < 5; i++ {
		again, _, err := db.ListVisitEvents(ctx, site.ID, vid, sess, 1, from, to, 50, 0)
		if err != nil {
			t.Fatalf("ListVisitEvents (repeat %d): %v", i, err)
		}
		for j := range again {
			if again[j].EventName != events[j].EventName {
				t.Fatalf("repeat %d: step %d was %q, now %q — the order is not total",
					i, j, events[j].EventName, again[j].EventName)
			}
		}
	}

	// 3. LIMIT/OFFSET must partition the trail exactly once. Over a non-total order
	//    Postgres may serve a tied row on two pages or on neither, which on a real
	//    242-step visit means a step silently disappears behind "Load more".
	seen := map[string]int{}
	for off := 0; off < 3; off++ {
		page, _, err := db.ListVisitEvents(ctx, site.ID, vid, sess, 1, from, to, 1, off)
		if err != nil {
			t.Fatalf("page at offset %d: %v", off, err)
		}
		if len(page) != 1 {
			t.Fatalf("offset %d: expected 1 step, got %d", off, len(page))
		}
		seen[page[0].EventName]++
	}
	for _, name := range []string{"pageview", "404", "outbound_link"} {
		if seen[name] != 1 {
			t.Fatalf("paging one step at a time must yield each step exactly once, got %v", seen)
		}
	}
}
