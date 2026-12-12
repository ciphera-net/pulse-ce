package ingestch

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// --- fakes -----------------------------------------------------------------------------------------

type fakeCH struct {
	mu    sync.Mutex
	fail  error
	got   []*Batch
	calls []int         // batches per successful insert
	wait  chan struct{} // when set, Insert blocks until it is closed (or ctx is done)
	// hang, when set, blocks Insert until it is closed WHATEVER ctx says — the ClickHouse driver in its
	// handshake, which only DialTimeout ends.
	hang chan struct{}
	// panics is how many of the next inserts panic.
	panics atomic.Int32
}

func (f *fakeCH) Insert(ctx context.Context, _ string, bs ...*Batch) error {
	if f.panics.Load() > 0 && f.panics.Add(-1) >= 0 {
		panic("test: injected panic in the ClickHouse insert")
	}
	if f.hang != nil {
		<-f.hang
	}
	if f.wait != nil {
		select {
		case <-f.wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.got = append(f.got, bs...)
	f.calls = append(f.calls, len(bs))
	return nil
}

func (f *fakeCH) setFail(err error) { f.mu.Lock(); f.fail = err; f.mu.Unlock() }
func (f *fakeCH) rows() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, b := range f.got {
		n += b.Len()
	}
	return n
}

// memSpool is ingest_spool in memory, leases included.
type memSpool struct {
	mu      sync.Mutex
	fail    error
	hang    chan struct{} // when set (setHang), every call blocks until it is closed, whatever ctx says
	nextID  int64
	entries map[int64]*memEntry
}

type memEntry struct {
	b     *Batch
	owner string
	until time.Time
}

func newMemSpool() *memSpool { return &memSpool{entries: map[int64]*memEntry{}} }

func (s *memSpool) gate() error {
	s.mu.Lock()
	hang := s.hang
	s.mu.Unlock()
	if hang != nil {
		<-hang
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fail
}

func (s *memSpool) setHang(ch chan struct{}) { s.mu.Lock(); s.hang = ch; s.mu.Unlock() }

func (s *memSpool) Put(_ context.Context, _ string, b *Batch) error {
	if err := s.gate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.entries[s.nextID] = &memEntry{b: b}
	return nil
}

func (s *memSpool) Claim(_ context.Context, _, owner string, maxBatches, maxRows int, lease time.Duration) ([]SpooledBatch, error) {
	if err := s.gate(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]int64, 0, len(s.entries))
	for id := range s.entries {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var out []SpooledBatch
	rows := 0
	now := time.Now()
	for _, id := range ids {
		e := s.entries[id]
		if e.owner != "" && now.Before(e.until) {
			continue
		}
		if len(out) == maxBatches || (len(out) > 0 && rows+e.b.Len() > maxRows) {
			break
		}
		e.owner, e.until = owner, now.Add(lease)
		rows += e.b.Len()
		out = append(out, SpooledBatch{SpoolID: id, Batch: e.b})
	}
	return out, nil
}

func (s *memSpool) Delete(_ context.Context, ids []int64) error {
	if err := s.gate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		delete(s.entries, id)
	}
	return nil
}

func (s *memSpool) Release(_ context.Context, owner string, ids []int64) error {
	if err := s.gate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if e, ok := s.entries[id]; ok && e.owner == owner {
			e.owner, e.until = "", time.Time{}
		}
	}
	return nil
}

func (s *memSpool) Stats(context.Context, string) (SpoolStats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := SpoolStats{Batches: len(s.entries)}
	for _, e := range s.entries {
		st.Rows += len(e.b.Rows)
	}
	return st, nil
}

func (s *memSpool) OldestVersion(context.Context, string) (uint64, error) {
	if err := s.gate(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldest uint64
	for _, e := range s.entries {
		if oldest == 0 || e.b.Version < oldest {
			oldest = e.b.Version
		}
	}
	return oldest, nil
}

func (s *memSpool) setFail(err error) { s.mu.Lock(); s.fail = err; s.mu.Unlock() }
func (s *memSpool) count() int        { s.mu.Lock(); defer s.mu.Unlock(); return len(s.entries) }
func (s *memSpool) rows() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.entries {
		n += e.b.Len()
	}
	return n
}

