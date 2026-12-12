package ingestch

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Step 3's unit tests: the freshness row a lane writes (no ClickHouse, no Postgres), and the accepted
// counter's aggregation.

type fakeState struct {
	mu   sync.Mutex
	rows []State
	fail error
}

// WriteState fails on a context already done, as Writer.WriteState does (its attempt is cancelled
// with the caller's context).
func (f *fakeState) WriteState(ctx context.Context, st State) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.fail != nil {
		return f.fail
	}
	f.rows = append(f.rows, st)
	return nil
}

func (f *fakeState) all() []State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]State(nil), f.rows...)
}

// writtenAfter returns the rows whose UpdatedAt is after t.
func (f *fakeState) writtenAfter(t time.Time) []State {
	var out []State
	for _, s := range f.all() {
		if s.UpdatedAt.After(t) {
			out = append(out, s)
		}
	}
	return out
}

func stateLane(ch Inserter, sp Spool, st StateWriter) *Lane {
	return NewLane(TargetShadow, ch, sp, LaneConfig{
		State: st, Pod: "pod-" + uuid.NewString()[:8],
		StateInterval: 20 * time.Millisecond, StateMinGap: 5 * time.Millisecond,
		RetryBase: 10 * time.Millisecond, RetryMax: 50 * time.Millisecond, ProbeInterval: 20 * time.Millisecond,
		DrainPoll: 20 * time.Millisecond, AttemptTimeout: time.Minute, DrainAttemptTimeout: time.Minute,
	})
}

