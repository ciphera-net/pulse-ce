package chdash

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// PUL-95: the waiters of one client share their watermark reads. Every waiter used to send its own:
// on 23-11-2026, 81% of one pod's watermark reads came 3 to 12 to a 50 ms window, 84% of all its
// ClickHouse queries. A wait's first reading joins the read in flight or starts one; a poll takes any
// read issued after its last reading, and every poller of the client wakes on one cadence. Each test
// drives the watermarkFunc seam against a client whose pool points at nothing (newMemoTestClient).

// waitResult is one waiter's outcome.
type waitResult struct {
	err     error
	elapsed time.Duration
}

// TestConcurrentWaitsShareTheirReads: twelve exact waits that start within 40 ms of each other, on a
// watermark that reaches their snapshot 250 ms later, all return caught up, with far fewer reads
// than twelve waiters polling on their own (about 6 reads each, 70 or more). Mutations: start a new
// read on every call of watermarkCheckFor (about 70 reads), or let a poll take only a read in flight
// (the reads take 1 ms, so the pollers rarely meet one: again about 70).
func TestConcurrentWaitsShareTheirReads(t *testing.T) {
	snap := time.Now()
	reachAt := time.Now().Add(250 * time.Millisecond)
	var reads atomic.Int64
	c := newMemoTestClient(t, &fakeWatermark{})
	c.watermarkFunc = func(context.Context) (time.Time, error) {
		reads.Add(1)
		time.Sleep(time.Millisecond)
		if time.Now().Before(reachAt) {
			return snap.Add(-time.Second), nil
		}
		return snap.Add(time.Millisecond), nil
	}

	const waiters = 12
	results := make([]error, waiters)
	var wg sync.WaitGroup
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			time.Sleep(time.Duration(i) * 40 * time.Millisecond / waiters)
			results[i] = c.WaitForWatermarkExact(context.Background(), snap, 2*time.Second)
		}(i)
	}
	wg.Wait()
	for i, err := range results {
		if err != nil {
			t.Fatalf("waiter %d: %v, want caught up", i, err)
		}
	}
	// Twelve first readings at most (a wait never takes a read that finished before it began), plus
	// one shared read per 50 ms tick for 250 ms, with room for scheduling.
	t.Logf("%d waiters, %d reads", waiters, reads.Load())
	if got := reads.Load(); got > 30 {
		t.Fatalf("%d waiters read the watermark %d times, want at most 30: their reads were not shared", waiters, got)
	}
}

// blockingRead is a watermark read that blocks until release is closed, or until its context ends.
type blockingRead struct {
	reads   atomic.Int64
	entered chan struct{} // receives once per read, when it starts
	release chan struct{}
	value   time.Time
	failFor int64 // the first failFor reads return errRead once released
}

var errRead = errors.New("watermark read failed")

func newBlockingRead(value time.Time) *blockingRead {
	return &blockingRead{entered: make(chan struct{}, 16), release: make(chan struct{}), value: value}
}

func (b *blockingRead) read(ctx context.Context) (time.Time, error) {
	n := b.reads.Add(1)
	b.entered <- struct{}{}
	select {
	case <-b.release:
		if n <= b.failFor {
			return time.Time{}, errRead
		}
		return b.value, nil
	case <-ctx.Done():
		return time.Time{}, ctx.Err()
	}
}

// startWait runs one exact wait on its own goroutine and reports its outcome on the channel.
func startWait(ctx context.Context, c *Client, snap time.Time, budget time.Duration) <-chan waitResult {
	out := make(chan waitResult, 1)
	go func() {
		start := time.Now()
		err := c.WaitForWatermarkExact(ctx, snap, budget)
		out <- waitResult{err: err, elapsed: time.Since(start)}
	}()
	return out
}

// awaitResult reads a waiter's outcome, failing the test if it takes longer than limit.
func awaitResult(t *testing.T, ch <-chan waitResult, limit time.Duration, who string) waitResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(limit):
		t.Fatalf("%s did not return within %v", who, limit)
		return waitResult{}
	}
}

// TestASharedReadOutlivesItsStartersCancel: the waiter that started a read is canceled while it runs;
// the waiter that joined it still gets that reading, and nothing reads twice. Mutation: run the read
// on the starter's context (no context.WithoutCancel) and the cancel ends it: the joiner reads again.
func TestASharedReadOutlivesItsStartersCancel(t *testing.T) {
	snap := time.Now().Add(-time.Minute)
	b := newBlockingRead(snap.Add(time.Millisecond))
	c := newMemoTestClient(t, &fakeWatermark{})
	c.watermarkFunc = b.read
	t.Cleanup(func() { close(b.release) })

	startCtx, cancelStart := context.WithCancel(context.Background())
	starter := startWait(startCtx, c, snap, time.Second)
	<-b.entered
	joiner := startWait(context.Background(), c, snap, time.Second)
	time.Sleep(20 * time.Millisecond) // the joiner is on the read in flight
	cancelStart()
	if r := awaitResult(t, starter, time.Second, "the canceled starter"); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("starter: %v, want context.Canceled", r.err)
	}
	b.release <- struct{}{} // let the one read return (the cleanup closes it for any other)
	if r := awaitResult(t, joiner, time.Second, "the joiner"); r.err != nil {
		t.Fatalf("joiner: %v, want caught up from the shared read", r.err)
	}
	if got := b.reads.Load(); got != 1 {
		t.Fatalf("reads = %d, want 1: the starter's cancel ended the read it shared", got)
	}
}