func lostRows(reason string) float64 {
	return testutil.ToFloat64(metrics.IngestCHLost.WithLabelValues(TargetShadow, reason))
}

func panics(where string) float64 {
	return testutil.ToFloat64(metrics.IngestLanePanics.WithLabelValues(TargetShadow, where))
}

func failures(path, kind string) float64 {
	return testutil.ToFloat64(metrics.IngestCHInsertFailures.WithLabelValues(TargetShadow, path, kind))
}

// --- tests -----------------------------------------------------------------------------------------

// Submit returns at once even while ClickHouse hangs, and a full queue costs the batch (counted),
// never the caller.
func TestLaneSubmitNeverBlocks(t *testing.T) {
	ch := &fakeCH{wait: make(chan struct{})}
	lane := NewLane(TargetShadow, ch, newMemSpool(), LaneConfig{Queue: 1, AttemptTimeout: time.Hour})
	lane.Start()
	before := lostRows("queue_full")
	start := time.Now()
	for i := 0; i < 5; i++ {
		lane.Submit(newEvents("s", 2))
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("Submit blocked for %v behind a hanging ClickHouse", d)
	}
	if lostRows("queue_full") <= before {
		t.Fatal("a full queue did not count the batch it refused")
	}
	close(ch.wait)
	lane.Stop()
}

// A ClickHouse failure spools; a spool failure holds in memory and retries; nothing is lost.
func TestLaneSpoolsAndHoldsAndRetries(t *testing.T) {
	ch, spool := &fakeCH{}, newMemSpool()
	ch.setFail(errors.New("clickhouse down"))
	spool.setFail(errors.New("postgres down"))
	lane := NewLane(TargetShadow, ch, spool, LaneConfig{RetryBase: 20 * time.Millisecond, RetryMax: 40 * time.Millisecond,
		ProbeInterval: time.Hour, DrainPoll: time.Hour})
	lane.Start()
	beforeLost := lossCounters()
	lane.Submit(newEvents("s", 3))
	lane.Submit(newEvents("s", 4))
	waitFor(t, 2*time.Second, "both batches held", func() bool {
		return testutil.ToFloat64(metrics.IngestHeldRows.WithLabelValues(TargetShadow)) == 7
	})
	spool.setFail(nil)
	waitFor(t, 2*time.Second, "the held batches spooled", func() bool { return spool.rows() == 7 })
	if held := testutil.ToFloat64(metrics.IngestHeldRows.WithLabelValues(TargetShadow)); held != 0 {
		t.Fatalf("%v rows still held after the spool came back", held)
	}
	lane.Stop()
	if lossCounters() != beforeLost {
		t.Fatal("a loss counter moved")
	}
}

// Past MaxHeldRows the batch is counted lost — the one bounded give-up, and it is never silent.
func TestLaneHoldBoundIsCounted(t *testing.T) {
	ch, spool := &fakeCH{}, newMemSpool()
	ch.setFail(errors.New("down"))
	spool.setFail(errors.New("down"))
	lane := NewLane(TargetShadow, ch, spool, LaneConfig{MaxHeldRows: 5, RetryBase: time.Hour, StopTimeout: 200 * time.Millisecond})
	lane.Start()
	before := lostRows("hold_full")
	lane.Submit(newEvents("s", 4))
	lane.Submit(newEvents("s", 4))
	waitFor(t, 2*time.Second, "the second batch counted lost", func() bool { return lostRows("hold_full") == before+4 })
	beforeShutdown := lostRows("shutdown")
	lane.Stop()
	if lostRows("shutdown") != beforeShutdown+4 {
		t.Fatalf("the held batch was not counted at shutdown (%v)", lostRows("shutdown")-beforeShutdown)
	}
}

