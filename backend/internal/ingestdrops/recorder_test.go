package ingestdrops

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// * fakeFlusher records every batch it is handed and can be made to fail, so the
// * retry path is driven deterministically rather than by breaking a database.
type fakeFlusher struct {
	mu      sync.Mutex
	batches [][]database.IngestDropBucket
	failFor int // fail this many calls, then succeed
}

func (f *fakeFlusher) FlushIngestDrops(_ context.Context, b []database.IngestDropBucket) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]database.IngestDropBucket, len(b))
	copy(cp, b)
	f.batches = append(f.batches, cp)
	if f.failFor > 0 {
		f.failFor--
		return 0, errors.New("boom")
	}
	return len(b), nil
}

func (f *fakeFlusher) totals() map[string]int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int64{}
	for _, batch := range f.batches {
		for _, b := range batch {
			out[b.SiteID+"|"+b.Reason] += b.Drops
		}
	}
	return out
}

func (f *fakeFlusher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.batches)
}

const siteA = "11111111-1111-1111-1111-111111111111"
const siteB = "22222222-2222-2222-2222-222222222222"

// hostA is the address every test here counts under, unless it is about the address itself.
const hostA = "a.example"

func TestRecord_AggregatesBySiteAndReason(t *testing.T) {
	f := &fakeFlusher{}
	r := New(f, time.Hour)

	for i := 0; i < 5; i++ {
		r.Record(siteA, hostA, ReasonQuarantined)
	}
	r.Record(siteA, hostA, ReasonTestTraffic)
	r.Record(siteB, hostA, ReasonQuarantined)

	if got := r.PendingKeys(); got != 3 {
		t.Fatalf("pending keys: want 3 (2 reasons on A + 1 on B), got %d", got)
	}

	r.Flush(context.Background())

	got := f.totals()
	want := map[string]int64{
		siteA + "|quarantined":  5,
		siteA + "|test_traffic": 1,
		siteB + "|quarantined":  1,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: want %d, got %d", k, v, got[k])
		}
	}
	if r.PendingKeys() != 0 {
		t.Errorf("pending should be empty after a successful flush, got %d", r.PendingKeys())
	}
}

// 🔴 THE PROPERTY THIS WHOLE DESIGN TURNS ON.
//
// FlushIngestDrops ADDS to the stored count, so replaying a batch double-counts.
// The recorder replays on failure. That is only safe because the flush is one
// transaction — nothing is applied when it fails. This test pins the recorder
// half: after a failure the counts are back in `pending` EXACTLY once, and the
// next successful flush carries the original total rather than a multiple of it.
//
// A recorder that dropped the counts on failure also passes the "no double
// count" half, which is why the test asserts the total is exactly right in BOTH
// directions — not merely "not too big".
func TestFlush_FailureRetainsCountsExactlyOnce(t *testing.T) {
	f := &fakeFlusher{failFor: 2}
	r := New(f, time.Hour)

	for i := 0; i < 7; i++ {
		r.Record(siteA, hostA, ReasonSiteRateLimit)
	}

	r.Flush(context.Background()) // fails
	if r.PendingKeys() != 1 {
		t.Fatalf("counts must be retained after a failed flush; pending=%d", r.PendingKeys())
	}
	r.Flush(context.Background()) // fails again
	if r.PendingKeys() != 1 {
		t.Fatalf("counts must survive repeated failures; pending=%d", r.PendingKeys())
	}
	r.Flush(context.Background()) // succeeds

	if r.PendingKeys() != 0 {
		t.Errorf("pending should be empty after success, got %d", r.PendingKeys())
	}
	if n := f.callCount(); n != 3 {
		t.Fatalf("want 3 flush attempts, got %d", n)
	}

	// The SUCCESSFUL batch must carry exactly 7 — not 21 (replayed thrice) and
	// not 0 (discarded on failure).
	last := f.batches[len(f.batches)-1]
	if len(last) != 1 {
		t.Fatalf("want 1 bucket in the successful batch, got %d", len(last))
	}
	if last[0].Drops != 7 {
		t.Errorf("successful flush must carry exactly the original count: want 7, got %d", last[0].Drops)
	}
}

// * blockingFlusher parks inside FlushIngestDrops until released, so a Record can
// * genuinely race an in-flight flush. A sequential Record/Flush/Record/Flush
// * cannot distinguish "detach the map before I/O" from "clear it afterwards" —
// * both pass — so this test is written around a real overlap.
type blockingFlusher struct {
	entered  chan struct{}
	release  chan struct{}
	mu       sync.Mutex
	received []database.IngestDropBucket
}

