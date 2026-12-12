// Package ingestch writes accepted events straight into ClickHouse (Phase 4 of the one-transactional /
// one-analytical database programme; design an internal note
// §4A.1, §4A.2, §4A.8).
//
// Step 2 runs it as a SHADOW: the eventbuffer, after its Postgres commit, hands the committed rows to
// a Lane (INGEST_SHADOW=on), which inserts them into pulse.events_shadow. Postgres stays the system of
// record; nothing the lane does can fail or delay the Postgres write (Submit never blocks and never
// returns an error), and a panic inside the lane is recovered there, never reaching the process.
//
// The lane, per pod:
//
//   - forms a Batch at submit time: the rows converted to exactly what Postgres stored (row.go), one
//     _version for all of them (the flush instant in nanoseconds), and a deduplication token;
//   - inserts it, with every batch already queued behind it (async insert, waited for: an
//     acknowledged row is durable);
//   - on any failure, spools it to Postgres ingest_spool with its version and token unchanged;
//   - if the spool write fails too (Postgres down), holds it in memory and retries, bounded;
//   - drains ingest_spool oldest first under a lease — no Postgres transaction or connection held
//     while ClickHouse is called — deleting a spooled batch only after ClickHouse acknowledged it.
//
// Every replay writes the same (site_id, timestamp, id) with the same _version, so `FINAL` returns
// each row once however often a batch is replayed. Every row ends in exactly one of: inserted,
// spooled, or counted lost (pulse_ingest_ch_lost_total) — never silently gone.
//
// Step 3 (§4A.3, §4A.9) adds the freshness signal: with a StateWriter configured, the lane rewrites
// its pod's pulse.ingest_state row about every second — acked_through strictly below the oldest batch
// it formed that ClickHouse has not acknowledged (queued, in flight, held) and below the oldest batch
// in ingest_spool (any pod's) — and on a graceful stop marks the row retired. The writer writes each
// batch's dirty markers before its rows (Writer.Insert).
package ingestch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Inserter is the ClickHouse write a lane drives (*Writer in production).
type Inserter interface {
	Insert(ctx context.Context, target string, batches ...*Batch) error
}

// LaneConfig bounds a lane. Zero values take the defaults.
type LaneConfig struct {
	// Queue is how many submitted batches may wait for the lane (one per eventbuffer flush, ~1/s per
	// pod). Full only if ClickHouse AND the spool hang for about this many seconds.
	Queue int
	// AttemptTimeout bounds one live insert. A healthy async insert answers in ~1 s.
	AttemptTimeout time.Duration
	// ProbeInterval: after a live insert fails, batches go straight to the spool for this long, so a
	// hanging ClickHouse does not cost every batch an AttemptTimeout.
	ProbeInterval time.Duration
	// SpoolTimeout bounds one spool statement (put, delete, release).
	SpoolTimeout time.Duration
	// MaxHeldRows bounds what is held in memory while the spool write fails (Postgres down too).
	MaxHeldRows int
	// RetryBase/RetryMax: the held batches' and the drainer's backoff.
	RetryBase, RetryMax time.Duration
	// DrainPoll is how often an idle drainer looks at the spool (it is also woken by this pod's own
	// spool writes; the poll finds batches another pod spooled).
	DrainPoll time.Duration
	// DrainMaxBatches/DrainMaxRows bound one insert (live or drain: one async-insert entry, one part).
	DrainMaxBatches, DrainMaxRows int
	// DrainAttemptTimeout bounds one drain round: claim and insert.
	DrainAttemptTimeout time.Duration
	// DrainLease is how long a claimed batch is reserved for its drainer. Longer than
	// DrainAttemptTimeout, so a live drain is never overtaken; a drainer that dies leaves its batches
	// to the next claimer after this long.
	DrainLease time.Duration
	// StatsInterval is how often the spool gauges are refreshed.
	StatsInterval time.Duration
	// StopTimeout bounds Stop's writes: whatever is not inserted or spooled when it expires is counted
	// lost (reason shutdown). Stop then writes the retired freshness row (RetireTimeout), so it
	// returns within StopTimeout + RetireTimeout — far inside the pod's terminationGracePeriodSeconds
	// (45 s), together with the eventbuffer's own 3 s.
	StopTimeout time.Duration
	// RetireTimeout bounds the retired row Stop writes last (only with State), on its own clock: the
	// writes before it may have used all of StopTimeout, and the row is still owed — without it the
	// pod's last live row would hold every reader's watermark back for the freshness window.
	RetireTimeout time.Duration

	// State, when set, receives this pod's freshness row (pulse.ingest_state; *Writer in production).
	// Nil: no freshness signal (the step-2 tests' fakes).
	State StateWriter
	// Pod names this lane's ingest_state row (default: the hostname, the pod name in production, so a
	// restarted container replaces its predecessor's row rather than adding one).
	Pod string
	// StateInterval is the longest a live row goes unrewritten (also while idle, so it stays fresh).
	StateInterval time.Duration
	// StateMinGap is the shortest gap between two rows: an acknowledged insert asks for one at once,
	// at most this often.
	StateMinGap time.Duration
	// StateTimeout bounds one state write (the spool read and the ClickHouse insert).
	StateTimeout time.Duration
}

