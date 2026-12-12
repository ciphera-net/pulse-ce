package ingestch

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The accepted counter (design §4A.3, §4A.9): how many events the ingest buffer accepted, per site and
// UTC day, counted where the request is answered "queued" and kept in Postgres ingest_accepted_daily
// (migration 237) — independent of every ClickHouse write, so the drift check (drift.go) can compare
// it with what the target table holds and find a loss anywhere on the way.
//
// Per pod, aggregated in memory and ADDED to the table every FlushInterval (an upsert that adds, never
// one that sets: two pods count the same site-day). A pod that crashes loses at most its last
// interval of counts, which the check reports as "ClickHouse has more" — the harmless direction.
//
// 🔑 EXACTLY ONCE. An additive upsert is not idempotent: a flush Postgres committed but whose answer
// never reached the pod (a connection cut between the commit and the reply; database/sql re-sending
// the statement on a fresh connection after lib/pq reported a bad one) would be added twice on retry,
// and the drift check would read the inflated count as a loss (PulseIngestDriftLoss). So each process
// is a writer (a random id) and numbers its flushes 1, 2, 3…; a flush that failed is retried AS IS —
// same number, same counts, nothing merged into it — before the next is formed; and the store adds a
// flush only in the statement that raises the writer's last applied number above it
// (ingest_accepted_writers). A retry of an applied flush therefore adds nothing.

// AcceptedCount is one (site, day) increment.
type AcceptedCount struct {
	SiteID string
	Day    time.Time // UTC midnight
	N      int64
}

// AcceptedFlush is one flush: Writer's Seq-th, never changed once formed.
type AcceptedFlush struct {
	Writer string // the counting process (a UUID)
	Seq    int64  // 1, 2, 3… per writer; a retry carries the same number
	Counts []AcceptedCount
}

// AcceptedStore adds flushes to the durable counter.
type AcceptedStore interface {
	// AddAccepted adds f's counts exactly once per (Writer, Seq). applied is false when that flush was
	// already applied (a retry of one whose answer was lost): nothing is added again.
	AddAccepted(ctx context.Context, f AcceptedFlush) (applied bool, err error)
}

// acceptedPruner is a store that can forget writers long gone (PGAcceptedStore).
type acceptedPruner interface {
	PruneWriters(ctx context.Context, idle time.Duration) (int64, error)
}

// AcceptedWriterRetention is how long a writer's last flush number is kept after its last flush. A
// retry arrives within one flush interval of Postgres answering again; 30 days is far beyond any.
const AcceptedWriterRetention = 30 * 24 * time.Hour

