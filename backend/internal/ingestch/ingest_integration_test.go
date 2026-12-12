package ingestch

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventbuffer"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

func inserted(path string) float64 {
	return testutil.ToFloat64(metrics.IngestCHRowsInserted.WithLabelValues(TargetShadow, path))
}

func spooledRows() float64 {
	return testutil.ToFloat64(metrics.EventsSpooled.WithLabelValues(TargetShadow))
}

// startPipeline is one pod's ingest path as cmd/server wires it with INGEST_SHADOW=on: the real
// eventbuffer (writing Postgres) handing every committed flush to a lane.
func startPipeline(t *testing.T, c *database.Client, ins Inserter, cfg LaneConfig) (*eventbuffer.EventBuffer, *Lane) {
	t.Helper()
	lane := NewLane(TargetShadow, ins, NewPGSpool(c.GetDB, "test"), fastLane(cfg))
	lane.Start()
	t.Cleanup(lane.Stop) // idempotent; keeps a failed test's drainer from working the next test's spool
	eb := eventbuffer.New(c, nil)
	eb.SetShadow(lane)
	eb.Start()
	return eb, lane
}

func enqueueAll(t *testing.T, eb *eventbuffer.EventBuffer, events []*database.Event) {
	t.Helper()
	for _, e := range events {
		if !eb.Enqueue(e) {
			t.Fatal("eventbuffer refused an event (queue full)")
		}
	}
}

// TestIngestShadowBatchLandsOnce: events through the real eventbuffer reach Postgres and, as the
// writer identity with its production profile, pulse.events_shadow — every id once, one version per
// id, one physical row per event (nothing replayed), nothing spooled, nothing lost.
func TestIngestShadowBatchLandsOnce(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	w := openWriter(t, env, env.addr)
	if err := w.ApplySchema(context.Background()); err != nil {
		t.Fatalf("ApplySchema as the writer identity: %v", err)
	}
	beforeLive, beforeSpooled, beforeLoss := inserted("live"), spooledRows(), lossCounters()

	eb, lane := startPipeline(t, c, w, LaneConfig{})
	events := newEvents(site, 250)
	enqueueAll(t, eb, events)
	eb.Stop()
	// Wait for the live inserts before stopping the lane: Stop abandons an insert in flight and spools
	// what is left (TestIngestStopIsBoundedUnderAHangingClickHouse), which is not this test's path.
	waitFor(t, 60*time.Second, "every row in events_shadow", func() bool { return len(chFinalIDs(t, env, site)) == len(events) })
	lane.Stop()

	want := idsOf(events)
	if got := pgIDs(t, c, site); !equalStrings(got, want) {
		t.Fatalf("Postgres holds %d of %d events", len(got), len(want))
	}
	if got := chFinalIDs(t, env, site); !equalStrings(got, want) {
		t.Fatalf("events_shadow FINAL holds %d rows for %d events (or a different id set)", len(got), len(want))
	}
	rows, versions := chPhysical(t, env, site)
	if rows != uint64(len(events)) || versions != 1 {
		t.Fatalf("physical rows %d, versions per id %d; want %d and 1", rows, versions, len(events))
	}
	if d := inserted("live") - beforeLive; d < float64(len(events)) {
		t.Fatalf("live inserted counter moved by %v, want at least %d", d, len(events))
	}
	if spooledRows() != beforeSpooled || spoolBatches(t, c) != 0 {
		t.Fatal("a healthy ClickHouse spooled something")
	}
	if lossCounters() != beforeLoss {
		t.Fatal("a loss counter moved")
	}
}