// StateWriter writes a pod's freshness row (Writer.WriteState in production).
type StateWriter interface {
	WriteState(ctx context.Context, st State) error
}

func (c LaneConfig) withDefaults() LaneConfig {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	defInt := func(d *int, v int) {
		if *d <= 0 {
			*d = v
		}
	}
	defInt(&c.Queue, 1024)
	def(&c.AttemptTimeout, 10*time.Second)
	def(&c.ProbeInterval, 5*time.Second)
	def(&c.SpoolTimeout, 5*time.Second)
	defInt(&c.MaxHeldRows, 20_000)
	def(&c.RetryBase, time.Second)
	def(&c.RetryMax, 30*time.Second)
	def(&c.DrainPoll, 5*time.Second)
	defInt(&c.DrainMaxBatches, 50)
	defInt(&c.DrainMaxRows, 5_000)
	def(&c.DrainAttemptTimeout, 20*time.Second)
	def(&c.DrainLease, 3*c.DrainAttemptTimeout)
	if c.DrainLease <= c.DrainAttemptTimeout {
		c.DrainLease = 2 * c.DrainAttemptTimeout
	}
	def(&c.StatsInterval, 10*time.Second)
	def(&c.StopTimeout, 5*time.Second)
	def(&c.RetireTimeout, 2*time.Second)
	def(&c.StateInterval, time.Second)
	def(&c.StateMinGap, 250*time.Millisecond)
	def(&c.StateTimeout, 5*time.Second)
	if c.Pod == "" {
		c.Pod, _ = os.Hostname()
	}
	return c
}

// Lane is one pod's writer for one target table.
type Lane struct {
	target string
	cfg    LaneConfig
	ch     Inserter
	spool  Spool
	now    func() time.Time
	// owner names this lane's spool leases.
	owner string

	mu      sync.RWMutex // guards stopped against Submit's send
	stopped bool
	in      chan *Batch
	// stopping is set when Stop begins: the live writer then spools what is left instead of
	// inserting it (a spool write is milliseconds, an insert ~1 s), so the most is kept in the window.
	stopping atomic.Bool

	// hardCtx is the parent of every live write. It is cancelled when Stop's deadline passes, which
	// ends any write still in flight (bounded calls return at once) and turns every later one into a
	// counted loss.
	hardCtx    context.Context
	hardCancel context.CancelFunc
	// insertCtx (a child of hardCtx) is the parent of every live INSERT; Stop cancels it first, so an
	// insert hanging on ClickHouse is abandoned at once and its group spooled with the rest.
	insertCtx    context.Context
	insertCancel context.CancelFunc
	// drainCtx is the parent of every drain round; Stop cancels it first (spooled batches are safe
	// where they are and the next drainer takes them).
	drainCtx    context.Context
	drainCancel context.CancelFunc

	wake      chan struct{}
	liveDone  chan struct{}
	drainDone chan struct{}

	// pmu guards pending: every batch formed and not yet acknowledged by ClickHouse, spooled, or
	// counted lost. A batch's version is taken under pmu together with its registration, and the
	// freshness computation reads the clock under pmu too, so a batch formed after that reading has a
	// higher version and one formed before it is in pending (or resolved).
	pmu     sync.Mutex
	pending map[*Batch]struct{}

	// The state loop (only with cfg.State): stateCtx is cancelled when Stop begins; lastAcked is the
	// last acked_through written, touched only by the state loop and then by Stop's retire.
	stateCtx    context.Context
	stateCancel context.CancelFunc
	stateWake   chan struct{}
	stateDone   chan struct{}
	lastAcked   time.Time
}