// While an insert is in flight, the batches queued behind it go out together in the NEXT insert, not
// one insert each: a waited async insert takes ~1 s, so one batch per insert caps a pod at one flush a
// second and a burst would queue without bound.
//
// Mutation: drop gather (one batch per insert) and this fails.
func TestLaneInsertsTheQueuedBatchesTogether(t *testing.T) {
	ch := &fakeCH{wait: make(chan struct{})}
	lane := NewLane(TargetShadow, ch, newMemSpool(), LaneConfig{DrainPoll: time.Hour})
	lane.Start()
	for i := 0; i < 6; i++ {
		lane.Submit(newEvents("s", 3))
	}
	time.Sleep(50 * time.Millisecond) // the first insert is in flight, five batches queued behind it
	close(ch.wait)
	waitFor(t, 2*time.Second, "all 18 rows inserted", func() bool { return ch.rows() == 18 })
	lane.Stop()
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if len(ch.calls) > 2 {
		t.Fatalf("6 batches took %d inserts %v; the queued ones should share one", len(ch.calls), ch.calls)
	}
}

// A panic in the live writer is recovered inside the lane: counted, the group in flight spooled (not
// lost), the circuit opened, and the lane keeps working — the next batch reaches ClickHouse after the
// probe interval, the spooled one through the drainer. The process (and with it Postgres ingest) is
// never taken down.
//
// Mutation: drop the recover in runLive and the test binary dies with the panic.
func TestLaneRecoversALivePanic(t *testing.T) {
	ch, spool := &fakeCH{}, newMemSpool()
	ch.panics.Store(1)
	lane := NewLane(TargetShadow, ch, spool, LaneConfig{ProbeInterval: 50 * time.Millisecond, DrainPoll: time.Hour,
		RetryBase: 20 * time.Millisecond})
	lane.Start()
	beforePanics, beforeLost := panics("live"), lossCounters()
	beforeSpooled := testutil.ToFloat64(metrics.EventsSpooled.WithLabelValues(TargetShadow))
	lane.Submit(newEvents("s", 3))
	waitFor(t, 2*time.Second, "the panic recovered and its batch spooled", func() bool {
		return panics("live") == beforePanics+1 &&
			testutil.ToFloat64(metrics.EventsSpooled.WithLabelValues(TargetShadow)) == beforeSpooled+3
	})
	time.Sleep(60 * time.Millisecond) // past the probe interval
	lane.Submit(newEvents("s", 2))
	waitFor(t, 2*time.Second, "the next batch inserted, the spooled one drained", func() bool { return ch.rows() == 5 && spool.count() == 0 })
	lane.Stop()
	if lossCounters() != beforeLost {
		t.Fatal("a loss counter moved: the batch in flight during the panic was not kept")
	}
}

// A panic in the drainer is recovered: counted, the lease released, and after the backoff the batches
// drain. Nothing is lost.
//
// Mutation: drop the recover in runDrain and the test binary dies with the panic.
func TestLaneRecoversADrainPanic(t *testing.T) {
	ch, spool := &fakeCH{}, newMemSpool()
	for i := 0; i < 2; i++ {
		_ = spool.Put(context.Background(), TargetShadow, NewBatch(rowsOf(newEvents("s", 4)), time.Now()))
	}
	ch.panics.Store(1)
	beforePanics, beforeLost := panics("drain"), lossCounters()
	lane := NewLane(TargetShadow, ch, spool, LaneConfig{DrainPoll: 20 * time.Millisecond, RetryBase: 20 * time.Millisecond,
		DrainAttemptTimeout: time.Second, DrainLease: time.Hour})
	lane.Start()
	waitFor(t, 3*time.Second, "both spooled batches drained after the panic", func() bool { return spool.count() == 0 && ch.rows() == 8 })
	lane.Stop()
	if panics("drain") != beforePanics+1 {
		t.Fatalf("drain panics moved by %v, want 1", panics("drain")-beforePanics)
	}
	if lossCounters() != beforeLost {
		t.Fatal("a loss counter moved")
	}
}

// accounted is every row the lane has resolved for these counters: inserted, spooled, or lost.
func accounted(ch *fakeCH, spool *memSpool, lostBefore float64) int {
	lost := lostRows("shutdown") + lostRows("hold_full") + lostRows("queue_full") + lostRows("panic") - lostBefore
	return ch.rows() + spool.rows() + int(lost)
}