// TestIngestShadowReplayLandsOnce: replaying a batch never adds a row to FINAL. Replayed ALONE, the
// deduplication token keeps the second insert from being written at all; replayed while other inserts
// are in flight, ClickHouse coalesces it with them, the token no longer applies (measured: a
// coalesced block carries a combined token), and FINAL — same key, same version — still returns each
// row once.
func TestIngestShadowReplayLandsOnce(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	_ = c
	w := openWriter(t, env, env.addr)
	ctx := context.Background()

	b := NewBatch(rowsOf(newEvents(site, 7)), time.Now())
	if err := w.Insert(ctx, TargetShadow, b); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := w.Insert(ctx, TargetShadow, b); err != nil {
		t.Fatalf("solo replay: %v", err)
	}
	if rows, _ := chPhysical(t, env, site); rows != 7 {
		t.Fatalf("a solo replay was written again: %d physical rows, want 7 (insert_deduplication_token)", rows)
	}

	// The replay coalesced with three new batches of another site.
	other := uuid.NewString()
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i == 0 {
				errs <- w.Insert(ctx, TargetShadow, b)
				return
			}
			errs <- w.Insert(ctx, TargetShadow, NewBatch(rowsOf(newEvents(other, 3)), time.Now()))
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent insert: %v", err)
		}
	}
	if got := chFinalIDs(t, env, site); len(got) != 7 {
		t.Fatalf("FINAL returns %d rows for a 7-row batch replayed twice", len(got))
	}
	if _, versions := chPhysical(t, env, site); versions != 1 {
		t.Fatalf("a replay carried a different version (%d per id)", versions)
	}
}

// TestIngestShadowForcedRestartSpoolsThenDrainsEveryRow is the forced-restart test (design §4A.6
// step 1's gate, §4A.8): events stream through the real eventbuffer while ClickHouse is taken away
// mid-stream — every open connection reset and new ones refused, as a restarting pod does; locally,
// with INGEST_TEST_CLICKHOUSE_CONTAINER, the container is SIGKILLed and started again — and brought
// back. Postgres takes every event throughout, the spool fills, the drainer empties it, and
// events_shadow FINAL then holds exactly Postgres' id set: every row once, nothing dropped.
func TestIngestShadowForcedRestartSpoolsThenDrainsEveryRow(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	proxy := startProxy(t, env.addr)
	w := openWriter(t, env, proxy.addr())
	beforeSpooled, beforeDrain, beforeLoss := spooledRows(), inserted("drain"), lossCounters()
	beforeFlushFail := 0.0
	for _, s := range []string{"begin", "prepare", "insert", "commit"} {
		beforeFlushFail += testutil.ToFloat64(metrics.EventFlushFailures.WithLabelValues(s))
	}

	eb, lane := startPipeline(t, c, w, LaneConfig{})
	var events []*database.Event
	stream := func(d time.Duration) {
		end := time.Now().Add(d)
		for time.Now().Before(end) {
			batch := newEvents(site, 20)
			enqueueAll(t, eb, batch)
			events = append(events, batch...)
			time.Sleep(100 * time.Millisecond)
		}
	}
	stream(2 * time.Second)
	restore := outage(t, proxy)
	stream(4 * time.Second)
	// While ClickHouse is still away: Postgres has taken every event, and the spool holds batches.
	waitFor(t, 60*time.Second, "Postgres to hold every event enqueued during the ClickHouse outage", func() bool {
		return len(pgIDs(t, c, site)) == len(events)
	})
	waitFor(t, 30*time.Second, "batches in the spool during the outage", func() bool { return spoolBatches(t, c) > 0 })
	restore()
	stream(2 * time.Second)
	eb.Stop()
	waitFor(t, 120*time.Second, "the spool to drain and every row in events_shadow", func() bool {
		return spoolBatches(t, c) == 0 && len(chFinalIDs(t, env, site)) >= len(events)
	})
	lane.Stop()

	want := idsOf(events)
	if got := pgIDs(t, c, site); !equalStrings(got, want) {
		t.Fatalf("Postgres holds %d of %d events: the shadow reached the Postgres write", len(got), len(want))
	}
	got := chFinalIDs(t, env, site)
	if !equalStrings(got, want) {
		t.Fatalf("events_shadow FINAL holds %d rows for %d events after the drain (missing or duplicated rows)", len(got), len(want))
	}
	if _, versions := chPhysical(t, env, site); versions != 1 {
		t.Fatalf("a replayed row carried a second version (%d per id)", versions)
	}
	if spooledRows() == beforeSpooled || inserted("drain") == beforeDrain {
		t.Fatal("nothing was spooled and drained: the outage was never exercised")
	}
	if lossCounters() != beforeLoss {
		t.Fatalf("a loss counter moved by %v (pulse_events_dropped_total / pulse_events_lost_total / pulse_ingest_ch_lost_total must stay 0)", lossCounters()-beforeLoss)
	}
	afterFlushFail := 0.0
	for _, s := range []string{"begin", "prepare", "insert", "commit"} {
		afterFlushFail += testutil.ToFloat64(metrics.EventFlushFailures.WithLabelValues(s))
	}
	if afterFlushFail != beforeFlushFail {
		t.Fatal("a Postgres flush failed during a ClickHouse outage")
	}
	t.Logf("forced restart: %d events, %v spooled rows, %v drained rows", len(events), spooledRows()-beforeSpooled, inserted("drain")-beforeDrain)
}