// NewLane builds a lane for target. Start it before the eventbuffer submits; stop it after the
// eventbuffer stopped, so the final flush is written.
func NewLane(target string, ch Inserter, spool Spool, cfg LaneConfig) *Lane {
	cfg = cfg.withDefaults()
	metrics.WarmIngestCH(target)
	hardCtx, hardCancel := context.WithCancel(context.Background())
	insertCtx, insertCancel := context.WithCancel(hardCtx)
	drainCtx, drainCancel := context.WithCancel(context.Background())
	stateCtx, stateCancel := context.WithCancel(hardCtx)
	if cfg.State != nil {
		metrics.WarmIngestState(target)
	}
	return &Lane{
		target:       target,
		cfg:          cfg,
		ch:           ch,
		spool:        spool,
		now:          time.Now,
		owner:        uuid.NewString(),
		in:           make(chan *Batch, cfg.Queue),
		hardCtx:      hardCtx,
		hardCancel:   hardCancel,
		insertCtx:    insertCtx,
		insertCancel: insertCancel,
		drainCtx:     drainCtx,
		drainCancel:  drainCancel,
		wake:         make(chan struct{}, 1),
		liveDone:     make(chan struct{}),
		drainDone:    make(chan struct{}),
		pending:      map[*Batch]struct{}{},
		stateCtx:     stateCtx,
		stateCancel:  stateCancel,
		stateWake:    make(chan struct{}, 1),
		stateDone:    make(chan struct{}),
	}
}

// Start runs the live writer and the drainer.
func (l *Lane) Start() {
	go l.live()
	go l.drain()
	if l.cfg.State != nil {
		go l.stateLoop()
	} else {
		close(l.stateDone)
	}
	slog.Info("ingest ClickHouse lane started", "target", l.target, "pod", l.cfg.Pod, "freshness", l.cfg.State != nil)
}

// Submit hands over the rows of one committed Postgres flush. It never blocks and never fails the
// caller: the batch (version assigned here, once) is queued, or — only if the queue is full or the
// lane has stopped — counted lost. A panic in the conversion is recovered and counted, because the
// caller is the eventbuffer's worker, whose own recovery would discard the batches it holds.
func (l *Lane) Submit(events []*database.Event) {
	if len(events) == 0 {
		return
	}
	var b *Batch
	defer func() {
		if r := recover(); r != nil {
			l.panicked("submit", r)
			if b != nil {
				l.resolve(b) // never left pending: it would hold the freshness signal back for good
			}
			metrics.IngestCHLost.WithLabelValues(l.target, "panic").Add(float64(len(events)))
		}
	}()
	rows := make([]Row, len(events))
	for i, e := range events {
		rows[i] = FromEvent(e)
	}
	l.enqueue(&b, func(now time.Time) *Batch { return NewBatch(rows, now) })
}

// SubmitEngagement is Submit for an engagement lane (TargetEngagement): the event rows one committed
// engagement flush updated in Postgres, each with the measures that flush applied. Same contract:
// never blocks, never fails the caller (the engagement buffer's flush), a panic is recovered and
// counted.
func (l *Lane) SubmitEngagement(touched []database.EngagementTouch) {
	if len(touched) == 0 {
		return
	}
	var b *Batch
	defer func() {
		if r := recover(); r != nil {
			l.panicked("submit", r)
			if b != nil {
				l.resolve(b) // never left pending: it would hold the freshness signal back for good
			}
			metrics.IngestCHLost.WithLabelValues(l.target, "panic").Add(float64(len(touched)))
		}
	}()
	rows := make([]EngagementRow, len(touched))
	for i, t := range touched {
		rows[i] = FromEngagementTouch(t)
	}
	l.enqueue(&b, func(now time.Time) *Batch { return NewEngagementBatch(rows, now) })
}

// enqueue forms the batch (build, at this instant, registered as unacknowledged: form) and queues it
// for the live writer, or counts it lost when the lane has stopped or its queue is full. It never
// blocks. *formed is set as soon as the batch exists, so the caller's panic recovery can resolve it.
func (l *Lane) enqueue(formed **Batch, build func(now time.Time) *Batch) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	b := l.form(build)
	*formed = b
	if l.stopped {
		l.lost(b, "shutdown")
		return
	}
	select {
	case l.in <- b:
	default:
		l.lost(b, "queue_full")
	}
}

// form builds the batch at this instant and registers it as unacknowledged, under pmu (see Lane.pmu).
func (l *Lane) form(build func(now time.Time) *Batch) *Batch {
	l.pmu.Lock()
	defer l.pmu.Unlock()
	b := build(l.now())
	l.pending[b] = struct{}{}
	return b
}

// resolve drops batches from pending: ClickHouse acknowledged them, ingest_spool holds them
// (committed), or they were counted lost.
func (l *Lane) resolve(bs ...*Batch) {
	l.pmu.Lock()
	for _, b := range bs {
		delete(l.pending, b)
	}
	l.pmu.Unlock()
}

