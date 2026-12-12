// Package engagementbuffer applies engagement beacons (POST /engagement, /metrics) to Postgres
// through an in-memory buffer that survives a database outage, instead of one UPDATE inside each
// request (PULSE-351, pulse-backend#1087).
//
// Before this, a beacon that met an unavailable primary was answered 500 and lost — the tracker
// does not retry: 584 lost in the 01-10-2026 failover, 1,739 in the 07-10 15:25 failover, 12,722
// in the 07-10 18:33 switchover. Event ingest never lost much in the same windows because it was
// already buffered (internal/eventbuffer).
//
// 🔑 Why buffering is safe for this data: every measure is monotonic on the client and the row is
// only ever written with GREATEST (database.UpdateEventMetrics' comment), so beacons for the same
// event merge in memory into the one update that writing each in turn would have produced
// (database.EngagementUpdate.Merge), and re-applying an update after a failed attempt changes
// nothing. A failed flush therefore keeps its updates and retries them; nothing is dropped
// unless the buffer is full, an event never appears, or the process is stopping.
//
// What it costs: an update reaches the row up to FlushInterval later, and a pod killed without
// a graceful stop loses what it held (a graceful stop flushes, bounded by StopTimeout).
//
// THE DUAL WRITE (Phase 4 step 4, INGEST_ENGAGEMENT=on; an internal note
// §4A.4, §4A.10): with a Sink set, every committed batch ALSO hands the rows its Postgres UPDATE
// touched — each row's own (site_id, timestamp, id) and the merged update applied to it — to the
// sink, which inserts them into pulse.event_engagement (internal/ingestch's engagement lane). The
// Postgres UPDATE stays, unchanged and first: it is what every reader reads until the cut, and the
// sink is handed only what Postgres committed. The sink never blocks and never fails the flush.
package engagementbuffer

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Applier is the write the buffer drives — *database.Client in production.
type Applier interface {
	ApplyEngagementBatch(ctx context.Context, batch []database.EngagementUpdate) (applied, quarantined int, missing []string, err error)
}

// TouchApplier is an Applier that also reports every row it updated. The dual write needs it
// (*database.Client implements it).
type TouchApplier interface {
	ApplyEngagementBatchTouched(ctx context.Context, batch []database.EngagementUpdate) (applied, quarantined int, missing []string, touched []database.EngagementTouch, err error)
}

// Sink takes the rows of one committed batch — internal/ingestch.Lane (target event_engagement) in
// production. It must not block.
type Sink interface {
	SubmitEngagement(touched []database.EngagementTouch)
}

// Config bounds the buffer. Zero values take the defaults below.
type Config struct {
	// FlushInterval is how often due updates are written.
	FlushInterval time.Duration
	// BatchSize is the most updates one statement carries.
	BatchSize int
	// MaxEntries bounds memory: distinct events held at once. ~40 beacons/s in production
	// (07-10-2026) is ~144k per hour of outage before merging; an entry is ~200 bytes.
	MaxEntries int
	// MissingGrace is how long an update whose event row does not exist yet keeps being retried,
	// counted from the first write that found the row missing.
	// The pageview INSERT goes through the ingest buffer (1 s flush), so the first beacon can
	// arrive before its row exists; an id the ingest path answered but never stored (a dedup
	// drop, a retired event) never appears and is dropped after this.
	MissingGrace time.Duration
	// MissingRetryEvery spaces the retries of a missing event.
	MissingRetryEvery time.Duration
	// MaxBackoff caps the wait between attempts after a failed flush.
	MaxBackoff time.Duration
	// StopTimeout bounds the final flush in Stop.
	StopTimeout time.Duration
}

const (
	defaultFlushInterval     = time.Second
	defaultBatchSize         = 500
	defaultMaxEntries        = 200_000
	defaultMissingGrace      = 30 * time.Second
	defaultMissingRetryEvery = 5 * time.Second
	defaultMaxBackoff        = 15 * time.Second
	defaultStopTimeout       = 5 * time.Second
)

func (c Config) withDefaults() Config {
	if c.FlushInterval <= 0 {
		c.FlushInterval = defaultFlushInterval
	}
	if c.BatchSize <= 0 {
		c.BatchSize = defaultBatchSize
	}
	if c.MaxEntries <= 0 {
		c.MaxEntries = defaultMaxEntries
	}
	if c.MissingGrace <= 0 {
		c.MissingGrace = defaultMissingGrace
	}
	if c.MissingRetryEvery <= 0 {
		c.MissingRetryEvery = defaultMissingRetryEvery
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = defaultMaxBackoff
	}
	if c.StopTimeout <= 0 {
		c.StopTimeout = defaultStopTimeout
	}
	return c
}