// AcceptedCounter is one pod's in-memory aggregation and its flusher.
type AcceptedCounter struct {
	store    AcceptedStore
	interval time.Duration
	timeout  time.Duration
	writer   string

	mu     sync.Mutex
	counts map[acceptedKey]int64

	// fmu serialises flushes; seq is the number of the last flush formed, pending the flush formed and
	// not yet known applied (retried as is by the next Flush).
	fmu     sync.Mutex
	seq     int64
	pending *AcceptedFlush

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

type acceptedKey struct {
	site string
	day  int64 // Unix seconds of the UTC midnight
}

// DefaultAcceptedFlushInterval is how often a pod adds its counts to Postgres (§4A.3: 10 s).
const DefaultAcceptedFlushInterval = 10 * time.Second

// NewAcceptedCounter builds a counter flushing to store every interval (0: the default), as a new
// writer.
func NewAcceptedCounter(store AcceptedStore, interval time.Duration) *AcceptedCounter {
	if interval <= 0 {
		interval = DefaultAcceptedFlushInterval
	}
	return &AcceptedCounter{
		store:    store,
		interval: interval,
		timeout:  5 * time.Second,
		writer:   uuid.NewString(),
		counts:   map[acceptedKey]int64{},
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// Accepted counts one event the buffer accepted. The day is the UTC date of the timestamp Postgres
// and ClickHouse store (rounded to the microsecond as Postgres rounds it: pgMicros), so an event at
// 23:59:59.9999996 is counted on the day ClickHouse files it under. Test traffic is never persisted
// (the buffer drops it before the INSERT) and is not counted; neither is an event whose site id is
// not a UUID (the INSERT would refuse it, and one bad key must not poison every flush).
func (c *AcceptedCounter) Accepted(e *database.Event) {
	if e == nil || e.IsTest {
		return
	}
	if _, err := uuid.Parse(e.SiteID); err != nil {
		return
	}
	day := time.UnixMicro(pgMicros(e.Timestamp)).UTC().Truncate(24 * time.Hour)
	c.mu.Lock()
	c.counts[acceptedKey{e.SiteID, day.Unix()}]++
	c.mu.Unlock()
}

// Start runs the flusher.
func (c *AcceptedCounter) Start() { go c.run() }

// Stop flushes what is counted (bounded) and ends the flusher. Call after the buffer has stopped
// accepting events. Idempotent. Counts the last flush could not store are logged, never silently
// dropped (the drift check reads them as "ClickHouse has more").
func (c *AcceptedCounter) Stop() {
	c.stopOnce.Do(func() { close(c.stop) })
	<-c.done
}

func (c *AcceptedCounter) run() {
	defer close(c.done)
	c.prune()
	tick := time.NewTicker(c.interval)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			c.Flush()
		case <-c.stop:
			c.Flush()
			if n := c.unflushed(); n > 0 {
				slog.Warn("ingest accepted counter: stopping with counts Postgres did not take; the drift check reads them as rows ClickHouse has beyond the count",
					"events", n, "writer", c.writer)
			}
			return
		}
	}
}

// prune deletes writers that have not flushed for AcceptedWriterRetention (bounded, best effort: a
// failure costs a few bytes, and is logged).
func (c *AcceptedCounter) prune() {
	p, ok := c.store.(acceptedPruner)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	if n, err := p.PruneWriters(ctx, AcceptedWriterRetention); err != nil {
		slog.Warn("ingest accepted counter: idle writers not pruned", "error", err)
	} else if n > 0 {
		slog.Info("ingest accepted counter: idle writers pruned", "writers", n)
	}
}

// Flush stores what is counted. A flush that failed is retried first, exactly as formed (its answer
// may have been lost after Postgres applied it); until it is stored, newer counts wait in memory and
// go in the next flush. Nothing is lost while the process lives, and nothing is added twice.
func (c *AcceptedCounter) Flush() {
	c.fmu.Lock()
	defer c.fmu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("ingest accepted counter: panic recovered in flush", "panic", fmt.Sprint(r))
		}
	}()
	if c.pending != nil {
		if !c.send(c.pending) {
			return
		}
		c.pending = nil
	}
	c.mu.Lock()
	held := c.counts
	c.counts = map[acceptedKey]int64{}
	c.mu.Unlock()
	if len(held) == 0 {
		return
	}
	f := &AcceptedFlush{Writer: c.writer, Counts: make([]AcceptedCount, 0, len(held))}
	for k, n := range held {
		f.Counts = append(f.Counts, AcceptedCount{SiteID: k.site, Day: time.Unix(k.day, 0).UTC(), N: n})
	}
	c.seq++
	f.Seq = c.seq
	c.pending = f
	if c.send(f) {
		c.pending = nil
	}
}

// send stores f, reporting whether it is now stored (applied by this call or an earlier one).
func (c *AcceptedCounter) send(f *AcceptedFlush) bool {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	applied, err := c.store.AddAccepted(ctx, *f)
	if err != nil {
		metrics.IngestAcceptedFlushFailures.Inc()
		slog.Warn("ingest accepted counter: flush failed; retried as is by the next one", "seq", f.Seq, "keys", len(f.Counts), "error", err)
		return false
	}
	if !applied {
		slog.Info("ingest accepted counter: a retried flush had already been applied; not added again", "seq", f.Seq, "keys", len(f.Counts))
	}
	return true
}