// Stop ends the lane within StopTimeout + RetireTimeout, whatever ClickHouse and Postgres do: the
// drainer stops at once (its leased batches go back to the spool, or their leases expire), an insert
// in flight is abandoned, the live writer spools what is queued and held, and when StopTimeout passes
// every write still in flight is abandoned and every batch not inserted or spooled is counted lost.
// Spooled batches stay for the next drainer. Last, with every batch resolved, the retired freshness
// row is written (retire), whether or not the deadline passed.
func (l *Lane) Stop() {
	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		return
	}
	l.stopped = true
	l.stopping.Store(true)
	close(l.in)
	l.mu.Unlock()
	deadline := time.AfterFunc(l.cfg.StopTimeout, l.hardCancel)
	defer deadline.Stop()
	l.stateCancel() // the row stays as last written (fresh, holding back) until retire below
	l.insertCancel()
	l.drainCancel()
	<-l.liveDone
	<-l.drainDone
	<-l.stateDone
	l.retire()
	l.hardCancel()
	slog.Info("ingest ClickHouse lane stopped", "target", l.target)
}

func (l *Lane) lost(b *Batch, reason string) {
	l.resolve(b)
	metrics.IngestCHLost.WithLabelValues(l.target, reason).Add(float64(b.Len()))
	slog.Error("ingest ClickHouse lane: batch lost", "target", l.target, "reason", reason,
		"rows", b.Len(), "version", b.Version)
}

func (l *Lane) panicked(where string, r any) {
	metrics.IngestLanePanics.WithLabelValues(l.target, where).Inc()
	slog.Error("ingest ClickHouse lane: panic recovered", "target", l.target, "in", where,
		"panic", fmt.Sprint(r), "stack", string(debug.Stack()))
}

// bounded runs fn and returns its error, or ctx's as soon as ctx is done — whichever comes first.
// The ClickHouse driver honours a cancelled context only once its handshake is over (that phase is
// bounded by DialTimeout alone), and lib/pq waits for a cancelled statement's answer; neither may hold
// a lane past its deadline. An abandoned fn finishes on its own; its batch is treated as unwritten
// (if it did land after all, a replay writes the same key and version). An error that arrives after
// ctx is done carries ctx's error too, so an attempt timeout is classified as one.
//
// fn runs on its own goroutine, so a panic in it is caught there and RE-RAISED here, where the
// lane's recovery handles it; one raised after fn was abandoned has no caller left, so it is logged
// and counted on the spot (where), never lost.
func (l *Lane) bounded(ctx context.Context, where string, fn func(context.Context) error) error {
	type result struct {
		err      error
		panicked bool
		value    any
	}
	done := make(chan result, 1)
	var abandoned atomic.Bool
	go func() {
		defer func() {
			if r := recover(); r != nil {
				if abandoned.Load() {
					l.panicked(where, r)
					return
				}
				done <- result{panicked: true, value: fmt.Sprintf("%v\n%s", r, debug.Stack())}
			}
		}()
		done <- result{err: fn(ctx)}
	}()
	select {
	case r := <-done:
		if r.panicked {
			panic(r.value)
		}
		if r.err != nil && ctx.Err() != nil && !errors.Is(r.err, ctx.Err()) {
			return fmt.Errorf("%w: %w", ctx.Err(), r.err)
		}
		return r.err
	case <-ctx.Done():
		abandoned.Store(true)
		// fn may have finished (or panicked) at this same instant: take its result if it is there.
		select {
		case r := <-done:
			if r.panicked {
				panic(r.value)
			}
			if r.err == nil {
				return nil
			}
		default:
		}
		return fmt.Errorf("abandoned: %w", ctx.Err())
	}
}

// --- live writer -----------------------------------------------------------------------------------

type liveState struct {
	held       []*Batch
	heldRows   int
	chFailedAt time.Time
	retryAt    time.Time
	backoff    time.Duration
	// inFlight is the group being written; fromHeld says it is the head of held (a retry).
	inFlight []*Batch
	fromHeld bool
}

// live is the lane's writer, restarted in place after a recovered panic until the queue is closed
// and everything is resolved. 🔑 An insert waits for its async-insert flush (~1 s), so one batch per
// insert would cap a pod at one flush a second and let a burst queue up behind it; each insert
// therefore carries every batch already queued (up to the drain bounds), one entry, one part, each
// batch keeping its own version.
func (l *Lane) live() {
	defer close(l.liveDone)
	st := &liveState{}
	for !l.runLive(st) {
	}
}

// runLive returns true once the queue is closed and everything was inserted, spooled or counted.
// On a panic it hands the group in flight to the spool directly (else counts it lost), opens the
// ClickHouse circuit so the next batches are spooled for ProbeInterval, and returns false.
func (l *Lane) runLive(st *liveState) (finished bool) {
	defer func() {
		if r := recover(); r != nil {
			l.panicked("live", r)
			group := st.inFlight
			if st.fromHeld {
				st.held = st.held[len(group):]
				for _, b := range group {
					st.heldRows -= b.Len()
				}
				metrics.IngestHeldRows.WithLabelValues(l.target).Set(float64(st.heldRows))
			}
			st.inFlight, st.fromHeld = nil, false
			for _, b := range group {
				if !l.spoolDirect(b) {
					l.lost(b, "panic")
				}
			}
			st.chFailedAt = l.now()
			finished = false
		}
	}()
	tick := time.NewTicker(l.cfg.RetryBase)
	defer tick.Stop()
	for {
		select {
		case b, ok := <-l.in:
			if !ok {
				l.finish(st)
				return true
			}
			group, closed := l.gather(b)
			st.inFlight = group
			l.ship(st, group)
			st.inFlight = nil
			if closed {
				l.finish(st)
				return true
			}
		case <-tick.C:
			if len(st.held) > 0 && !l.now().Before(st.retryAt) {
				l.retryHeld(st)
			}
		}
	}
}