type entry struct {
	update      database.EngagementUpdate
	firstSeen   time.Time
	nextAttempt time.Time
	// missingSince is when a write first found no row for this event (zero until then). The
	// grace runs from HERE, not from firstSeen: after an outage the pageview itself may still be
	// in the ingest buffer's retry queue (PULSE-353), and a beacon held through that outage must
	// not be dropped the moment the database comes back.
	missingSince time.Time
}

// Buffer holds engagement updates by event id until they are written.
type Buffer struct {
	db  Applier
	cfg Config
	now func() time.Time

	mu      sync.Mutex
	entries map[string]*entry
	backoff time.Duration // after a failed flush; 0 when healthy
	holdTil time.Time     // no flush attempt before this (backoff)

	flushMu sync.Mutex // one flush at a time (the loop, FlushNow, Stop)
	stop    chan struct{}
	done    chan struct{}

	// sink and touchDB are set together by SetSink, before Start.
	sink    Sink
	touchDB TouchApplier
}

// SetSink turns the dual write on: every committed batch's touched rows also go to sink. The
// buffer's Applier must report them (TouchApplier). Call before Start.
func (b *Buffer) SetSink(sink Sink) error {
	ta, ok := b.db.(TouchApplier)
	if !ok {
		return errors.New("engagementbuffer: the dual write needs an Applier that reports the rows it updated")
	}
	b.sink, b.touchDB = sink, ta
	return nil
}

// New returns a stopped buffer; call Start.
func New(db Applier, cfg Config) *Buffer {
	return &Buffer{
		db:      db,
		cfg:     cfg.withDefaults(),
		now:     time.Now,
		entries: make(map[string]*entry),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
}

// Start runs the flush loop until Stop.
func (b *Buffer) Start() {
	go b.loop()
	slog.Info("engagement buffer started", "flush_interval", b.cfg.FlushInterval.String(),
		"batch_size", b.cfg.BatchSize, "max_entries", b.cfg.MaxEntries)
}

// Enqueue merges u into the buffer. It returns false — and counts the beacon as dropped — only
// when the buffer already holds MaxEntries other events. u.EventID must be canonical (the
// handler passes uuid.Parse(...).String()), so two spellings of one id share an entry.
func (b *Buffer) Enqueue(u database.EngagementUpdate) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if e, ok := b.entries[u.EventID]; ok {
		e.update.Merge(u)
		metrics.EngagementUpdates.WithLabelValues("merged").Inc()
		return true
	}
	if len(b.entries) >= b.cfg.MaxEntries {
		metrics.EngagementUpdates.WithLabelValues("dropped_full").Inc()
		return false
	}
	now := b.now()
	b.entries[u.EventID] = &entry{update: u, firstSeen: now, nextAttempt: now}
	metrics.EngagementBufferEntries.Set(float64(len(b.entries)))
	metrics.EngagementUpdates.WithLabelValues("accepted").Inc()
	return true
}

// Len is the number of events currently held.
func (b *Buffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.entries)
}

func (b *Buffer) loop() {
	defer close(b.done)
	t := time.NewTicker(b.cfg.FlushInterval)
	defer t.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-t.C:
			b.flushDue(context.Background(), false)
		}
	}
}

// FlushNow writes every held update now, ignoring retry schedules and backoff, and returns the
// first error. For tests and Stop.
func (b *Buffer) FlushNow(ctx context.Context) error {
	return b.flushDue(ctx, true)
}

// Stop ends the loop and makes one final flush of everything held, bounded by StopTimeout.
// Whatever that cannot write is counted as dropped_shutdown.
func (b *Buffer) Stop() {
	close(b.stop)
	<-b.done
	ctx, cancel := context.WithTimeout(context.Background(), b.cfg.StopTimeout)
	defer cancel()
	err := b.FlushNow(ctx)
	b.mu.Lock()
	left := len(b.entries)
	b.entries = make(map[string]*entry)
	b.mu.Unlock()
	metrics.EngagementBufferEntries.Set(0)
	if left > 0 {
		metrics.EngagementUpdates.WithLabelValues("dropped_shutdown").Add(float64(left))
		slog.Error("engagement buffer stopped with updates unwritten", "unwritten", left, "error", err)
		return
	}
	slog.Info("engagement buffer stopped")
}

