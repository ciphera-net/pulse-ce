package eventbuffer

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// recordingSink records what the flush hands over, and how many of those rows Postgres already
// holds at that moment (a row handed over before its commit would be invisible to this read).
type recordingSink struct {
	c         *database.Client
	mu        sync.Mutex
	submitted [][]string
	visible   []int
}

func (s *recordingSink) Submit(events []*database.Event) {
	ids := make([]string, len(events))
	for i, e := range events {
		ids[i] = e.ID
	}
	var n int
	_ = s.c.DB().QueryRow(`SELECT count(*) FROM events WHERE id = ANY($1)`, pq.Array(ids)).Scan(&n)
	s.mu.Lock()
	s.submitted = append(s.submitted, ids)
	s.visible = append(s.visible, n)
	s.mu.Unlock()
}

// TestFlush_HandsTheShadowOnlyCommittedRowsAfterTheCommit (Phase 4 step 2): the shadow receives the
// rows of a flush only after Postgres committed them, every one of them already readable, and exactly
// the committed ones: a flush Postgres refused hands over nothing — a row Postgres does not hold must
// never reach the shadow.
//
// Mutations: call Submit before tx.Commit, or hand over the whole batch whatever its outcome, and
// this fails.
func TestFlush_HandsTheShadowOnlyCommittedRowsAfterTheCommit(t *testing.T) {
	c := dbtesting.OpenDB(t)
	if _, err := c.DB().Exec(`SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create current-month partition: %v", err)
	}
	siteID := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c)).ID
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID) })

	sink := &recordingSink{c: c}
	eb := New(c, nil)
	eb.flushInterval = 20 * time.Millisecond
	eb.SetShadow(sink)
	eb.Start()
	good := testEvents(siteID, 5)
	for _, e := range good {
		eb.Enqueue(e)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := c.DB().QueryRow(`SELECT count(*) FROM events WHERE site_id = $1`, siteID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == len(good) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d events committed", n, len(good))
		}
		time.Sleep(20 * time.Millisecond)
	}
	// A batch Postgres refuses: utm_source is varchar(255), so one over-long value aborts the
	// transaction and nothing of the batch commits. Stop flushes it.
	bad := testEvents(siteID, 3)
	long := strings.Repeat("x", 300)
	bad[1].UTMSource = &long
	for _, e := range bad {
		eb.Enqueue(e)
	}
	eb.Stop()

	sink.mu.Lock()
	defer sink.mu.Unlock()
	handed := map[string]bool{}
	for i, ids := range sink.submitted {
		if sink.visible[i] != len(ids) {
			t.Fatalf("submission %d handed over %d rows of which Postgres held only %d: the shadow ran before the commit", i, len(ids), sink.visible[i])
		}
		for _, id := range ids {
			handed[id] = true
		}
	}
	// Exactly the committed rows were handed over, wherever the flush boundaries fell (a loaded host
	// can split the refused batch, so its other rows may commit on their own — that is correct).
	committed := map[string]bool{}
	rows, err := c.DB().Query(`SELECT id::text FROM events WHERE site_id = $1`, siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		committed[id] = true
	}
	if committed[bad[1].ID] {
		t.Fatal("Postgres stored the over-long row: the fixture no longer exercises a refused batch")
	}
	for _, e := range append(append([]*database.Event{}, good...), bad...) {
		if committed[e.ID] != handed[e.ID] {
			t.Fatalf("event %s: committed=%v, handed to the shadow=%v", e.ID, committed[e.ID], handed[e.ID])
		}
	}
}