// spoolDirect writes one batch to the spool, recovering a panic in that path too. False means it is
// not stored.
func (l *Lane) spoolDirect(b *Batch) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			l.panicked("live", r)
			ok = false
		}
	}()
	if l.hardCtx.Err() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(l.hardCtx, l.cfg.SpoolTimeout)
	defer cancel()
	if err := l.bounded(ctx, "live", func(ctx context.Context) error { return l.spool.Put(ctx, l.target, b) }); err != nil {
		metrics.IngestSpoolWriteFailures.WithLabelValues(l.target).Inc()
		return false
	}
	l.resolve(b)
	metrics.EventsSpooled.WithLabelValues(l.target).Add(float64(b.Len()))
	l.wakeDrainer()
	return true
}

func (l *Lane) wakeDrainer() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// gather returns first plus whatever is already queued behind it, within the drain bounds, and
// whether the queue was found closed.
func (l *Lane) gather(first *Batch) ([]*Batch, bool) {
	group, rows := []*Batch{first}, first.Len()
	for len(group) < l.cfg.DrainMaxBatches && rows < l.cfg.DrainMaxRows {
		select {
		case b, ok := <-l.in:
			if !ok {
				return group, true
			}
			group = append(group, b)
			rows += b.Len()
		default:
			return group, false
		}
	}
	return group, false
}

// ship writes new batches: ClickHouse, else the spool, else memory. While anything is held they
// queue behind it, so the held batches keep their order. Past the stop deadline, they are counted.
func (l *Lane) ship(st *liveState, group []*Batch) {
	if len(st.held) > 0 {
		for _, b := range group {
			l.hold(st, b)
		}
		return
	}
	unwritten := l.write(st, group)
	if len(unwritten) == 0 {
		return
	}
	for _, b := range unwritten {
		l.hold(st, b)
	}
	l.failed(st)
}

// write tries ClickHouse with the whole group as one insert (unless a recent failure opened the
// circuit, or the lane is stopping), then spools each batch in order. It returns the batches neither
// took. Every call is bounded by hardCtx, so nothing here outlives Stop's deadline.
func (l *Lane) write(st *liveState, group []*Batch) []*Batch {
	if l.hardCtx.Err() != nil {
		return group
	}
	rows := 0
	for _, b := range group {
		rows += b.Len()
	}
	if !l.stopping.Load() && (st.chFailedAt.IsZero() || l.now().Sub(st.chFailedAt) >= l.cfg.ProbeInterval) {
		ctx, cancel := context.WithTimeout(l.insertCtx, l.cfg.AttemptTimeout)
		err := l.bounded(ctx, "live", func(ctx context.Context) error { return l.ch.Insert(ctx, l.target, group...) })
		cancel()
		if err == nil {
			l.resolve(group...)
			l.wakeState()
			metrics.IngestCHRowsInserted.WithLabelValues(l.target, "live").Add(float64(rows))
			st.chFailedAt = time.Time{}
			return nil
		}
		if !l.stopping.Load() { // an insert Stop abandoned is not a ClickHouse failure
			metrics.IngestCHInsertFailures.WithLabelValues(l.target, "live", errKind(err)).Inc()
		}
		if st.chFailedAt.IsZero() && !l.stopping.Load() {
			slog.Warn("ingest ClickHouse lane: insert failed; spooling until it answers again",
				"target", l.target, "batches", len(group), "rows", rows, "error", err)
		}
		st.chFailedAt = l.now()
	}
	for i, b := range group {
		if l.hardCtx.Err() != nil {
			return group[i:]
		}
		ctx, cancel := context.WithTimeout(l.hardCtx, l.cfg.SpoolTimeout)
		err := l.bounded(ctx, "live", func(ctx context.Context) error { return l.spool.Put(ctx, l.target, b) })
		cancel()
		if err != nil {
			metrics.IngestSpoolWriteFailures.WithLabelValues(l.target).Inc()
			slog.Error("ingest ClickHouse lane: spool write failed; holding the batches in memory",
				"target", l.target, "batches", len(group)-i, "error", err)
			return group[i:]
		}
		l.resolve(b)
		metrics.EventsSpooled.WithLabelValues(l.target).Add(float64(b.Len()))
	}
	l.wakeDrainer()
	return nil
}