// unflushed is how many counted events are not stored: the pending flush's and those still held.
func (c *AcceptedCounter) unflushed() int64 {
	c.fmu.Lock()
	defer c.fmu.Unlock()
	var n int64
	if c.pending != nil {
		for _, cnt := range c.pending.Counts {
			n += cnt.N
		}
	}
	c.mu.Lock()
	for _, v := range c.counts {
		n += v
	}
	c.mu.Unlock()
	return n
}

// PGAcceptedStore is ingest_accepted_daily and ingest_accepted_writers (migration 237).
type PGAcceptedStore struct{ pool Pool }

// NewPGAcceptedStore returns the store on pool (the primary), resolved per call.
func NewPGAcceptedStore(pool Pool) *PGAcceptedStore { return &PGAcceptedStore{pool: pool} }

// AddAccepted adds a flush in ONE statement, exactly once. 🔑 The writer's row is raised to f.Seq in a
// data-modifying CTE that returns a row only if f.Seq is above the number it held; the counts are
// added only if it returned one. One statement is one transaction, so a retry — by the counter, or by
// database/sql on a fresh connection — finds the number already raised and adds nothing. ADDITIVE:
// `accepted = accepted + EXCLUDED.accepted`, every pod adds its own increments to the same rows. Rows
// are written in (site, day) order, so two pods flushing overlapping keys lock them in the same order
// and never deadlock (each writer's own row is touched only by that writer).
func (s *PGAcceptedStore) AddAccepted(ctx context.Context, f AcceptedFlush) (bool, error) {
	if len(f.Counts) == 0 {
		return false, fmt.Errorf("ingest_accepted_daily: add: an empty flush (writer %s, seq %d)", f.Writer, f.Seq)
	}
	if f.Seq <= 0 {
		return false, fmt.Errorf("ingest_accepted_daily: add: seq %d is not positive", f.Seq)
	}
	sorted := append([]AcceptedCount(nil), f.Counts...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].SiteID != sorted[j].SiteID {
			return sorted[i].SiteID < sorted[j].SiteID
		}
		return sorted[i].Day.Before(sorted[j].Day)
	})
	sites := make([]string, len(sorted))
	days := make([]string, len(sorted))
	ns := make([]int64, len(sorted))
	for i, c := range sorted {
		sites[i], days[i], ns[i] = c.SiteID, c.Day.UTC().Format("2006-01-02"), c.N
	}
	res, err := s.pool().ExecContext(ctx, `
		WITH w AS (
		     INSERT INTO ingest_accepted_writers AS w (writer, last_seq, updated_at)
		     VALUES ($4::uuid, $5, now())
		     ON CONFLICT (writer) DO UPDATE
		        SET last_seq = EXCLUDED.last_seq, updated_at = now()
		      WHERE w.last_seq < EXCLUDED.last_seq
		     RETURNING 1)
		INSERT INTO ingest_accepted_daily AS a (site_id, day, accepted)
		SELECT u.site_id, u.day, u.n
		  FROM unnest($1::uuid[], $2::date[], $3::bigint[]) WITH ORDINALITY AS u(site_id, day, n, ord)
		 WHERE EXISTS (SELECT 1 FROM w)
		 ORDER BY u.ord
		ON CONFLICT (site_id, day) DO UPDATE
		   SET accepted = a.accepted + EXCLUDED.accepted, updated_at = now()`,
		pq.Array(sites), pq.Array(days), pq.Array(ns), f.Writer, f.Seq)
	if err != nil {
		return false, fmt.Errorf("ingest_accepted_daily: add: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("ingest_accepted_daily: add: rows affected: %w", err)
	}
	return n > 0, nil
}

// PruneWriters deletes the writers that have not flushed for idle.
func (s *PGAcceptedStore) PruneWriters(ctx context.Context, idle time.Duration) (int64, error) {
	res, err := s.pool().ExecContext(ctx,
		`DELETE FROM ingest_accepted_writers WHERE updated_at < now() - $1 * interval '1 second'`, int64(idle/time.Second))
	if err != nil {
		return 0, fmt.Errorf("ingest_accepted_writers: prune: %w", err)
	}
	return res.RowsAffected()
}