// TestAJoinerRetriesAFailedSharedReadOnce: a read fails while a second waiter is on it. The waiter that
// started it returns the error, as a waiter did on its own failed read; the one that only joined gets
// one read of its own and catches up. Mutation: drop the retry and the joiner returns the error too.
func TestAJoinerRetriesAFailedSharedReadOnce(t *testing.T) {
	snap := time.Now().Add(-time.Minute)
	b := newBlockingRead(snap.Add(time.Millisecond))
	b.failFor = 1
	c := newMemoTestClient(t, &fakeWatermark{})
	c.watermarkFunc = b.read
	defer close(b.release)

	starter := startWait(context.Background(), c, snap, time.Second)
	<-b.entered
	joiner := startWait(context.Background(), c, snap, time.Second)
	time.Sleep(20 * time.Millisecond)
	b.release <- struct{}{} // the first read returns its error
	if r := awaitResult(t, starter, time.Second, "the starter"); !errors.Is(r.err, errRead) {
		t.Fatalf("starter: %v, want the read's error", r.err)
	}
	select {
	case <-b.entered: // the joiner's retry
	case r := <-joiner:
		t.Fatalf("joiner returned %v without reading again: one failed shared read failed every waiter on it", r.err)
	case <-time.After(time.Second):
		t.Fatal("the joiner neither retried nor returned within 1s")
	}
	b.release <- struct{}{} // returns the watermark
	if r := awaitResult(t, joiner, time.Second, "the joiner"); r.err != nil {
		t.Fatalf("joiner: %v, want caught up on its retry", r.err)
	}
	if got := b.reads.Load(); got != 2 {
		t.Fatalf("reads = %d, want 2 (the failed one and the joiner's retry)", got)
	}
}

// TestAWaiterLeavesASharedReadAtItsOwnDeadline: a read hangs; a waiter that joined it with a 50 ms
// context returns at its own deadline, not when the read ends. Mutation: wait on the read alone
// (no ctx.Done case) and the waiter returns only when the read is released, two seconds later.
func TestAWaiterLeavesASharedReadAtItsOwnDeadline(t *testing.T) {
	snap := time.Now().Add(-time.Minute)
	b := newBlockingRead(snap.Add(time.Millisecond))
	c := newMemoTestClient(t, &fakeWatermark{})
	c.watermarkFunc = b.read
	timer := time.AfterFunc(2*time.Second, func() { close(b.release) })
	defer timer.Stop()

	starter := startWait(context.Background(), c, snap, time.Second)
	<-b.entered
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	joiner := startWait(ctx, c, snap, time.Second)
	r := awaitResult(t, joiner, 5*time.Second, "the joiner")
	if !errors.Is(r.err, context.DeadlineExceeded) {
		t.Fatalf("joiner: %v, want context.DeadlineExceeded", r.err)
	}
	if r.elapsed > time.Second {
		t.Fatalf("joiner returned after %v: it waited for the shared read past its own deadline", r.elapsed)
	}
	awaitResult(t, starter, 5*time.Second, "the starter")
}

// TestAHungReadEndsAtItsOwnTimeout: a read that never answers ends at the read's own timeout, and
// its waiter gets the error, even with no deadline of its own. Mutation: run the read without
// c.checkTimeout and it hangs: the waiter never returns.
func TestAHungReadEndsAtItsOwnTimeout(t *testing.T) {
	snap := time.Now().Add(-time.Minute)
	b := newBlockingRead(snap.Add(time.Millisecond))
	c := newMemoTestClient(t, &fakeWatermark{})
	c.watermarkFunc = b.read
	c.checkTimeout = 50 * time.Millisecond
	defer close(b.release)

	r := awaitResult(t, startWait(context.Background(), c, snap, time.Minute), 2*time.Second, "the waiter")
	if !errors.Is(r.err, context.DeadlineExceeded) {
		t.Fatalf("waiter: %v, want the read's own timeout (context.DeadlineExceeded)", r.err)
	}
}

// TestAPollGivesUpAtItsBudgetWhileAReadHangs: a wait polls, and its next read hangs; it returns
// ErrWatermarkStale when its 150 ms budget ends, not when the read times out (5 s). Mutation: await a
// poll's read with no budget timer and the wait returns at the read's timeout.
func TestAPollGivesUpAtItsBudgetWhileAReadHangs(t *testing.T) {
	snap := time.Now()
	var reads atomic.Int64
	hang := make(chan struct{})
	defer close(hang)
	c := newMemoTestClient(t, &fakeWatermark{})
	c.watermarkFunc = func(ctx context.Context) (time.Time, error) {
		if reads.Add(1) == 1 {
			return snap.Add(-time.Second), nil // behind: the wait polls
		}
		select {
		case <-hang:
		case <-ctx.Done():
		}
		return time.Time{}, errors.New("read ended")
	}

	r := awaitResult(t, startWait(context.Background(), c, snap, 150*time.Millisecond), 10*time.Second, "the waiter")
	if !errors.Is(r.err, ErrWatermarkStale) {
		t.Fatalf("waiter: %v, want ErrWatermarkStale at its budget", r.err)
	}
	if r.elapsed > time.Second {
		t.Fatalf("waiter returned after %v: a poll's hung read held it past its 150 ms budget", r.elapsed)
	}
}

// TestAPanickingReadEndsItsCheckWithAnError: a read that panics on the read's own goroutine fails the
// wait with an error instead of crashing the process. Mutation: drop the recover and the test binary
// panics.
func TestAPanickingReadEndsItsCheckWithAnError(t *testing.T) {
	c := newMemoTestClient(t, &fakeWatermark{})
	c.watermarkFunc = func(context.Context) (time.Time, error) { panic("driver bug") }

	r := awaitResult(t, startWait(context.Background(), c, time.Now(), time.Second), 2*time.Second, "the waiter")
	if r.err == nil || !strings.Contains(r.err.Error(), "panicked") {
		t.Fatalf("waiter: %v, want the read's panic as an error", r.err)
	}
}