func allLost() float64 {
	return lostRows("shutdown") + lostRows("hold_full") + lostRows("queue_full") + lostRows("panic")
}

// Stop is bounded by StopTimeout as a whole, whatever ClickHouse and Postgres do — even a ClickHouse
// call that ignores its context (the driver's handshake) and a deep queue — and every row submitted
// is then inserted, spooled or counted lost.
//
// Mutations: remove the AfterFunc deadline in Stop, or call the inserter without bounded(), and Stop
// does not return in time: this fails.
func TestLaneStopIsBoundedAndCountsEveryRow(t *testing.T) {
	for _, tc := range []struct {
		name       string
		spoolHangs bool
	}{
		{"clickhouse hangs, spool works", false},
		{"clickhouse and spool both hang", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch, spool := &fakeCH{hang: make(chan struct{})}, newMemSpool()
			t.Cleanup(func() { close(ch.hang) })
			lane := NewLane(TargetShadow, ch, spool, LaneConfig{StopTimeout: 300 * time.Millisecond, AttemptTimeout: time.Hour,
				DrainPoll: time.Hour, DrainMaxBatches: 5})
			lane.Start()
			before := allLost()
			submitted := 0
			for i := 0; i < 200; i++ {
				lane.Submit(newEvents("s", 3))
				submitted += 3
			}
			time.Sleep(50 * time.Millisecond) // the first insert is hanging, the rest queued
			if tc.spoolHangs {
				hang := make(chan struct{})
				spool.setHang(hang)
				t.Cleanup(func() { close(hang) })
			}
			start := time.Now()
			stopped := make(chan struct{})
			go func() { lane.Stop(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				t.Fatal("Stop did not return within 3 s of a 300 ms StopTimeout")
			}
			if d := time.Since(start); d > time.Second {
				t.Fatalf("Stop took %v for a 300 ms StopTimeout", d)
			}
			if got := accounted(ch, spool, before); got != submitted {
				t.Fatalf("%d of %d rows accounted for (inserted %d, spooled %d, lost %v): rows went missing uncounted",
					got, submitted, ch.rows(), spool.rows(), allLost()-before)
			}
			if !tc.spoolHangs && spool.rows() == 0 {
				t.Fatal("nothing was spooled although the spool worked: Stop did not use its window")
			}
			t.Logf("%s: stopped in %v; inserted %d, spooled %d, lost %v", tc.name, time.Since(start).Round(time.Millisecond),
				ch.rows(), spool.rows(), allLost()-before)
		})
	}
}

// An attempt that runs out of time is a timeout, not a network failure.
//
// Mutation: classify by isServerError/network only (the order errKind had) and the live failure is
// labelled network: this fails.
func TestLaneCountsAnAttemptTimeoutAsATimeout(t *testing.T) {
	ch, spool := &fakeCH{wait: make(chan struct{})}, newMemSpool()
	t.Cleanup(func() { close(ch.wait) })
	lane := NewLane(TargetShadow, ch, spool, LaneConfig{AttemptTimeout: 50 * time.Millisecond, ProbeInterval: time.Hour, DrainPoll: time.Hour})
	lane.Start()
	beforeT, beforeN := failures("live", "timeout"), failures("live", "network")
	lane.Submit(newEvents("s", 2))
	waitFor(t, 2*time.Second, "the timed-out batch spooled", func() bool { return spool.rows() == 2 })
	lane.Stop()
	if failures("live", "timeout") != beforeT+1 || failures("live", "network") != beforeN {
		t.Fatalf("timeout +%v, network +%v; want +1 and +0", failures("live", "timeout")-beforeT, failures("live", "network")-beforeN)
	}
	for _, err := range []error{
		fmt.Errorf("abandoned: %w", context.DeadlineExceeded),
		fmt.Errorf("%w: %w", context.DeadlineExceeded, errors.New("read: context canceled")),
	} {
		if k := errKind(err); k != "timeout" {
			t.Errorf("errKind(%v) = %s, want timeout", err, k)
		}
	}
}
