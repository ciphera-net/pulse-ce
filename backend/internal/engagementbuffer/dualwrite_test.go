package engagementbuffer

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// touchDB is fakeDB that also reports the rows each committed batch updated (one row per id,
// timestamped by the id's last character), as *database.Client does.
type touchDB struct {
	*fakeDB
	// sinkCalls snapshots how many touches the sink had received when each Postgres write ran, so
	// a test can prove the sink is handed rows only AFTER the write that produced them.
	sink         *recordingSink
	sinkSeen     []int
	touchedCalls int
	touchedBy    map[string]time.Time
}

func (d *touchDB) ApplyEngagementBatchTouched(ctx context.Context, batch []database.EngagementUpdate) (int, int, []string, []database.EngagementTouch, error) {
	d.touchedCalls++
	if d.sink != nil {
		d.sinkSeen = append(d.sinkSeen, d.sink.count())
	}
	applied, quarantined, missing, err := d.fakeDB.ApplyEngagementBatch(ctx, batch)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	gone := map[string]bool{}
	for _, id := range missing {
		gone[id] = true
	}
	var touched []database.EngagementTouch
	for _, u := range batch {
		if gone[u.EventID] {
			continue
		}
		touched = append(touched, database.EngagementTouch{EventID: u.EventID, SiteID: "site", Timestamp: d.touchedBy[u.EventID], Update: u})
	}
	return applied, quarantined, missing, touched, nil
}

type recordingSink struct {
	mu   sync.Mutex
	got  []database.EngagementTouch
	sets int
}

func (s *recordingSink) SubmitEngagement(t []database.EngagementTouch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, t...)
	s.sets++
}

func (s *recordingSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.got)
}

// The dual write: Postgres first and unchanged, then the sink gets exactly the rows that write
// touched, with the merged update each received. A failed write hands the sink nothing; the retry
// that succeeds hands it the rows once. A missing event hands it nothing.
//
// Mutation "the dual write drops the Postgres UPDATE" (flush calls the sink without the database
// write): written stays empty and this fails.
func TestDualWriteHandsTheSinkWhatPostgresCommittedAfterIt(t *testing.T) {
	db := &touchDB{fakeDB: newFakeDB(), touchedBy: map[string]time.Time{
		idA: time.Date(2026, 10, 4, 1, 0, 0, 1, time.UTC), idB: time.Date(2026, 10, 4, 2, 0, 0, 2, time.UTC)}}
	sink := &recordingSink{}
	db.sink = sink
	b, _ := newTestBuffer(db, Config{})
	if err := b.SetSink(sink); err != nil {
		t.Fatal(err)
	}
	db.missing[idC] = true
	b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 5, ScrollDepth: iptr(10)})
	b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 3, VisibleDuration: f64(2)}) // merged in memory
	b.Enqueue(database.EngagementUpdate{EventID: idB, Duration: 9})
	b.Enqueue(database.EngagementUpdate{EventID: idC, Duration: 1})

	db.failNext = 1
	if err := b.FlushNow(context.Background()); err == nil {
		t.Fatal("the failing write did not fail the flush")
	}
	if sink.count() != 0 {
		t.Fatalf("a failed Postgres write handed the sink %d rows", sink.count())
	}
	if err := b.FlushNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(db.written) != 2 {
		t.Fatalf("Postgres holds %d events, want 2: the dual write must keep the UPDATE", len(db.written))
	}
	if sink.count() != 2 {
		t.Fatalf("sink got %d rows, want 2 (idC is missing in Postgres)", sink.count())
	}
	for _, seen := range db.sinkSeen {
		if seen != 0 {
			t.Fatalf("the sink already had %d rows when a Postgres write ran", seen)
		}
	}
	byID := map[string]database.EngagementTouch{}
	for _, g := range sink.got {
		byID[g.EventID] = g
	}
	a := byID[idA]
	if a.Update.Duration != 5 || a.Update.ScrollDepth == nil || *a.Update.ScrollDepth != 10 ||
		a.Update.VisibleDuration == nil || *a.Update.VisibleDuration != 2 || a.Update.EngagedDuration != nil {
		t.Fatalf("idA reached the sink as %+v, want the merged update (5, scroll 10, visible 2, engaged NULL)", a.Update)
	}
	if !a.Timestamp.Equal(db.touchedBy[idA]) || byID[idB].Update.Duration != 9 {
		t.Fatalf("the sink did not get the touched rows' own keys: %+v", sink.got)
	}
}

// No sink: the flush never asks for touched rows (the off path is the old call, unchanged).
func TestNoSinkKeepsThePlainWrite(t *testing.T) {
	db := &touchDB{fakeDB: newFakeDB(), touchedBy: map[string]time.Time{}}
	b, _ := newTestBuffer(db, Config{})
	b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 5})
	if err := b.FlushNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	if db.touchedCalls != 0 || len(db.written) != 1 {
		t.Fatalf("touched variant called %d times; written %d", db.touchedCalls, len(db.written))
	}
}

func TestSetSinkNeedsAnApplierThatReportsTouchedRows(t *testing.T) {
	b, _ := newTestBuffer(newFakeDB(), Config{})
	if err := b.SetSink(&recordingSink{}); err == nil {
		t.Fatal("SetSink accepted an Applier that cannot report the rows it updated")
	}
}
