package engagementbuffer

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// fakeDB is an Applier that records every batch and can fail or report ids as missing.
type fakeDB struct {
	mu       sync.Mutex
	failNext int             // fail this many calls before succeeding
	missing  map[string]bool // ids reported as missing
	written  map[string]database.EngagementUpdate
	calls    int
	sizes    []int
	onApply  func() // runs inside the call, before it returns
}

func newFakeDB() *fakeDB {
	return &fakeDB{missing: map[string]bool{}, written: map[string]database.EngagementUpdate{}}
}

func (f *fakeDB) ApplyEngagementBatch(_ context.Context, batch []database.EngagementUpdate) (int, int, []string, error) {
	f.mu.Lock()
	hook := f.onApply
	f.mu.Unlock()
	if hook != nil {
		hook() // runs while the batch is out of the buffer, as a concurrent beacon would
	}
	f.mu.Lock()
	f.calls++
	f.sizes = append(f.sizes, len(batch))
	if f.failNext > 0 {
		f.failNext--
		f.mu.Unlock()
		return 0, 0, nil, errors.New("database unavailable")
	}
	var missing []string
	applied := 0
	for _, u := range batch {
		if f.missing[u.EventID] {
			missing = append(missing, u.EventID)
			continue
		}
		// What GREATEST does to the row: merge into what is already written.
		if cur, ok := f.written[u.EventID]; ok {
			cur.Merge(u)
			f.written[u.EventID] = cur
		} else {
			f.written[u.EventID] = u
		}
		applied++
	}
	f.mu.Unlock()
	return applied, 0, missing, nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestBuffer(db Applier, cfg Config) (*Buffer, *clock) {
	b := New(db, cfg)
	c := &clock{t: time.Date(2026, 10, 7, 21, 0, 0, 0, time.UTC)}
	b.now = c.now
	return b, c
}

func f64(v float64) *float64 { return &v }
func iptr(v int) *int        { return &v }

const idA = "00000000-0000-4000-8000-00000000000a"
const idB = "00000000-0000-4000-8000-00000000000b"
const idC = "00000000-0000-4000-8000-00000000000c"

// Beacons for one event, in any order, merge into the maxima of each measure; a measure no beacon
// reported stays nil (never a zero).
func TestEnqueueMergesBeaconsForOneEvent(t *testing.T) {
	db := newFakeDB()
	b, _ := newTestBuffer(db, Config{})
	b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 30, VisibleDuration: f64(20), ScrollDepth: iptr(40)})
	b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 10, VisibleDuration: f64(25), EngagedDuration: f64(7)})
	b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 12, ScrollDepth: iptr(35)})
	if b.Len() != 1 {
		t.Fatalf("buffer holds %d events, want 1", b.Len())
	}
	if err := b.FlushNow(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	got := db.written[idA]
	if got.Duration != 30 || *got.VisibleDuration != 25 || *got.ScrollDepth != 40 || *got.EngagedDuration != 7 {
		t.Fatalf("merged update = dur %v vis %v scroll %v eng %v, want 30 25 40 7",
			got.Duration, *got.VisibleDuration, *got.ScrollDepth, *got.EngagedDuration)
	}
	if db.calls != 1 {
		t.Fatalf("writes = %d, want 1", db.calls)
	}

	b.Enqueue(database.EngagementUpdate{EventID: idB, Duration: 5})
	if err := b.FlushNow(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if w := db.written[idB]; w.VisibleDuration != nil || w.ScrollDepth != nil || w.EngagedDuration != nil {
		t.Fatalf("unreported measures must stay nil, got %+v", w)
	}
}

// A failed write keeps every update; the buffer backs off, then retries and loses nothing.
func TestFailedFlushKeepsUpdatesAndRetriesAfterBackoff(t *testing.T) {
	db := newFakeDB()
	db.failNext = 3
	b, clk := newTestBuffer(db, Config{FlushInterval: time.Second, MaxBackoff: 4 * time.Second})
	b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 10})
	b.Enqueue(database.EngagementUpdate{EventID: idB, Duration: 20})

	ctx := context.Background()
	if err := b.flushDue(ctx, false); err == nil {
		t.Fatal("first flush: want the database error")
	}
	if b.Len() != 2 {
		t.Fatalf("after a failed flush the buffer holds %d, want 2", b.Len())
	}
	// Within the backoff nothing is attempted.
	calls := db.calls
	_ = b.flushDue(ctx, false)
	if db.calls != calls {
		t.Fatalf("a flush inside the backoff wrote to the database")
	}
	// A beacon arriving during the outage merges with the held update.
	b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 15, ScrollDepth: iptr(60)})

	for i := 0; i < 10 && b.Len() > 0; i++ {
		clk.advance(5 * time.Second)
		_ = b.flushDue(ctx, false)
	}
	if b.Len() != 0 {
		t.Fatalf("buffer still holds %d after the database came back", b.Len())
	}
	if db.written[idA].Duration != 15 || *db.written[idA].ScrollDepth != 60 || db.written[idB].Duration != 20 {
		t.Fatalf("written = %+v, want A{15, scroll 60} B{20}", db.written)
	}
	// Backoff doubled and was capped: 1s, 2s, 4s.
	if b.backoff != 0 {
		t.Fatalf("backoff not reset after a successful flush: %v", b.backoff)
	}
}