func pendingVersions(l *Lane) []uint64 {
	l.pmu.Lock()
	defer l.pmu.Unlock()
	var out []uint64
	for b := range l.pending {
		out = append(out, b.Version)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func waitUntil(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestLaneFreshnessStaysBelowEveryUnacknowledgedBatch: while a batch is in flight (ClickHouse has not
// answered) and another is queued behind it, every freshness row stays strictly below the older
// one's version; once ClickHouse acknowledges both, the row moves past them.
//
// Mutations: resolve a group before its insert returns (or leave pending out of ackedThrough) and a
// row claims the in-flight batch: this fails.
func TestLaneFreshnessStaysBelowEveryUnacknowledgedBatch(t *testing.T) {
	ch := &fakeCH{wait: make(chan struct{})}
	st := &fakeState{}
	l := stateLane(ch, newMemSpool(), st)
	l.Start()
	defer l.Stop()
	waitUntil(t, 5*time.Second, "an idle freshness row", func() bool { return len(st.all()) > 0 })

	l.Submit(testEvents(3))
	waitUntil(t, 5*time.Second, "the first insert in flight", func() bool { return len(l.in) == 0 })
	l.Submit(testEvents(2))
	versions := pendingVersions(l)
	if len(versions) != 2 {
		t.Fatalf("%d batches pending, want 2", len(versions))
	}
	submitted := time.Now()
	waitUntil(t, 5*time.Second, "freshness rows while ClickHouse has not answered", func() bool {
		return len(st.writtenAfter(submitted)) >= 5
	})
	oldest := time.Unix(0, int64(versions[0]))
	for _, s := range st.writtenAfter(submitted) {
		if !s.AckedThrough.Before(oldest) {
			t.Fatalf("a freshness row claims %v while the batch formed at %v is unacknowledged", s.AckedThrough, oldest)
		}
		if !s.Live || s.Target != TargetShadow {
			t.Fatalf("unexpected row %+v", s)
		}
	}

	close(ch.wait)
	newest := time.Unix(0, int64(versions[1]))
	waitUntil(t, 5*time.Second, "the row to move past both acknowledged batches", func() bool {
		for _, s := range st.all() {
			if !s.AckedThrough.Before(newest) {
				return true
			}
		}
		return false
	})
	if n := len(pendingVersions(l)); n != 0 {
		t.Fatalf("%d batches still pending after ClickHouse acknowledged them", n)
	}
}

// TestLaneFreshnessCountsEveryPodsSpooledBatches: a batch in ingest_spool (spooled by any pod) holds
// every pod's row below its version until it is drained.
//
// Mutation: ackedThrough without the spool read and this fails.
func TestLaneFreshnessCountsEveryPodsSpooledBatches(t *testing.T) {
	sp := newMemSpool()
	other := NewBatch(rowsOf(testEvents(4)), time.Now().Add(-time.Minute)) // another pod's, spooled a minute ago
	if err := sp.Put(context.Background(), TargetShadow, other); err != nil {
		t.Fatal(err)
	}
	ch := &fakeCH{}
	ch.setFail(errors.New("clickhouse down"))
	st := &fakeState{}
	l := stateLane(ch, sp, st)
	started := time.Now()
	l.Start()
	defer l.Stop()
	waitUntil(t, 5*time.Second, "freshness rows during the outage", func() bool { return len(st.writtenAfter(started)) >= 5 })
	floor := time.Unix(0, int64(other.Version))
	for _, s := range st.all() {
		if !s.AckedThrough.Before(floor) {
			t.Fatalf("a row claims %v while a spooled batch of %v is not in ClickHouse", s.AckedThrough, floor)
		}
	}
	ch.setFail(nil)
	waitUntil(t, 5*time.Second, "the spool to drain", func() bool { return sp.count() == 0 })
	waitUntil(t, 5*time.Second, "the row to move past the drained batch", func() bool {
		all := st.all()
		return len(all) > 0 && all[len(all)-1].AckedThrough.After(started)
	})
}

// TestLaneFreshnessHoldsWhenTheSpoolCannotBeRead: with ingest_spool unreadable the lane cannot know
// what other pods spooled, so its row keeps being written (fresh, still counted) but never moves past
// the last value it wrote; once the spool answers it moves on.
//
// Mutation: treat an unreadable spool as an empty one and this fails.
func TestLaneFreshnessHoldsWhenTheSpoolCannotBeRead(t *testing.T) {
	sp := newMemSpool()
	st := &fakeState{}
	l := stateLane(&fakeCH{}, sp, st)
	l.Start()
	defer l.Stop()
	waitUntil(t, 5*time.Second, "a first row", func() bool { return len(st.all()) > 0 })
	sp.setFail(errors.New("postgres down"))
	since := time.Now()
	waitUntil(t, 5*time.Second, "rows while the spool is unreadable", func() bool { return len(st.writtenAfter(since)) >= 6 })
	// Every row computed after the failure carries the same value (one row computed just before it
	// may still be written after since; it is the only other value allowed).
	rows := st.writtenAfter(since)
	held := rows[len(rows)-1].AckedThrough
	distinct := map[time.Time]bool{}
	for _, s := range rows {
		distinct[s.AckedThrough] = true
		if s.AckedThrough.After(held) {
			t.Fatalf("with the spool unreadable a row moved to %v past the held %v", s.AckedThrough, held)
		}
	}
	if len(distinct) > 2 {
		t.Fatalf("with the spool unreadable %d rows carried %d different values; want it held at one", len(rows), len(distinct))
	}
	sp.setFail(nil)
	waitUntil(t, 5*time.Second, "the row to move on once the spool answers", func() bool {
		all := st.all()
		return all[len(all)-1].AckedThrough.After(since)
	})
}

// TestLaneStopRetiresItsRow: a graceful stop writes the pod's row last with live = 0, so readers stop
// counting the pod at once instead of 30 s later.
//
// Mutation: drop retire() from Stop and this fails.
func TestLaneStopRetiresItsRow(t *testing.T) {
	st := &fakeState{}
	l := stateLane(&fakeCH{}, newMemSpool(), st)
	l.Start()
	waitUntil(t, 5*time.Second, "a first row", func() bool { return len(st.all()) > 0 })
	l.Submit(testEvents(2))
	l.Stop()
	all := st.all()
	last := all[len(all)-1]
	if last.Live {
		t.Fatalf("the last row after Stop is live: %+v", last)
	}
	for _, s := range all[:len(all)-1] {
		if !s.UpdatedAt.Before(last.UpdatedAt) {
			t.Fatalf("a live row (%v) is not older than the retired one (%v): it would win", s.UpdatedAt, last.UpdatedAt)
		}
	}
}

// TestLaneStopRetiresItsRowWhenTheDeadlinePasses (review finding, 11-10): when Stop's writes use all
// of StopTimeout (ClickHouse and the spool both hanging), the retired row is still written, on its own
// bound, and Stop returns within StopTimeout + RetireTimeout. A first version skipped the row, silently,
// whenever the deadline had fired — exactly the slow shutdown in which the pod's last live row would
// then hold every reader's watermark back for the freshness window.
//
// Mutation: put back `|| l.hardCtx.Err() != nil` in retire (or bound it by hardCtx) and this fails.
func TestLaneStopRetiresItsRowWhenTheDeadlinePasses(t *testing.T) {
	ch, spool, st := &fakeCH{hang: make(chan struct{})}, newMemSpool(), &fakeState{}
	t.Cleanup(func() { close(ch.hang) })
	l := NewLane(TargetShadow, ch, spool, LaneConfig{
		State: st, Pod: "pod-" + uuid.NewString()[:8], StateInterval: 20 * time.Millisecond, StateMinGap: 5 * time.Millisecond,
		StopTimeout: 300 * time.Millisecond, RetireTimeout: 500 * time.Millisecond,
		AttemptTimeout: time.Hour, DrainPoll: time.Hour,
	})
	l.Start()
	waitUntil(t, 5*time.Second, "a first row", func() bool { return len(st.all()) > 0 })
	for i := 0; i < 5; i++ {
		l.Submit(testEvents(3))
	}
	time.Sleep(50 * time.Millisecond) // the first insert hangs, the rest are queued
	hang := make(chan struct{})
	spool.setHang(hang) // and the spool hangs too: Stop's writes run into its deadline
	t.Cleanup(func() { close(hang) })

	lostBefore := lostRows("shutdown")
	start := time.Now()
	l.Stop()
	took := time.Since(start)
	if took < 300*time.Millisecond || lostRows("shutdown") == lostBefore {
		t.Fatalf("Stop took %v and counted no row lost: its deadline did not pass, so this test no longer exercises the slow stop", took)
	}
	if took > 300*time.Millisecond+500*time.Millisecond+500*time.Millisecond {
		t.Fatalf("Stop took %v for StopTimeout 300 ms + RetireTimeout 500 ms", took)
	}
	all := st.all()
	if last := all[len(all)-1]; last.Live {
		t.Fatalf("after a stop that ran into its deadline the last row is live: %+v (the retired row was not written)", last)
	}
}

// --- accepted counter ------------------------------------------------------------------------------

// fakeAcceptedStore keeps the store's contract (PGAcceptedStore): a flush is applied once per
// (writer, seq), only above the writer's last applied seq.
type fakeAcceptedStore struct {
	mu    sync.Mutex
	fail  int // refuse the next n calls: nothing applied
	lose  int // apply the next n calls, then report a failure (the answer lost after the commit)
	total map[string]int64
	last  map[string]int64 // writer → last applied seq (ingest_accepted_writers)
	calls []AcceptedFlush
}

func (f *fakeAcceptedStore) AddAccepted(_ context.Context, fl AcceptedFlush) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fl)
	if f.fail > 0 {
		f.fail--
		return false, errors.New("postgres down")
	}
	if f.total == nil {
		f.total, f.last = map[string]int64{}, map[string]int64{}
	}
	applied := fl.Seq > f.last[fl.Writer]
	if applied {
		f.last[fl.Writer] = fl.Seq
		for _, c := range fl.Counts {
			f.total[c.SiteID+" "+c.Day.Format("2006-01-02")] += c.N
		}
	}
	if f.lose > 0 {
		f.lose--
		return false, errors.New("connection reset by peer (after the commit)")
	}
	return applied, nil
}

func (f *fakeAcceptedStore) get(key string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.total[key]
}

// TestAcceptedCounterCountsTheStoredDayAndKeepsCountsAcrossAFailedFlush: an event is counted on the
// UTC day of the timestamp as stored (rounded to the microsecond: 23:59:59.9999996 is the next day);
// test traffic and a non-UUID site are not counted; a flush Postgres refuses keeps its counts for the
// next one.
func TestAcceptedCounterCountsTheStoredDayAndKeepsCountsAcrossAFailedFlush(t *testing.T) {
	store := &fakeAcceptedStore{fail: 1}
	c := NewAcceptedCounter(store, time.Hour)
	site := uuid.NewString()
	ev := func(ts time.Time, test bool, siteID string) *database.Event {
		return &database.Event{ID: uuid.NewString(), SiteID: siteID, Timestamp: ts, IsTest: test}
	}
	c.Accepted(ev(time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC), false, site))
	c.Accepted(ev(time.Date(2026, 10, 10, 23, 59, 59, 999999600, time.UTC), false, site)) // rounds to 11-10 00:00:00
	c.Accepted(ev(time.Date(2026, 10, 10, 23, 59, 59, 999999400, time.UTC), false, site)) // stays 10-10
	c.Accepted(ev(time.Date(2026, 10, 10, 13, 0, 0, 0, time.UTC), true, site))            // test traffic
	c.Accepted(ev(time.Date(2026, 10, 10, 13, 0, 0, 0, time.UTC), false, "not-a-uuid"))
	c.Flush() // refused: kept
	if len(store.total) != 0 {
		t.Fatalf("a refused flush stored %v", store.total)
	}
	c.Accepted(ev(time.Date(2026, 10, 10, 14, 0, 0, 0, time.UTC), false, site))
	c.Flush()
	want := map[string]int64{site + " 2026-10-10": 3, site + " 2026-10-11": 1}
	if len(store.total) != len(want) || store.total[site+" 2026-10-10"] != 3 || store.total[site+" 2026-10-11"] != 1 {
		t.Fatalf("stored %v, want %v", store.total, want)
	}
	c.Flush() // nothing held: nothing added
	if store.total[site+" 2026-10-10"] != 3 {
		t.Fatalf("an empty flush added counts: %v", store.total)
	}
}

// TestAcceptedCounterAddsAFlushWhoseAnswerWasLostOnce (review finding, 11-10): a flush Postgres applied
// but whose answer never reached the pod is retried with the SAME writer, number and counts — never
// renumbered, never merged with newer counts — so the store adds it once; the newer counts wait and go
// in the next flush. A plain additive retry counted it twice, which the drift check reads as a loss.
//
// Mutations: give the retry a new number (c.seq++ in the retry path), or merge newer counts into the
// pending flush, and this fails (8 / 5 instead of 5 / 1).
func TestAcceptedCounterAddsAFlushWhoseAnswerWasLostOnce(t *testing.T) {
	store := &fakeAcceptedStore{lose: 1}
	c := NewAcceptedCounter(store, time.Hour)
	site := uuid.NewString()
	ts := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	accept := func(n int, day time.Time) {
		for i := 0; i < n; i++ {
			c.Accepted(&database.Event{ID: uuid.NewString(), SiteID: site, Timestamp: day})
		}
	}
	key := func(day time.Time) string { return site + " " + day.Format("2006-01-02") }
	before := testutil.ToFloat64(metrics.IngestAcceptedFlushFailures)

	accept(5, ts)
	c.Flush() // applied, answer lost: kept as pending
	if got := testutil.ToFloat64(metrics.IngestAcceptedFlushFailures) - before; got != 1 {
		t.Fatalf("a flush whose answer was lost counted %v failures; want 1", got)
	}
	accept(1, ts.AddDate(0, 0, 1)) // newer counts while the first flush is unresolved
	c.Flush()                      // the retry (a duplicate, adds nothing), then the newer counts
	if got := store.get(key(ts)); got != 5 {
		t.Fatalf("accepted %d on the first day after a retried flush; want 5 (added once)", got)
	}
	if got := store.get(key(ts.AddDate(0, 0, 1))); got != 1 {
		t.Fatalf("accepted %d on the second day; want 1", got)
	}
	calls := store.calls
	if len(calls) != 3 || calls[0].Seq != 1 || calls[1].Seq != 1 || calls[2].Seq != 2 ||
		calls[0].Writer != calls[1].Writer || calls[1].Writer != calls[2].Writer {
		t.Fatalf("flushes sent %+v; want seq 1, seq 1 again (the retry), then seq 2, one writer", calls)
	}
	if len(calls[1].Counts) != 1 || calls[1].Counts[0].N != 5 {
		t.Fatalf("the retry carried %+v; want exactly the first flush (5 on the first day)", calls[1].Counts)
	}
	if n := c.unflushed(); n != 0 {
		t.Fatalf("%d events left unflushed after both flushes succeeded", n)
	}

	// A flush refused outright (nothing applied) is retried as is too, and lands once.
	store.fail = 1
	accept(2, ts)
	c.Flush()
	if n := c.unflushed(); n != 2 {
		t.Fatalf("%d events held after a refused flush; want 2", n)
	}
	c.Flush()
	if got := store.get(key(ts)); got != 7 {
		t.Fatalf("accepted %d on the first day after a refused then retried flush; want 7", got)
	}
}

func testEvents(n int) []*database.Event {
	now := time.Now()
	site := uuid.NewString()
	out := make([]*database.Event, n)
	for i := range out {
		out[i] = &database.Event{ID: uuid.NewString(), SiteID: site, SessionID: uuid.NewString(),
			EventName: "pageview", Path: "/", DeviceType: "desktop", Timestamp: now, CreatedAt: now}
	}
	return out
}