func (b *blockingFlusher) FlushIngestDrops(_ context.Context, batch []database.IngestDropBucket) (int, error) {
	b.entered <- struct{}{}
	<-b.release
	b.mu.Lock()
	b.received = append(b.received, batch...)
	b.mu.Unlock()
	return len(batch), nil
}

// * A count recorded WHILE a flush is in flight must survive it. Flush detaches
// * the map BEFORE doing I/O, so the racing Record lands in the fresh map. An
// * implementation that cleared `pending` after the call returned would silently
// * lose every drop that happened during the round trip — and the round trip is
// * exactly when a busy site is dropping events.
func TestFlush_RecordDuringInFlightFlushIsNotLost(t *testing.T) {
	bf := &blockingFlusher{entered: make(chan struct{}), release: make(chan struct{})}
	r := New(bf, time.Hour)

	r.Record(siteA, hostA, ReasonSessionDedup) // will be in the first batch
	go r.Flush(context.Background())

	<-bf.entered                               // flush is parked, holding batch #1
	r.Record(siteA, hostA, ReasonSessionDedup) // races it
	close(bf.release)

	// Wait for the first flush to finish, then flush again.
	deadline := time.After(2 * time.Second)
	for {
		bf.mu.Lock()
		done := len(bf.received) > 0
		bf.mu.Unlock()
		if done {
			break
		}
		select {
		case <-deadline:
			t.Fatal("first flush never completed")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	if got := r.PendingKeys(); got != 1 {
		t.Fatalf("the racing Record must still be pending after the first flush, got %d", got)
	}

	bf2 := &fakeFlusher{}
	r.db = bf2
	r.Flush(context.Background())

	bf.mu.Lock()
	first := bf.received[0].Drops
	bf.mu.Unlock()
	second := bf2.totals()[siteA+"|session_dedup"]

	if first+second != 2 {
		t.Errorf("both records must reach the database exactly once: first=%d second=%d", first, second)
	}
}

func TestRecord_NilRecorderAndNilDBAreSafe(t *testing.T) {
	var nilRecorder *Recorder
	nilRecorder.Record(siteA, hostA, ReasonQuarantined) // must not panic
	nilRecorder.Flush(context.Background())
	if nilRecorder.PendingKeys() != 0 {
		t.Error("nil recorder should report no pending keys")
	}

	// A recorder with no database still accepts calls: this is the shape a build
	// without the feature wired takes, and it must behave like the pre-D5 handler.
	off := New(nil, time.Hour)
	off.Record(siteA, hostA, ReasonQuarantined)
	if off.PendingKeys() != 0 {
		t.Error("a db-less recorder must not accumulate")
	}
}

func TestRecord_EmptySiteIDIsIgnored(t *testing.T) {
	f := &fakeFlusher{}
	r := New(f, time.Hour)
	r.Record("", hostA, ReasonQuarantined)
	if r.PendingKeys() != 0 {
		t.Error("an empty site id must not create a bucket; it would violate the FK")
	}
}

// * The ceiling exists so a long database outage cannot grow the map without
// * bound. Reaching it must be VISIBLE — the instrument that exists to stop
// * silent drops must not itself drop silently.
func TestRecord_OverflowIsBoundedAndReported(t *testing.T) {
	f := &fakeFlusher{}
	r := New(f, time.Hour)

	// Distinct site ids produce distinct keys; go past the ceiling.
	for i := 0; i < maxPendingKeys+50; i++ {
		r.Record(uuidLike(i), hostA, ReasonQuarantined)
	}
	if got := r.PendingKeys(); got != maxPendingKeys {
		t.Fatalf("pending keys must be capped at %d, got %d", maxPendingKeys, got)
	}

	r.mu.Lock()
	over := r.overflowed
	r.mu.Unlock()
	if !over {
		t.Error("overflow must be flagged so the flush can report it")
	}

	r.Flush(context.Background())
	r.mu.Lock()
	over = r.overflowed
	r.mu.Unlock()
	if over {
		t.Error("the overflow flag must reset after being reported, so it is reported once per flush")
	}
}

// * Existing keys must still increment once the ceiling is reached — the cap is
// * on distinct BUCKETS, not on counting. A cap that also froze existing buckets
// * would under-report the busiest sites first, which is exactly backwards.
func TestRecord_OverflowStillCountsKnownKeys(t *testing.T) {
	f := &fakeFlusher{}
	r := New(f, time.Hour)
	for i := 0; i < maxPendingKeys; i++ {
		r.Record(uuidLike(i), hostA, ReasonQuarantined)
	}
	r.Record(uuidLike(0), hostA, ReasonQuarantined) // known key, at the ceiling
	r.Flush(context.Background())

	if got := f.totals()[uuidLike(0)+"|quarantined"]; got != 2 {
		t.Errorf("a known key must keep counting at the ceiling: want 2, got %d", got)
	}
}

func TestStart_DrainsOnShutdown(t *testing.T) {
	f := &fakeFlusher{}
	r := New(f, time.Hour) // interval long enough that only the drain can fire

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Start(ctx); close(done) }()

	// Give Start a moment to enter its select, then record and shut down.
	time.Sleep(20 * time.Millisecond)
	r.Record(siteA, hostA, ReasonPageRuleExclude)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after cancellation")
	}

	if got := f.totals()[siteA+"|page_rule_exclude"]; got != 1 {
		t.Errorf("a clean shutdown must drain pending counts: want 1, got %d", got)
	}
}