// An event whose row does not exist yet is retried on its schedule and dropped as not_found only
// after the grace; one that appears inside the grace is written.
func TestMissingEventRetriedUntilGrace(t *testing.T) {
	db := newFakeDB()
	db.missing[idA] = true
	db.missing[idB] = true
	b, clk := newTestBuffer(db, Config{MissingGrace: 30 * time.Second, MissingRetryEvery: 5 * time.Second})
	ctx := context.Background()
	b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 10})
	b.Enqueue(database.EngagementUpdate{EventID: idB, Duration: 11})
	_ = b.flushDue(ctx, false)
	if b.Len() != 2 {
		t.Fatalf("missing events must be kept for retry, buffer holds %d", b.Len())
	}
	calls := db.calls
	clk.advance(2 * time.Second)
	_ = b.flushDue(ctx, false)
	if db.calls != calls {
		t.Fatal("a missing event was retried before MissingRetryEvery")
	}
	// B's row appears (the ingest buffer flushed it).
	db.mu.Lock()
	delete(db.missing, idB)
	db.mu.Unlock()
	clk.advance(4 * time.Second)
	_ = b.flushDue(ctx, false)
	if _, ok := db.written[idB]; !ok {
		t.Fatal("B was not written once its row appeared")
	}
	for i := 0; i < 10; i++ {
		clk.advance(5 * time.Second)
		_ = b.flushDue(ctx, false)
	}
	if b.Len() != 0 {
		t.Fatalf("A (never stored) still held after the grace: %d", b.Len())
	}
	if _, ok := db.written[idA]; ok {
		t.Fatal("A was written although it never existed")
	}
}

// At MaxEntries a NEW event is refused (and the handler answers 503); a beacon for an event
// already held still merges.
func TestFullBufferRefusesNewEventsButMergesHeldOnes(t *testing.T) {
	b, _ := newTestBuffer(newFakeDB(), Config{MaxEntries: 2})
	if !b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 1}) || !b.Enqueue(database.EngagementUpdate{EventID: idB, Duration: 1}) {
		t.Fatal("enqueue below the bound refused")
	}
	if b.Enqueue(database.EngagementUpdate{EventID: idC, Duration: 1}) {
		t.Fatal("a third event was accepted at MaxEntries=2")
	}
	if !b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 9}) {
		t.Fatal("a beacon for a held event was refused")
	}
}

// Updates are written in BatchSize statements, sorted by id.
func TestFlushWritesInBatches(t *testing.T) {
	db := newFakeDB()
	b, _ := newTestBuffer(db, Config{BatchSize: 2})
	for _, id := range []string{idC, idA, idB} {
		b.Enqueue(database.EngagementUpdate{EventID: id, Duration: 1})
	}
	if err := b.FlushNow(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if len(db.sizes) != 2 || db.sizes[0] != 2 || db.sizes[1] != 1 {
		t.Fatalf("batch sizes = %v, want [2 1]", db.sizes)
	}
}

// A beacon that arrives while its event's update is being written (and fails) merges with the
// update put back for retry: one entry, both values.
func TestBeaconDuringFailedFlushMergesWithRetry(t *testing.T) {
	db := newFakeDB()
	db.failNext = 1
	b, clk := newTestBuffer(db, Config{})
	db.onApply = func() { b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 50, ScrollDepth: iptr(80)}) }
	b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 20, VisibleDuration: f64(12)})
	if err := b.flushDue(context.Background(), false); err == nil { // the hook enqueues mid-flush, then it fails
		t.Fatal("want the database error")
	}
	db.onApply = nil
	if b.Len() != 1 {
		t.Fatalf("buffer holds %d entries for one event", b.Len())
	}
	clk.advance(10 * time.Second)
	if err := b.flushDue(context.Background(), false); err != nil {
		t.Fatalf("retry flush: %v", err)
	}
	w := db.written[idA]
	if w.Duration != 50 || *w.VisibleDuration != 12 || *w.ScrollDepth != 80 {
		t.Fatalf("written = %+v, want duration 50, visible 12, scroll 80", w)
	}
}

// Stop makes a final flush of everything held, schedules and backoff ignored.
func TestStopFlushesEverything(t *testing.T) {
	db := newFakeDB()
	b, _ := newTestBuffer(db, Config{FlushInterval: time.Hour})
	b.Start()
	b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 3})
	b.Enqueue(database.EngagementUpdate{EventID: idB, Duration: 4})
	b.Stop()
	if len(db.written) != 2 {
		t.Fatalf("Stop wrote %d of 2", len(db.written))
	}
}

// After an outage the pageview may still be queued in the ingest buffer: a beacon held through
// the outage must get the full missing grace from the first write that found its row absent,
// not be dropped at once because its first beacon is older than the grace.
//
// Mutation: count the grace from firstSeen and this fails.
func TestMissingGraceStartsAfterTheOutage(t *testing.T) {
	db := newFakeDB()
	db.failNext = 1_000_000
	b, clk := newTestBuffer(db, Config{MissingGrace: 30 * time.Second, MissingRetryEvery: 5 * time.Second, MaxBackoff: 5 * time.Second})
	ctx := context.Background()
	b.Enqueue(database.EngagementUpdate{EventID: idA, Duration: 10})
	for i := 0; i < 60; i++ { // a five-minute outage
		_ = b.flushDue(ctx, false)
		clk.advance(5 * time.Second)
	}
	db.mu.Lock()
	db.failNext = 0
	db.missing[idA] = true // the database is back, the pageview row is not written yet
	db.mu.Unlock()
	_ = b.flushDue(ctx, false)
	if b.Len() != 1 {
		t.Fatal("the beacon was dropped as soon as the database came back")
	}
	clk.advance(10 * time.Second)
	db.mu.Lock()
	delete(db.missing, idA) // the ingest buffer drained
	db.mu.Unlock()
	_ = b.flushDue(ctx, false)
	if _, ok := db.written[idA]; !ok || b.Len() != 0 {
		t.Fatalf("beacon not written once its row appeared (held %d)", b.Len())
	}
}