// TestIngestShadowNeverDelaysOrFailsThePostgresWrite: with ClickHouse HANGING (connections accepted,
// never answered) and a 90-second insert timeout, the lane's first insert hangs for the whole test;
// five waves of events still reach Postgres one after another, no Postgres flush fails or is held for
// retry, and once ClickHouse answers again every row arrives in events_shadow. Postgres' progress does
// not depend on ClickHouse at all, which a latency bound alone could not show on a loaded host.
//
// Mutation: make Lane.Submit insert synchronously (the eventbuffer's worker then waits out the hanging
// insert) and wave 1 never reaches Postgres: this fails.
func TestIngestShadowNeverDelaysOrFailsThePostgresWrite(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	proxy := startProxy(t, env.addr)
	w := openWriter(t, env, proxy.addr())
	proxy.hang()
	beforeLoss, beforeLive := lossCounters(), inserted("live")

	eb, lane := startPipeline(t, c, w, LaneConfig{AttemptTimeout: 90 * time.Second, ProbeInterval: 90 * time.Second})
	var events []*database.Event
	for wave := 0; wave < 5; wave++ {
		batch := newEvents(site, 10)
		start := time.Now()
		enqueueAll(t, eb, batch)
		events = append(events, batch...)
		waitFor(t, 20*time.Second, fmt.Sprintf("wave %d in Postgres while ClickHouse hangs", wave), func() bool {
			return len(pgIDs(t, c, site)) == len(events)
		})
		t.Logf("wave %d reached Postgres in %v", wave, time.Since(start).Round(10*time.Millisecond))
	}
	if inserted("live") != beforeLive {
		t.Fatal("an insert succeeded through a hanging ClickHouse: the test did not hold ClickHouse away")
	}
	if held := testutil.ToFloat64(metrics.EventRetryQueueEvents); held != 0 {
		t.Fatalf("the eventbuffer is holding %v events for retry: a shadow failure reached the Postgres write", held)
	}
	proxy.up()
	eb.Stop()
	waitFor(t, 120*time.Second, "every row in events_shadow", func() bool {
		return len(chFinalIDs(t, env, site)) == len(events) && spoolBatches(t, c) == 0
	})
	lane.Stop()
	if got := chFinalIDs(t, env, site); !equalStrings(got, idsOf(events)) {
		t.Fatal("events_shadow does not hold exactly the Postgres id set")
	}
	if lossCounters() != beforeLoss {
		t.Fatal("a loss counter moved")
	}
}