func (l *Lane) hold(st *liveState, b *Batch) {
	if l.hardCtx.Err() != nil {
		l.lost(b, "shutdown")
		return
	}
	if st.heldRows+b.Len() > l.cfg.MaxHeldRows {
		l.lost(b, "hold_full")
		return
	}
	st.held = append(st.held, b)
	st.heldRows += b.Len()
	metrics.IngestHeldRows.WithLabelValues(l.target).Set(float64(st.heldRows))
}

func (l *Lane) failed(st *liveState) {
	if st.backoff == 0 {
		st.backoff = l.cfg.RetryBase
	} else {
		st.backoff = min(2*st.backoff, l.cfg.RetryMax)
	}
	st.retryAt = l.now().Add(st.backoff)
}

// retryHeld writes the held batches oldest first, a drain-sized group at a time, stopping at the
// first group neither ClickHouse nor the spool fully takes.
func (l *Lane) retryHeld(st *liveState) {
	for len(st.held) > 0 {
		n, rows := 0, 0
		for n < len(st.held) && n < l.cfg.DrainMaxBatches && (n == 0 || rows+st.held[n].Len() <= l.cfg.DrainMaxRows) {
			rows += st.held[n].Len()
			n++
		}
		group := st.held[:n:n]
		st.inFlight, st.fromHeld = group, true
		unwritten := l.write(st, group)
		st.inFlight, st.fromHeld = nil, false
		written := group[:len(group)-len(unwritten)]
		for _, b := range written {
			st.heldRows -= b.Len()
		}
		st.held = st.held[len(written):]
		metrics.IngestHeldRows.WithLabelValues(l.target).Set(float64(st.heldRows))
		if len(unwritten) > 0 {
			l.failed(st)
			return
		}
	}
	st.held, st.backoff, st.retryAt = nil, 0, time.Time{}
}

// finish runs once the queue is closed and empty: one last pass over what is held (spooled, since the
// lane is stopping), then everything still held is counted lost.
func (l *Lane) finish(st *liveState) {
	l.retryHeld(st)
	for _, b := range st.held {
		l.lost(b, "shutdown")
	}
	st.held, st.heldRows = nil, 0
	metrics.IngestHeldRows.WithLabelValues(l.target).Set(0)
}

// --- drainer ---------------------------------------------------------------------------------------

type drainState struct {
	backoff   time.Duration
	notBefore time.Time
	// claimed is the lease in hand, released after a recovered panic.
	claimed []int64
}

// drain is the spool's drainer, restarted in place after a recovered panic until Stop.
func (l *Lane) drain() {
	defer close(l.drainDone)
	ds := &drainState{}
	for !l.runDrain(ds) {
	}
}

func (l *Lane) runDrain(ds *drainState) (finished bool) {
	defer func() {
		if r := recover(); r != nil {
			l.panicked("drain", r)
			l.release(ds.claimed)
			ds.claimed = nil
			l.drainFailed(ds)
			finished = l.drainCtx.Err() != nil
		}
	}()
	l.publishStats()
	stats := time.NewTicker(l.cfg.StatsInterval)
	defer stats.Stop()
	first := time.Duration(0) // a spool left by a previous pod drains at once
	if wait := ds.notBefore.Sub(l.now()); wait > 0 {
		first = wait // restarted after a panic: keep the backoff
	}
	poll := time.NewTimer(first)
	defer poll.Stop()
	for {
		select {
		case <-l.drainCtx.Done():
			return true
		case <-stats.C:
			l.publishStats()
			continue
		case <-l.wake:
			if l.now().Before(ds.notBefore) {
				continue // backing off; the poll timer fires at notBefore
			}
		case <-poll.C:
		}
		next := l.cfg.DrainPoll
		for {
			n, err := l.drainOnce(ds)
			if err != nil {
				l.drainFailed(ds) // sets notBefore: wakes are ignored until the backoff ends
				next = ds.backoff
				break
			}
			ds.backoff, ds.notBefore = 0, time.Time{}
			if n == 0 || l.drainCtx.Err() != nil {
				break
			}
		}
		if l.drainCtx.Err() != nil {
			return true
		}
		if !poll.Stop() {
			select {
			case <-poll.C:
			default:
			}
		}
		poll.Reset(next)
		l.publishStats()
	}
}

func (l *Lane) drainFailed(ds *drainState) {
	if ds.backoff == 0 {
		ds.backoff = l.cfg.RetryBase
	} else {
		ds.backoff = min(2*ds.backoff, l.cfg.RetryMax)
	}
	ds.notBefore = l.now().Add(ds.backoff)
}