// flushDue takes the due entries out of the map, writes them in batches, and puts back what must
// be retried, merging with anything that arrived for the same events meanwhile. all=true takes
// every entry regardless of schedule or backoff.
func (b *Buffer) flushDue(ctx context.Context, all bool) (firstErr error) {
	b.flushMu.Lock()
	defer b.flushMu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("engagement buffer flush panicked", "panic", r)
		}
	}()

	now := b.now()
	b.mu.Lock()
	if !all && now.Before(b.holdTil) {
		b.mu.Unlock()
		return nil
	}
	due := make([]*entry, 0, len(b.entries))
	for id, e := range b.entries {
		if all || !now.Before(e.nextAttempt) {
			due = append(due, e)
			delete(b.entries, id)
		}
	}
	b.mu.Unlock()
	if len(due) == 0 {
		return nil
	}
	// Sorted by id: every pod writes overlapping events in the same order, so two pods' batches
	// queue on each other's row locks instead of deadlocking.
	sort.Slice(due, func(i, j int) bool { return due[i].update.EventID < due[j].update.EventID })

	var retry []*entry
	failed := false
	for lo := 0; lo < len(due); lo += b.cfg.BatchSize {
		chunk := due[lo:min(lo+b.cfg.BatchSize, len(due))]
		if failed {
			retry = append(retry, chunk...)
			continue
		}
		batch := make([]database.EngagementUpdate, len(chunk))
		for i, e := range chunk {
			batch[i] = e.update
		}
		start := time.Now()
		var (
			applied, quarantined int
			missing              []string
			touched              []database.EngagementTouch
			err                  error
		)
		if b.sink != nil {
			applied, quarantined, missing, touched, err = b.touchDB.ApplyEngagementBatchTouched(ctx, batch)
		} else {
			applied, quarantined, missing, err = b.db.ApplyEngagementBatch(ctx, batch)
		}
		metrics.EngagementFlushSeconds.Observe(time.Since(start).Seconds())
		if err != nil {
			// Keep every update and stop this pass: the database is the likely cause, and the
			// next attempt waits out the backoff. GREATEST makes the retry harmless.
			metrics.EngagementFlushFailures.Inc()
			if firstErr == nil {
				firstErr = err
			}
			slog.Error("engagement buffer flush failed; updates kept for retry", "error", err, "batch", len(batch))
			retry = append(retry, chunk...)
			failed = true
			continue
		}
		metrics.EngagementUpdates.WithLabelValues("applied").Add(float64(applied))
		metrics.EngagementUpdates.WithLabelValues("applied_quarantined").Add(float64(quarantined))
		if b.sink != nil {
			// Committed: hand ClickHouse exactly what Postgres applied, row by row.
			b.sink.SubmitEngagement(touched)
		}
		if len(missing) > 0 {
			gone := make(map[string]bool, len(missing))
			for _, id := range missing {
				gone[id] = true
			}
			for _, e := range chunk {
				if !gone[e.update.EventID] {
					continue
				}
				if e.missingSince.IsZero() {
					e.missingSince = now
				}
				if now.Sub(e.missingSince) >= b.cfg.MissingGrace {
					metrics.EngagementUpdates.WithLabelValues("not_found").Inc()
					continue
				}
				e.nextAttempt = now.Add(b.cfg.MissingRetryEvery)
				retry = append(retry, e)
			}
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if failed {
		if b.backoff == 0 {
			b.backoff = b.cfg.FlushInterval
		} else {
			b.backoff = min(2*b.backoff, b.cfg.MaxBackoff)
		}
		b.holdTil = now.Add(b.backoff)
	} else {
		b.backoff, b.holdTil = 0, time.Time{}
	}
	for _, e := range retry {
		if cur, ok := b.entries[e.update.EventID]; ok {
			// A beacon for this event arrived while the flush ran: one entry, both values, the
			// earliest firstSeen (the grace runs from the first beacon), the sooner attempt.
			cur.update.Merge(e.update)
			if e.firstSeen.Before(cur.firstSeen) {
				cur.firstSeen = e.firstSeen
			}
			if !e.missingSince.IsZero() && (cur.missingSince.IsZero() || e.missingSince.Before(cur.missingSince)) {
				cur.missingSince = e.missingSince
			}
			continue
		}
		if len(b.entries) >= b.cfg.MaxEntries {
			metrics.EngagementUpdates.WithLabelValues("dropped_full").Inc()
			continue
		}
		b.entries[e.update.EventID] = e
	}
	metrics.EngagementBufferEntries.Set(float64(len(b.entries)))
	return firstErr
}