// TestIngestShadowTwoWriterInstances: two pods — two eventbuffers, two lanes, two writer pools, one
// spool — write one site concurrently through an outage. Both spool, both drainers work the one queue
// (FOR UPDATE SKIP LOCKED), and FINAL holds every row exactly once.
func TestIngestShadowTwoWriterInstances(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	proxy := startProxy(t, env.addr)
	wA, wB := openWriter(t, env, proxy.addr()), openWriter(t, env, proxy.addr())
	beforeLoss := lossCounters()
	ebA, laneA := startPipeline(t, c, wA, LaneConfig{DrainMaxBatches: 2})
	ebB, laneB := startPipeline(t, c, wB, LaneConfig{DrainMaxBatches: 2})

	var mu sync.Mutex
	var events []*database.Event
	var stop atomic.Bool
	var wg sync.WaitGroup
	for _, eb := range []*eventbuffer.EventBuffer{ebA, ebB} {
		wg.Add(1)
		go func(eb *eventbuffer.EventBuffer) {
			defer wg.Done()
			for !stop.Load() {
				batch := newEvents(site, 15)
				for _, e := range batch {
					if !eb.Enqueue(e) {
						t.Error("enqueue refused")
						return
					}
				}
				mu.Lock()
				events = append(events, batch...)
				mu.Unlock()
				time.Sleep(80 * time.Millisecond)
			}
		}(eb)
	}
	time.Sleep(1500 * time.Millisecond)
	restore := outage(t, proxy)
	time.Sleep(3 * time.Second)
	waitFor(t, 60*time.Second, "both pods spooling", func() bool { return spoolBatches(t, c) >= 4 })
	restore()
	time.Sleep(1500 * time.Millisecond)
	stop.Store(true)
	wg.Wait()
	ebA.Stop()
	ebB.Stop()
	waitFor(t, 120*time.Second, "the spool to drain and every row in events_shadow", func() bool {
		return spoolBatches(t, c) == 0 && len(chFinalIDs(t, env, site)) >= len(events)
	})
	laneA.Stop()
	laneB.Stop()

	want := idsOf(events)
	if got := pgIDs(t, c, site); !equalStrings(got, want) {
		t.Fatalf("Postgres holds %d of %d events", len(got), len(want))
	}
	if got := chFinalIDs(t, env, site); !equalStrings(got, want) {
		t.Fatalf("events_shadow FINAL holds %d rows for %d events", len(got), len(want))
	}
	if lossCounters() != beforeLoss {
		t.Fatal("a loss counter moved")
	}
}

// recordingInserter records each insert's batch versions, in call order, and delegates.
type recordingInserter struct {
	inner Inserter
	mu    sync.Mutex
	calls [][]uint64
}

func (r *recordingInserter) Insert(ctx context.Context, target string, batches ...*Batch) error {
	vs := make([]uint64, len(batches))
	for i, b := range batches {
		vs[i] = b.Version
	}
	err := r.inner.Insert(ctx, target, batches...)
	if err == nil {
		r.mu.Lock()
		r.calls = append(r.calls, vs)
		r.mu.Unlock()
	}
	return err
}

// TestIngestDrainIsOldestFirst: batches spooled in order drain in that order, two per insert.
//
// Mutation: ORDER BY id DESC in PGSpool.Claim and this fails.
func TestIngestDrainIsOldestFirst(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	w := openWriter(t, env, env.addr)
	spool := NewPGSpool(c.GetDB, "test")
	ctx := context.Background()
	var spooled []uint64
	base := time.Now()
	for i := 0; i < 5; i++ {
		b := NewBatch(rowsOf(newEvents(site, 3)), base.Add(time.Duration(i)*time.Millisecond))
		if err := spool.Put(ctx, TargetShadow, b); err != nil {
			t.Fatalf("spool put: %v", err)
		}
		spooled = append(spooled, b.Version)
	}
	rec := &recordingInserter{inner: w}
	lane := NewLane(TargetShadow, rec, spool, fastLane(LaneConfig{DrainMaxBatches: 2}))
	lane.Start()
	t.Cleanup(lane.Stop)
	waitFor(t, 120*time.Second, "the spool to drain", func() bool { return spoolBatches(t, c) == 0 })
	lane.Stop()

	rec.mu.Lock()
	defer rec.mu.Unlock()
	var order []uint64
	for _, call := range rec.calls {
		if len(call) > 2 {
			t.Fatalf("an insert carried %d batches, DrainMaxBatches is 2", len(call))
		}
		order = append(order, call...)
	}
	if fmt.Sprint(order) != fmt.Sprint(spooled) {
		t.Fatalf("drained in order %v, spooled in order %v", order, spooled)
	}
	if got := chFinalIDs(t, env, site); len(got) != 15 {
		t.Fatalf("FINAL holds %d rows of 15", len(got))
	}
}