var errUndecodable = errors.New("ingest_spool: no claimed batch could be decoded by this binary")

// drainOnce leases the oldest spooled batches, replays them as one insert with no Postgres
// connection held, and deletes them once ClickHouse has acknowledged it. It returns how many batches
// it drained.
func (l *Lane) drainOnce(ds *drainState) (int, error) {
	ctx, cancel := context.WithTimeout(l.drainCtx, l.cfg.DrainAttemptTimeout)
	defer cancel()
	var claimed []SpooledBatch
	if err := l.bounded(ctx, "drain", func(ctx context.Context) error {
		var err error
		claimed, err = l.spool.Claim(ctx, l.target, l.owner, l.cfg.DrainMaxBatches, l.cfg.DrainMaxRows, l.cfg.DrainLease)
		return err
	}); err != nil {
		// An abandoned claim may still commit its lease; it expires after DrainLease.
		slog.Warn("ingest ClickHouse lane: spool claim failed", "target", l.target, "error", err)
		return 0, err
	}
	if len(claimed) == 0 {
		return 0, nil
	}
	var batches []*Batch
	var ids []int64
	rows := 0
	for _, sb := range claimed {
		if sb.DecodeErr != nil {
			// Left leased: it is claimed again only after DrainLease, so it cannot crowd out the rest.
			slog.Error("ingest ClickHouse lane: spooled batch cannot be read; left spooled", "target", l.target, "error", sb.DecodeErr)
			continue
		}
		batches = append(batches, sb.Batch)
		ids = append(ids, sb.SpoolID)
		rows += sb.Batch.Len()
	}
	if len(batches) == 0 {
		return 0, errUndecodable
	}
	ds.claimed = ids
	if err := l.bounded(ctx, "drain", func(ctx context.Context) error { return l.ch.Insert(ctx, l.target, batches...) }); err != nil {
		metrics.IngestCHInsertFailures.WithLabelValues(l.target, "drain", errKind(err)).Inc()
		l.release(ids)
		ds.claimed = nil
		return 0, fmt.Errorf("drain insert: %w", err)
	}
	ds.claimed = nil
	metrics.IngestCHRowsInserted.WithLabelValues(l.target, "drain").Add(float64(rows))
	// ClickHouse has the rows. A failed delete leaves them spooled; once the lease expires the replay
	// writes the same keys and versions again, and FINAL still returns each once. A context of its
	// own, so an insert that used most of the round's budget does not turn into a needless replay.
	delCtx, delCancel := context.WithTimeout(l.hardCtx, l.cfg.SpoolTimeout)
	defer delCancel()
	if err := l.bounded(delCtx, "drain", func(ctx context.Context) error { return l.spool.Delete(ctx, ids) }); err != nil {
		slog.Warn("ingest ClickHouse lane: drained batches inserted but not deleted; they will be replayed",
			"target", l.target, "batches", len(ids), "error", err)
		return 0, err
	}
	l.wakeState()
	return len(batches), nil
}

// release gives a lease back early; if that fails, the lease simply expires.
func (l *Lane) release(ids []int64) {
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(l.hardCtx, l.cfg.SpoolTimeout)
	defer cancel()
	if err := l.bounded(ctx, "drain", func(ctx context.Context) error { return l.spool.Release(ctx, l.owner, ids) }); err != nil {
		slog.Warn("ingest ClickHouse lane: lease not released; it expires", "target", l.target, "error", err)
	}
}

func (l *Lane) publishStats() {
	ctx, cancel := context.WithTimeout(l.hardCtx, l.cfg.SpoolTimeout)
	defer cancel()
	var st SpoolStats
	if err := l.bounded(ctx, "drain", func(ctx context.Context) error {
		var err error
		st, err = l.spool.Stats(ctx, l.target)
		return err
	}); err != nil {
		slog.Warn("ingest ClickHouse lane: spool stats failed", "target", l.target, "error", err)
		return
	}
	metrics.IngestSpoolDepth.WithLabelValues(l.target).Set(float64(st.Rows))
	metrics.IngestSpoolBatches.WithLabelValues(l.target).Set(float64(st.Batches))
	age := 0.0
	if !st.Oldest.IsZero() {
		age = max(l.now().Sub(st.Oldest).Seconds(), 0)
	}
	metrics.IngestSpoolOldestSeconds.WithLabelValues(l.target).Set(age)
}

// errKind classifies a failed insert for pulse_ingest_ch_insert_failures_total. A timeout first:
// the attempt's own deadline (bounded and Writer.Insert both carry context.DeadlineExceeded into the
// error whatever the driver reported on its way out), then a statement ClickHouse refused, then
// everything else reaching it.
func errKind(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case isServerError(err):
		return "server"
	default:
		return "network"
	}
}

// --- freshness (step 3) ----------------------------------------------------------------------------