// * The bucket is the UTC hour, truncated — never a local day. Two records in the
// * same hour share a bucket; the truncation is what makes the read path able to
// * resolve any timezone offset, including the 30- and 45-minute ones.
func TestRecord_BucketsAreTruncatedUTCHours(t *testing.T) {
	f := &fakeFlusher{}
	r := New(f, time.Hour)
	r.Record(siteA, hostA, ReasonRetiredEvent)
	r.Record(siteA, hostA, ReasonRetiredEvent)
	r.Flush(context.Background())

	if len(f.batches) != 1 || len(f.batches[0]) != 1 {
		t.Fatalf("two records in one hour must share one bucket, got %v", f.batches)
	}
	b := f.batches[0][0]
	if !b.BucketHour.Equal(b.BucketHour.Truncate(time.Hour)) {
		t.Errorf("bucket_hour must be hour-truncated, got %s", b.BucketHour)
	}
	if b.BucketHour.Location() != time.UTC {
		t.Errorf("bucket_hour must be UTC, got %s", b.BucketHour.Location())
	}
	if b.Drops != 2 {
		t.Errorf("want 2 drops in the shared bucket, got %d", b.Drops)
	}
}

// uuidLike builds a deterministic, distinct, uuid-shaped string per index.
func uuidLike(i int) string {
	const hex = "0123456789abcdef"
	b := []byte("00000000-0000-0000-0000-000000000000")
	// Fill the last 8 hex positions from i.
	for p, n := len(b)-1, i; p >= len(b)-8 && n >= 0; p, n = p-1, n>>4 {
		b[p] = hex[n&0xf]
		if n == 0 {
			break
		}
	}
	return string(b)
}

// * A count carries the address its site had when the event was refused, all the way to the flush: the store
// * writes it only while the site still has that address (database.Client.FlushIngestDrops), so that a count made
// * before a change of address and flushed after it cannot put back what the change deleted.
// *
// * Two addresses of one site are two buckets, never one: summed, the old address's count would be stored under
// * whichever address the bucket happened to name.
// *
// * MUTATION CHECK: leave the address out of the key and the two are one bucket of 3; leave it out of the bucket
// * handed to the store and both arrive without one.
func TestRecord_KeepsTheAddressACountWasMadeUnder(t *testing.T) {
	f := &fakeFlusher{}
	r := New(f, time.Hour)

	r.Record(siteA, "old.example", ReasonTestTraffic)
	r.Record(siteA, "old.example", ReasonTestTraffic)
	r.Record(siteA, "new.example", ReasonTestTraffic) // after the site's address was changed

	if got := r.PendingKeys(); got != 2 {
		t.Fatalf("pending keys: want 2 (one site and reason under two addresses), got %d", got)
	}
	r.Flush(context.Background())

	if n := f.callCount(); n != 1 {
		t.Fatalf("want 1 flush, got %d", n)
	}
	got := map[string]int64{}
	for _, b := range f.batches[0] {
		got[b.SiteID+"|"+b.Host+"|"+b.Reason] += b.Drops
	}
	want := map[string]int64{
		siteA + "|old.example|test_traffic": 2,
		siteA + "|new.example|test_traffic": 1,
	}
	if len(got) != len(want) {
		t.Fatalf("flushed %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: want %d, got %d (flushed %v)", k, v, got[k], got)
		}
	}
}