// TestIngestDrainKeepsSpooledRowsUntilClickHouseAcknowledges: a drain attempt against an unreachable
// ClickHouse leaves every spooled batch in place; once ClickHouse answers, they all arrive and only
// then leave the spool.
//
// Mutation: acknowledge (delete) the claim before the insert in drainOnce and this fails.
func TestIngestDrainKeepsSpooledRowsUntilClickHouseAcknowledges(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	proxy := startProxy(t, env.addr)
	w := openWriter(t, env, env.addr)
	if err := w.ApplySchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	wp := openWriter(t, env, proxy.addr())
	proxy.down()
	spool := NewPGSpool(c.GetDB, "test")
	for i := 0; i < 3; i++ {
		if err := spool.Put(context.Background(), TargetShadow, NewBatch(rowsOf(newEvents(site, 4)), time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	failures := func() float64 {
		total := 0.0
		for _, k := range []string{"server", "timeout", "network"} {
			total += testutil.ToFloat64(metrics.IngestCHInsertFailures.WithLabelValues(TargetShadow, "drain", k))
		}
		return total
	}
	before := failures()
	lane := NewLane(TargetShadow, wp, spool, fastLane(LaneConfig{}))
	lane.Start()
	t.Cleanup(lane.Stop)
	waitFor(t, 60*time.Second, "a failed drain attempt", func() bool { return failures() > before })
	if n := spoolBatches(t, c); n != 3 {
		t.Fatalf("%d of 3 spooled batches left after a failed drain: a batch left the spool before ClickHouse had it", n)
	}
	if got := chFinalIDs(t, env, site); len(got) != 0 {
		t.Fatalf("%d rows reached ClickHouse through a dead connection", len(got))
	}
	proxy.up()
	waitFor(t, 120*time.Second, "the spool to drain", func() bool { return spoolBatches(t, c) == 0 })
	lane.Stop()
	if got := chFinalIDs(t, env, site); len(got) != 12 {
		t.Fatalf("FINAL holds %d of 12 rows after the drain", len(got))
	}
}

// ackLost performs the real insert, then reports a failure once — the shape of an insert ClickHouse
// wrote whose answer never arrived (a timeout, a reset after the server committed).
type ackLost struct {
	inner   Inserter
	once    sync.Once
	version atomic.Uint64
}

func (a *ackLost) Insert(ctx context.Context, target string, batches ...*Batch) error {
	err := a.inner.Insert(ctx, target, batches...)
	if err != nil {
		return err
	}
	lost := false
	a.once.Do(func() {
		lost = true
		a.version.Store(batches[0].Version)
	})
	if lost {
		return errors.New("test: acknowledgement lost after the insert was written")
	}
	return nil
}

// TestIngestVersionIsAssignedOnceAcrossSpoolAndReplay: an insert ClickHouse wrote but never
// acknowledged is spooled and replayed; the replay carries the version the batch got when it was
// formed, so every id has ONE version in ClickHouse (and FINAL returns it once).
//
// Mutation: assign the version per attempt (in Writer.Insert, or when the drainer replays) and the
// replay writes a second version for every id: this fails.
func TestIngestVersionIsAssignedOnceAcrossSpoolAndReplay(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	w := openWriter(t, env, env.addr)
	al := &ackLost{inner: w}
	eb, lane := startPipeline(t, c, al, LaneConfig{})
	events := newEvents(site, 12)
	enqueueAll(t, eb, events)
	eb.Stop()
	waitFor(t, 120*time.Second, "the replay", func() bool {
		return al.version.Load() != 0 && spoolBatches(t, c) == 0 && inserted("drain") > 0
	})
	lane.Stop()

	if got := chFinalIDs(t, env, site); !equalStrings(got, idsOf(events)) {
		t.Fatalf("FINAL holds %d rows for %d events", len(got), len(events))
	}
	_, versions := chPhysical(t, env, site)
	if versions != 1 {
		t.Fatalf("an id carries %d versions after a replay: the version was not assigned once", versions)
	}
	var v uint64
	if err := env.admin.QueryRow(context.Background(),
		`SELECT any(_version) FROM events_shadow WHERE site_id = ? AND id = ?`, site, events[0].ID).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != al.version.Load() {
		t.Fatalf("stored version %d, the batch was formed with %d", v, al.version.Load())
	}
}

// TestIngestWriterStaysInsideTheProfileCeilingUnderALongDeadline: as the writer identity with its
// production profile (max_execution_time MAX 180), every writer call succeeds from a caller holding a
// 5-minute deadline. clickhouse-go sends a deadline as max_execution_time = remaining + 5 s, which the
// profile refuses before the statement runs (production, 10-10-2026, page_daily).
//
// Mutations: drop chdeadline.Within from ApplySchema or Ping, or hand the caller's context to the
// driver in Insert instead of detaching its deadline, and this fails.
func TestIngestWriterStaysInsideTheProfileCeilingUnderALongDeadline(t *testing.T) {
	env := requireCH(t)
	_, site := pgSetup(t)
	w := openWriter(t, env, env.addr)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := w.Ping(ctx); err != nil {
		t.Fatalf("Ping under a 5-minute deadline: %v", err)
	}
	if err := w.ApplySchema(ctx); err != nil {
		t.Fatalf("ApplySchema under a 5-minute deadline: %v", err)
	}
	if err := w.Insert(ctx, TargetShadow, NewBatch(rowsOf(newEvents(site, 2)), time.Now())); err != nil {
		t.Fatalf("Insert (markers and rows) under a 5-minute deadline: %v", err)
	}
	if err := w.ApplyStateSchema(ctx); err != nil {
		t.Fatalf("ApplyStateSchema under a 5-minute deadline: %v", err)
	}
	now := time.Now()
	if err := w.WriteState(ctx, State{Target: "ceiling-" + site, Pod: "p", AckedThrough: now, Live: false, UpdatedAt: now}); err != nil {
		t.Fatalf("WriteState under a 5-minute deadline: %v", err)
	}
	// And the caller's deadline still ends an insert: a cancelled context fails it.
	dead, deadCancel := context.WithCancel(context.Background())
	deadCancel()
	if err := w.Insert(dead, TargetShadow, NewBatch(rowsOf(newEvents(site, 1)), time.Now())); err == nil {
		t.Fatal("an insert on a cancelled context succeeded: the detached context lost the caller's cancellation")
	}
}

// TestIngestExpiredLeaseIsReclaimedSafely: a drainer that claimed batches and stalled (pod A) keeps
// them from every other claimer while its lease lasts; once the lease expires another pod's drainer
// (B) takes and drains them; when A finally inserts its stale claim too, FINAL still holds every row
// once with one version, and A's delete and release change nothing B did.
//
// Mutations: claim rows whatever their lease (drop the claimed_until condition) and B takes A's live
// claim at once; never re-claim an expired lease (only claimed_until IS NULL) and B never drains: this
// fails either way.
func TestIngestExpiredLeaseIsReclaimedSafely(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	w := openWriter(t, env, env.addr)
	ctx := context.Background()
	spoolA, spoolB := NewPGSpool(c.GetDB, "pod-a"), NewPGSpool(c.GetDB, "pod-b")
	for i := 0; i < 3; i++ {
		if err := spoolA.Put(ctx, TargetShadow, NewBatch(rowsOf(newEvents(site, 4)), time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	claimedA, err := spoolA.Claim(ctx, TargetShadow, "lease-a", 10, 5000, 1500*time.Millisecond)
	if err != nil || len(claimedA) != 3 {
		t.Fatalf("pod A claimed %d batches, err %v; want 3", len(claimedA), err)
	}
	if got, err := spoolB.Claim(ctx, TargetShadow, "lease-b", 10, 5000, time.Minute); err != nil || len(got) != 0 {
		t.Fatalf("pod B claimed %d batches under pod A's live lease (err %v)", len(got), err)
	}
	laneB := NewLane(TargetShadow, w, spoolB, fastLane(LaneConfig{DrainPoll: 200 * time.Millisecond}))
	laneB.Start()
	t.Cleanup(laneB.Stop)
	waitFor(t, 60*time.Second, "pod B to drain the expired claim", func() bool { return spoolBatches(t, c) == 0 })
	laneB.Stop()

	// Pod A wakes up and finishes its stale claim.
	var batches []*Batch
	var ids []int64
	for _, sb := range claimedA {
		batches = append(batches, sb.Batch)
		ids = append(ids, sb.SpoolID)
	}
	if err := w.Insert(ctx, TargetShadow, batches...); err != nil {
		t.Fatalf("pod A's late insert: %v", err)
	}
	if err := spoolA.Delete(ctx, ids); err != nil {
		t.Fatalf("pod A's late delete: %v", err)
	}
	if err := spoolA.Release(ctx, "lease-a", ids); err != nil {
		t.Fatalf("pod A's late release: %v", err)
	}
	if got := chFinalIDs(t, env, site); len(got) != 12 {
		t.Fatalf("FINAL holds %d rows of 12 after a double drain", len(got))
	}
	if _, versions := chPhysical(t, env, site); versions != 1 {
		t.Fatalf("the double drain wrote %d versions per id", versions)
	}
}

// blockingInserter signals when an insert starts and holds it until released, then delegates.
type blockingInserter struct {
	inner   Inserter
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingInserter) Insert(ctx context.Context, target string, batches ...*Batch) error {
	b.once.Do(func() { close(b.started) })
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.inner.Insert(ctx, target, batches...)
}

// TestIngestDrainHoldsNoPostgresTransactionDuringTheInsert: while a drain insert is in flight (held
// open here), no Postgres session of the database is inside a transaction — the claim was committed
// before the ClickHouse call, so a slow ClickHouse pins no connection of the primary pool the
// eventbuffer's flush shares. Then the batches drain normally.
//
// Mutation: run the claim in a transaction that stays open until the delete (the first design) and
// this fails.
func TestIngestDrainHoldsNoPostgresTransactionDuringTheInsert(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	w := openWriter(t, env, env.addr)
	spool := NewPGSpool(c.GetDB, "test")
	for i := 0; i < 2; i++ {
		if err := spool.Put(context.Background(), TargetShadow, NewBatch(rowsOf(newEvents(site, 3)), time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	bi := &blockingInserter{inner: w, started: make(chan struct{}), release: make(chan struct{})}
	lane := NewLane(TargetShadow, bi, spool, fastLane(LaneConfig{}))
	lane.Start()
	t.Cleanup(lane.Stop)
	select {
	case <-bi.started:
	case <-time.After(30 * time.Second):
		t.Fatal("the drainer never started an insert")
	}
	var inTx int
	if err := c.DB().QueryRow(`
		SELECT count(*) FROM pg_stat_activity
		 WHERE datname = current_database() AND pid <> pg_backend_pid()
		   AND state IN ('idle in transaction', 'idle in transaction (aborted)', 'active')
		   AND xact_start IS NOT NULL AND query ILIKE '%ingest_spool%'`).Scan(&inTx); err != nil {
		t.Fatal(err)
	}
	if inTx != 0 {
		t.Fatalf("%d Postgres session(s) hold an open transaction on ingest_spool while the drain insert is in flight", inTx)
	}
	if n := spoolBatches(t, c); n != 2 {
		t.Fatalf("%d of 2 batches spooled during the insert: a batch left the spool before ClickHouse acknowledged it", n)
	}
	close(bi.release)
	waitFor(t, 60*time.Second, "the spool to drain", func() bool { return spoolBatches(t, c) == 0 })
	lane.Stop()
	if got := chFinalIDs(t, env, site); len(got) != 6 {
		t.Fatalf("FINAL holds %d of 6 rows", len(got))
	}
}

// TestIngestStopIsBoundedUnderAHangingClickHouse: the real driver, the real spool, ClickHouse hanging
// (connections accepted, never answered) and a deep queue. Stop returns within its StopTimeout, and
// every submitted row is then spooled or counted lost — none is missing uncounted; once ClickHouse
// is back, the spooled ones drain.
func TestIngestStopIsBoundedUnderAHangingClickHouse(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	proxy := startProxy(t, env.addr)
	w := openWriter(t, env, proxy.addr())
	proxy.hang()
	beforeLost := allLost()
	lane := NewLane(TargetShadow, w, NewPGSpool(c.GetDB, "test"),
		fastLane(LaneConfig{AttemptTimeout: time.Minute, ProbeInterval: time.Minute, StopTimeout: 2 * time.Second, DrainPoll: time.Hour}))
	lane.Start()
	submitted := 0
	var events []*database.Event
	for i := 0; i < 300; i++ {
		batch := newEvents(site, 5)
		events = append(events, batch...)
		lane.Submit(batch)
		submitted += len(batch)
	}
	time.Sleep(300 * time.Millisecond) // the first insert hangs, the rest wait behind it
	start := time.Now()
	lane.Stop()
	took := time.Since(start)
	if took > 3*time.Second {
		t.Fatalf("Stop took %v for a 2 s StopTimeout", took)
	}
	var spooled int
	if err := c.DB().QueryRow(`SELECT COALESCE(sum(row_count), 0) FROM ingest_spool WHERE target = $1`, TargetShadow).Scan(&spooled); err != nil {
		t.Fatal(err)
	}
	lost := int(allLost() - beforeLost)
	// Every row is spooled or counted. The one overlap allowed: a spool write abandoned at the
	// deadline that Postgres completed anyway is counted lost AND spooled (the harmless direction —
	// the row is safe), and the live writer has at most one write in flight: one 5-row batch.
	if spooled+lost < submitted || spooled+lost > submitted+5 {
		t.Fatalf("spooled %d + lost %d = %d for %d submitted rows: rows went missing uncounted (or were counted twice beyond one abandoned batch)",
			spooled, lost, spooled+lost, submitted)
	}
	if spooled == 0 {
		t.Fatal("nothing was spooled: Stop did not use its window")
	}
	t.Logf("Stop took %v: %d rows spooled, %d counted lost", took.Round(time.Millisecond), spooled, lost)

	proxy.up()
	drainer := NewLane(TargetShadow, openWriter(t, env, env.addr), NewPGSpool(c.GetDB, "next-pod"), fastLane(LaneConfig{}))
	drainer.Start()
	t.Cleanup(drainer.Stop)
	waitFor(t, 120*time.Second, "the next pod to drain the spool", func() bool { return spoolBatches(t, c) == 0 })
	drainer.Stop()
	if got := len(chFinalIDs(t, env, site)); got < spooled {
		t.Fatalf("FINAL holds %d rows, %d were spooled", got, spooled)
	}
}

// TestIngestWriterReportsAnAttemptTimeoutAsATimeout: an insert through a hanging ClickHouse ends at
// the caller's deadline, promptly, with an error that is context.DeadlineExceeded (the driver itself
// only says "context canceled" about its detached context), so it is counted as kind=timeout.
//
// Mutation: return the driver's error unwrapped in Writer.Insert and this fails.
func TestIngestWriterReportsAnAttemptTimeoutAsATimeout(t *testing.T) {
	env := requireCH(t)
	_, site := pgSetup(t)
	proxy := startProxy(t, env.addr)
	w := openWriter(t, env, proxy.addr())
	// The schema applied and a pooled connection past its handshake, so what hangs is the insert.
	if err := w.ensureSchema(context.Background(), TargetShadow); err != nil {
		t.Fatal(err)
	}
	proxy.setModeKeep(2) // hang new traffic on the open connection: the insert waits for an answer
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	err := w.Insert(ctx, TargetShadow, NewBatch(rowsOf(newEvents(site, 1)), time.Now()))
	if err == nil {
		t.Fatal("an insert through a hanging ClickHouse succeeded")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the insert returned after %v for a 1 s deadline", d)
	}
	if !errors.Is(err, context.DeadlineExceeded) || errKind(err) != "timeout" {
		t.Fatalf("error %q is kind %s, want a DeadlineExceeded timeout", err, errKind(err))
	}
}