func (l *Lane) wakeState() {
	select {
	case l.stateWake <- struct{}{}:
	default:
	}
}

// stateLoop rewrites this pod's ingest_state row every StateInterval, and soon after each
// acknowledged insert or drain (at most every StateMinGap), until Stop begins. A panic is recovered
// and counted (where="state"); the loop carries on.
func (l *Lane) stateLoop() {
	defer close(l.stateDone)
	tick := time.NewTicker(l.cfg.StateInterval)
	defer tick.Stop()
	for {
		l.writeStateOnce()
		gap := time.NewTimer(l.cfg.StateMinGap)
		select {
		case <-l.stateCtx.Done():
			gap.Stop()
			return
		case <-gap.C:
		}
		select {
		case <-l.stateCtx.Done():
			return
		case <-tick.C:
		case <-l.stateWake:
		}
	}
}

func (l *Lane) writeStateOnce() {
	defer func() {
		if r := recover(); r != nil {
			l.panicked("state", r)
		}
	}()
	ctx, cancel := context.WithTimeout(l.stateCtx, l.cfg.StateTimeout)
	defer cancel()
	acked := l.ackedThrough(ctx)
	st := State{Target: l.target, Pod: l.cfg.Pod, AckedThrough: acked, Live: true, UpdatedAt: l.now()}
	if err := l.bounded(ctx, "state", func(ctx context.Context) error { return l.cfg.State.WriteState(ctx, st) }); err != nil {
		if l.stateCtx.Err() == nil {
			metrics.IngestStateWriteFailures.WithLabelValues(l.target).Inc()
			slog.Warn("ingest ClickHouse lane: freshness row not written", "target", l.target, "error", err)
		}
		return
	}
	metrics.IngestWatermark.WithLabelValues(l.target).Set(float64(acked.UnixNano()) / 1e9)
}

// ackedThrough is the instant before which every batch this pod formed, and every spooled batch, has
// been acknowledged by ClickHouse: strictly below the oldest pending version and the oldest spooled
// one, else now.
//
// The local read comes FIRST, the spool read after it: a batch resolved as spooled before the local
// read was committed to ingest_spool before it, so the spool read sees it; one still pending is in
// the local read. If the spool cannot be read, the value never moves past the last one written (and
// is the epoch if nothing was ever written): what another pod spooled is unknown, so nothing newer
// is claimed — the row stays fresh and holds the watermark back, which is the safe direction.
func (l *Lane) ackedThrough(ctx context.Context) time.Time {
	l.pmu.Lock()
	acked := l.now().UTC()
	for b := range l.pending {
		if f := versionFloor(b.Version); f.Before(acked) {
			acked = f
		}
	}
	l.pmu.Unlock()

	var oldest uint64
	err := l.bounded(ctx, "state", func(ctx context.Context) error {
		var err error
		oldest, err = l.spool.OldestVersion(ctx, l.target)
		return err
	})
	switch {
	case err != nil:
		if l.stateCtx.Err() == nil {
			slog.Warn("ingest ClickHouse lane: spool unreadable; freshness held at its last value", "target", l.target, "error", err)
		}
		if l.lastAcked.Before(acked) {
			acked = l.lastAcked
		}
		if acked.IsZero() {
			acked = time.Unix(0, 0).UTC()
		}
	case oldest != 0:
		if f := versionFloor(oldest); f.Before(acked) {
			acked = f
		}
	}
	l.lastAcked = acked
	return acked
}

// versionFloor is the instant just below version v (nanoseconds): a batch of version v is not covered.
func versionFloor(v uint64) time.Time { return time.Unix(0, int64(v)-1).UTC() }

// retire writes the row a graceful stop leaves: live = 0, so readers stop counting this pod at once.
// Its batches are all inserted, spooled (counted through every other pod's row) or counted lost by
// now — also when Stop's deadline passed, which is exactly when the writes were slow and the row
// matters. So it runs on its own bound (RetireTimeout), never on hardCtx: a first version skipped
// the row, silently, whenever the deadline had fired (review finding, 11-10). If it fails, it is
// counted and logged, and the row ages out after the freshness window.
func (l *Lane) retire() {
	if l.cfg.State == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			l.panicked("state", r)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), l.cfg.RetireTimeout)
	defer cancel()
	now := l.now()
	st := State{Target: l.target, Pod: l.cfg.Pod, AckedThrough: now, Live: false, UpdatedAt: now}
	if err := l.bounded(ctx, "state", func(ctx context.Context) error { return l.cfg.State.WriteState(ctx, st) }); err != nil {
		metrics.IngestStateWriteFailures.WithLabelValues(l.target).Inc()
		slog.Warn("ingest ClickHouse lane: retired row not written; the pod's row ages out instead", "target", l.target, "error", err)
	}
}
