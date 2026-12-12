// * Package eventbuffer provides asynchronous, batched event ingestion
// * to handle high-volume writes without blocking HTTP responses
package eventbuffer

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	// * Default batch size - flush when buffer reaches this many events
	defaultBatchSize = 100

	// * Default flush interval - flush at least this often
	defaultFlushInterval = 1 * time.Second

	// * Channel buffer size - how many events can queue up
	defaultChannelBuffer = 5000

	// * Deadline for the final flush during shutdown. Must fit inside Nomad's
	// * kill grace period (kill_timeout, 5s default) or the process is
	// * SIGKILLed mid-flush and the batch is lost anyway.
	shutdownFlushTimeout = 3 * time.Second

	// * PULSE-353: a batch the database refused for a TRANSIENT reason (no connection, a
	// * primary shutting down, a standby reached mid-failover) is held and retried instead of
	// * discarded. maxRetryEvents bounds what is held (~10 minutes of one pod's ingest at the
	// * 07-10-2026 rate of ~36 events/s, plus the 5,000-deep channel in front of it).
	maxRetryEvents   = 20_000
	retryBackoffBase = 1 * time.Second
	retryBackoffMax  = 30 * time.Second

	// * Bound on one flush attempt, so a connection that hangs (rather than being refused)
	// * cannot stall the worker indefinitely while the channel fills. A retry after a timeout
	// * cannot duplicate rows: the INSERT is ON CONFLICT (id, timestamp) DO NOTHING.
	flushAttemptTimeout = 30 * time.Second
)

// flushOutcome is what flushBatch did with a batch.
type flushOutcome int

const (
	flushed       flushOutcome = iota // committed (individual rows may still have failed)
	flushRetry                        // nothing persisted, for a transient reason: hold and retry
	flushRejected                     // nothing persisted, for a reason a retry would repeat: lost
)

// * EventBuffer provides asynchronous event ingestion with batching
type EventBuffer struct {
	db            *database.Client
	alerter       *alerts.Alerter
	eventsChan    chan *database.Event
	batchSize     int
	flushInterval time.Duration
	wg            sync.WaitGroup
	dropped       atomic.Int64

	// retryBase is the first wait after a failed flush (doubling to retryBackoffMax); tests
	// shorten it.
	retryBase time.Duration
	// maxRetry bounds the held events; tests shorten it.
	maxRetry int
	// beginTx opens the flush transaction; nil means the database's own. A test replaces it to
	// make the database refuse a number of attempts.
	beginTx func(ctx context.Context) (*sql.Tx, error)

	// shadow, when set (INGEST_SHADOW=on), receives the rows of every committed flush AFTER the
	// commit (Phase 4 step 2: internal/ingestch writes them to pulse.events_shadow). Postgres stays
	// the system of record: Submit never blocks and returns nothing, so the shadow can neither fail
	// nor delay this write.
	shadow ShadowSink

	// target, when set (INGEST_TARGET=clickhouse, Phase 4 step 7: the cut), REPLACES the Postgres
	// write: every flushed batch is handed to it (internal/ingestch's lane for pulse.events), and
	// Postgres `events` receives nothing. ClickHouse is then the system of record; the lane writes the
	// batch, spools it through Postgres ingest_spool while ClickHouse cannot take it, or holds it in
	// memory while neither can (design §4A.1, §4A.8). keys, when set, records each handed-over
	// event's key in Redis first, so an engagement beacon resolves without a ClickHouse read.
	target ShadowSink
	keys   EventKeySink

	// accepted, when set, counts every event Enqueue accepts (Phase 4 step 3: internal/ingestch's
	// AcceptedCounter, Postgres ingest_accepted_daily), independently of where the event is written,
	// so the hourly drift check can find a loss anywhere after acceptance.
	accepted AcceptedSink
}

// AcceptedSink counts an accepted event. Accepted must return at once (it increments in memory).
type AcceptedSink interface {
	Accepted(event *database.Event)
}

// SetAccepted installs the accepted counter. Call before Start.
func (eb *EventBuffer) SetAccepted(a AcceptedSink) { eb.accepted = a }

// ShadowSink receives the rows the flush committed to Postgres. Submit must return at once and must
// not fail the caller (ingestch.Lane queues the batch and spools it on any ClickHouse failure).
type ShadowSink interface {
	Submit(events []*database.Event)
}

// SetShadow installs the shadow sink. Call before Start.
func (eb *EventBuffer) SetShadow(s ShadowSink) { eb.shadow = s }

// EventKeySink records the keys of events handed to ClickHouse (ingestch.EventKeyCache). PutEvents
// must be bounded and must not fail the caller.
type EventKeySink interface {
	PutEvents(ctx context.Context, events []*database.Event)
}

// SetClickHouseTarget makes ClickHouse the system of record (INGEST_TARGET=clickhouse): every flush
// hands its batch to target instead of writing Postgres `events`. keys may be nil. Call before Start,
// and never together with SetShadow (the shadow is a copy of what Postgres committed, and after the
// cut Postgres commits nothing; config refuses INGEST_SHADOW=on with INGEST_TARGET=clickhouse).
func (eb *EventBuffer) SetClickHouseTarget(target ShadowSink, keys EventKeySink) {
	eb.target, eb.keys = target, keys
}

// * New creates a new event buffer
func New(db *database.Client, alerter *alerts.Alerter) *EventBuffer {
	return &EventBuffer{
		db:            db,
		alerter:       alerter,
		eventsChan:    make(chan *database.Event, defaultChannelBuffer),
		batchSize:     defaultBatchSize,
		flushInterval: defaultFlushInterval,
		retryBase:     retryBackoffBase,
		maxRetry:      maxRetryEvents,
	}
}

// * Start begins the event batching worker
func (eb *EventBuffer) Start() {
	eb.wg.Add(1)
	go eb.batchWorker()
	slog.Info("event buffer started")
}

// * Stop gracefully shuts down the event buffer, flushing remaining events.
// * Closing the channel is the ONLY stop signal: the worker drains whatever is
// * still queued and flushes the final batch on its own shutdown context. A
// * separate cancel here would race the drain — cancelling before the final
// * flush is exactly what used to fail every deploy-time flush with
// * "context canceled" and drop the batch.
func (eb *EventBuffer) Stop() {
	slog.Info("event buffer stopping")
	close(eb.eventsChan)
	eb.wg.Wait()
	slog.Info("event buffer stopped")
}

// * TryDequeueForTest removes one queued event without writing it, or reports false
// * when the queue is empty. It exists so a test can drive the REAL asynchronous
// * path — a buffer that is never Start()ed enqueues normally and drains to nothing,
// * which is the unflushed window the identity-anchor cache exists to cover. Without
// * it the only testable path was the synchronous one, which production never uses.
func (eb *EventBuffer) TryDequeueForTest() (*database.Event, bool) {
	select {
	case e := <-eb.eventsChan:
		return e, true
	default:
		return nil, false
	}
}

// * Enqueue adds an event to the buffer for async writing
// * Returns immediately without waiting for database write
// * Returns false if buffer is full (backpressure)
func (eb *EventBuffer) Enqueue(event *database.Event) bool {
	select {
	case eb.eventsChan <- event:
		metrics.EventsEnqueued.Inc()
		// * Counted only once accepted (the caller answers "queued"); a refused event is not, and
		// * test traffic (dropped before the INSERT) is skipped by the counter itself.
		if eb.accepted != nil {
			eb.accepted.Accepted(event)
		}
		return true
	default:
		// * Buffer is full - apply backpressure
		//
		// The "Event buffer overflow" email was removed 04-08-2026, replaced by
		// PulseEventsDropped on the counter incremented immediately below — same call
		// site, same condition, verified 1:1. This is also the one alert that was NOT
		// under-covered: three Grafana-managed rules carried the identical expression in
		// two groups with three different `for:` windows, so one drop paged four times in
		// total. It is now one rule, in a file.
		//
		// This Fire() was on the synchronous HTTP ingest path with no goroutine and
		// context.Background(), so under sustained overload every dropped event also
		// attempted a mail-relay round trip while holding the request — the failure mode
		// made itself worse.
		eb.dropped.Add(1)
		metrics.EventsDropped.Inc()
		return false
	}
}

// * batchWorker processes events in batches
func (eb *EventBuffer) batchWorker() {
	defer eb.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("event buffer panic recovered in batch worker, restarting", "panic", r)
			eb.wg.Add(1)
			go eb.batchWorker()
		}
	}()

	batch := make([]*database.Event, 0, eb.batchSize)
	ticker := time.NewTicker(eb.flushInterval)
	defer ticker.Stop()

	statsTicker := time.NewTicker(30 * time.Second)
	defer statsTicker.Stop()

	// * PULSE-353: events from batches the database refused for a transient reason, waiting to
	// * be written again. While anything is held, new batches queue behind it (no attempt each)
	// * until the backoff expires; the ticker then drains the held events oldest first and stops
	// * at the first failure.
	var held []*database.Event
	var retryAt time.Time
	var backoff time.Duration

	hold := func(b []*database.Event) {
		if len(held)+len(b) > eb.maxRetry {
			metrics.EventsLost.WithLabelValues("retry_full").Add(float64(len(b)))
			eb.dropped.Add(int64(len(b)))
			slog.Error("event buffer retry queue full; batch lost", "batch", len(b), "held", len(held))
			return
		}
		held = append(held, b...)
		metrics.EventRetryQueueEvents.Set(float64(len(held)))
	}
	failed := func() {
		if backoff == 0 {
			backoff = eb.retryBase
		} else {
			backoff = min(2*backoff, retryBackoffMax)
		}
		retryAt = time.Now().Add(backoff)
	}
	// attempt writes b (one batch) unless the database is in backoff; returns false when b was
	// held instead of written.
	attempt := func(ctx context.Context, b []*database.Event) bool {
		switch eb.flushBatch(ctx, b) {
		case flushRetry:
			hold(b)
			failed()
			return false
		case flushRejected:
			metrics.EventsLost.WithLabelValues("rejected").Add(float64(len(b)))
			eb.dropped.Add(int64(len(b)))
		}
		return true
	}
	flush := func(b []*database.Event) {
		if len(held) > 0 {
			hold(b) // the database is failing: queue behind what is already held
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), flushAttemptTimeout)
		defer cancel()
		attempt(ctx, b)
	}
	// drainHeld retries the held events in batchSize chunks until one fails or all are written.
	drainHeld := func(ctx context.Context) {
		for len(held) > 0 {
			n := min(eb.batchSize, len(held))
			chunk := held[:n:n]
			held = held[n:]
			if !attempt(ctx, chunk) {
				// attempt re-held the chunk at the END; keep oldest-first order instead.
				held = append(chunk, held[:len(held)-n]...)
				metrics.EventRetryQueueEvents.Set(float64(len(held)))
				return
			}
			metrics.EventRetryQueueEvents.Set(float64(len(held)))
		}
		backoff, retryAt = 0, time.Time{}
		held = nil
		metrics.EventRetryQueueEvents.Set(0)
	}

	for {
		select {
		case event, ok := <-eb.eventsChan:
			if !ok {
				// * Channel closed (shutdown): everything queued has been
				// * drained into batches by now. Flush the final batch and anything
				// * held on ONE fresh bounded context — never one tied to the shutdown
				// * signal itself. Whatever still cannot be written is lost, and counted.
				ctx, cancel := context.WithTimeout(context.Background(), shutdownFlushTimeout)
				if len(batch) > 0 {
					if len(held) > 0 {
						hold(batch)
					} else {
						attempt(ctx, batch)
					}
				}
				drainHeld(ctx)
				cancel()
				if len(held) > 0 {
					metrics.EventsLost.WithLabelValues("shutdown").Add(float64(len(held)))
					eb.dropped.Add(int64(len(held)))
					slog.Error("event buffer stopped with events unwritten", "lost", len(held))
				}
				return
			}
			batch = append(batch, event)
			if len(batch) >= eb.batchSize {
				flush(batch)
				batch = make([]*database.Event, 0, eb.batchSize)
			}

		case <-ticker.C:
			if len(held) > 0 && !time.Now().Before(retryAt) {
				ctx, cancel := context.WithTimeout(context.Background(), flushAttemptTimeout)
				drainHeld(ctx)
				cancel()
			}
			// * Periodic flush even if batch isn't full
			if len(batch) > 0 {
				flush(batch)
				batch = make([]*database.Event, 0, eb.batchSize)
			}

		case <-statsTicker.C:
			// * Log buffer health metrics
			dropped := eb.dropped.Load()
			queued := len(eb.eventsChan)
			capacity := cap(eb.eventsChan)
			metrics.EventBufferQueueDepth.Set(float64(queued))
			if dropped > 0 || queued > capacity/2 || len(held) > 0 {
				slog.Warn("event buffer stats",
					"dropped_total", dropped,
					"queued", queued,
					"capacity", capacity,
					"utilization_pct", queued*100/capacity,
					"held_for_retry", len(held),
				)
			}
		}
	}
}

// isTransient reports whether a flush error is one a later attempt can get past: the database
// was unreachable, shutting down, or answered from a standby — not a statement the database
// will reject again (bad data, a missing partition). Unknown errors are NOT transient, so a
// poison batch can never be retried forever.
func isTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		switch pqErr.Code.Class() {
		case "08", // connection exception
			"53", // insufficient resources (too many connections, out of memory)
			"57", // operator intervention: admin/crash shutdown, cannot connect now
			"40": // transaction rollback: serialization failure, deadlock
			return true
		}
		// read_only_sql_transaction: the pool reached a standby, or a primary being demoted.
		return pqErr.Code == "25006"
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

// * flushBatch writes a batch of events to the database and reports what happened to it:
// * flushed, flushRetry (nothing persisted, transient — the caller holds and retries it) or
// * flushRejected (nothing persisted, and a retry would fail the same way).
func (eb *EventBuffer) flushBatch(ctx context.Context, batch []*database.Event) flushOutcome {
	if len(batch) == 0 {
		return flushed
	}

	// * Write-time test-traffic exclusion (the last line of defense): synthetic
	// * verification/E2E events are dropped HERE, before the INSERT, so they can
	// * never reach the dataset that staging shares with production — even if a
	// * test event slips into the buffer via any code path. Site-activity
	// * telemetry is likewise not recorded for dropped test events.
	batch = eb.dropTestEvents(batch)
	if len(batch) == 0 {
		return flushed
	}
	ctx, span := otel.Tracer("pulse").Start(ctx, "eventbuffer.FlushBatch")
	defer span.End()
	span.SetAttributes(attribute.Int("batch_size", len(batch)))

	flushStart := time.Now()
	metrics.EventBufferBatchSize.Observe(float64(len(batch)))

	// * Phase 4 step 7 — THE CUT. ClickHouse is the system of record: the batch goes to the lane
	// * (pulse.events), never to Postgres. The keys go to Redis first (an engagement beacon for one of
	// * these events can arrive before the lane's insert is acknowledged), then the lane takes the
	// * batch: Submit never blocks and never fails, and from here the lane owns every row (inserted,
	// * spooled, held, or counted lost in pulse_ingest_ch_lost_total{target="events"}). The
	// * install-health touch still runs: it is a Postgres `sites` write, not an event write.
	if eb.target != nil {
		if eb.keys != nil {
			eb.keys.PutEvents(ctx, batch)
		}
		eb.target.Submit(batch)
		metrics.EventBufferFlushDuration.Observe(time.Since(flushStart).Seconds())
		metrics.EventsFlushed.WithLabelValues("success").Add(float64(len(batch)))
		eb.touchSiteActivity(ctx, batch)
		return flushed
	}

	// * Use a transaction for atomic batch insert
	begin := eb.beginTx
	if begin == nil {
		begin = func(ctx context.Context) (*sql.Tx, error) { return eb.db.GetDB().BeginTx(ctx, nil) }
	}
	tx, err := begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		slog.Error("event buffer failed to begin transaction", "error", err, "batchSize", len(batch))
		// Whole-batch loss: nothing was attempted. Counted before the early return —
		// every path out of flushBatch that discards a batch must move this counter.
		metrics.EventFlushFailures.WithLabelValues("begin").Inc()
		eb.alerter.Fire(alerts.Alert{
			Type:     alerts.DBConnectionFailed,
			Severity: alerts.Critical,
			Title:    "Event buffer database error",
			Details:  fmt.Sprintf("Failed to write event batch: %v", err),
		})
		return outcomeFor(err)
	}
	defer tx.Rollback()

	// * Prepare the insert statement.
	//
	// * The column list is generated from the event-column registry (internal/database/
	// * eventcols.go), so it cannot drift from the argument list below or from the synchronous
	// * writer. This is THE path that lost raw_referrer for four months and still loses revenue:
	// * a column missing from a hand-written INSERT produces no error, no log line and no
	// * failing test, so the loss is invisible until someone queries the column and finds NULLs.
	stmt, err := tx.PrepareContext(ctx,
		database.EventInsertSQL("events", nil, database.OwnerIngest)+"\n\t\tON CONFLICT (id, timestamp) DO NOTHING")
	if err != nil {
		slog.Error("event buffer failed to prepare statement", "error", err, "batchSize", len(batch))
		// Whole-batch loss with NO alert and NO metric before 04-08-2026 — this path logged
		// and returned silently, losing up to batchSize events invisibly. It is strictly the
		// worst of the three loss paths and was the one nothing watched.
		metrics.EventFlushFailures.WithLabelValues("prepare").Inc()
		return outcomeFor(err)
	}
	defer stmt.Close()

	// * Insert all events in the batch, tracking failures for alerting. committed collects the rows
	// * whose INSERT succeeded, for the shadow (a rejected row is not in Postgres, so it must not be
	// * in the shadow either).
	var failedCount int
	var committed []*database.Event
	if eb.shadow != nil {
		committed = make([]*database.Event, 0, len(batch))
	}
	for _, event := range batch {
		_, err := stmt.ExecContext(ctx, database.EventBindArgs(event, nil, database.OwnerIngest)...)
		if err != nil {
			if isTransient(err) {
				// * The connection or the server went away mid-batch: the transaction is gone
				// * and nothing of it will commit. Hold the whole batch for a retry rather than
				// * failing every remaining row against a dead connection.
				slog.Error("event buffer lost its connection mid-batch; holding the batch for retry",
					"eventID", event.ID, "error", err, "batchSize", len(batch))
				metrics.EventFlushFailures.WithLabelValues("insert").Inc()
				return flushRetry
			}
			failedCount++
			slog.Error("event buffer failed to insert event", "eventID", event.ID, "error", err)
			// * Continue with other events in batch — partial success is better than total failure
			continue
		}
		if eb.shadow != nil {
			committed = append(committed, event)
		}
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		slog.Error("event buffer failed to commit batch", "error", err, "batchSize", len(batch))
		// Whole-batch loss: every row inserted, then the commit was rejected and all of it
		// rolled back. Note this returns BEFORE the EventsFlushed accounting below, which is
		// why EventsFlushed{status="failed"} never saw this case either.
		metrics.EventFlushFailures.WithLabelValues("commit").Inc()
		eb.alerter.Fire(alerts.Alert{
			Type:     alerts.DBConnectionFailed,
			Severity: alerts.Critical,
			Title:    "Event buffer database error",
			Details:  fmt.Sprintf("Failed to commit event batch (%d events): %v", len(batch), err),
		})
		// * A commit that failed because a row was rejected (the transaction aborted) would fail
		// * again; one that lost its connection may be retried — whether it committed or not,
		// * ON CONFLICT DO NOTHING keeps a retry from storing anything twice.
		if failedCount > 0 {
			return flushRejected
		}
		return outcomeFor(err)
	}

	// Partial-batch loss: the transaction committed but individual rows were rejected.
	// The email here was removed 04-08-2026 and replaced by PulseEventFlushRowFailures on
	// pulse_events_flushed_total{status="failed"}, recorded just below.
	//
	// That cell had to be PRE-WARMED before the rule could ship: a live query found it
	// absent in production while {status="success"} existed, because a CounterVec cell is
	// created lazily on first use — so the rule would have matched nothing and been
	// permanently silent. See internal/metrics/pulse_metrics.go init().
	if failedCount > 0 {
		eb.dropped.Add(int64(failedCount))
		slog.Warn("event buffer batch committed with failures",
			"total", len(batch), "failed", failedCount, "succeeded", len(batch)-failedCount)
	}

	metrics.EventBufferFlushDuration.Observe(time.Since(flushStart).Seconds())
	metrics.EventsFlushed.WithLabelValues("success").Add(float64(len(batch) - failedCount))
	if failedCount > 0 {
		metrics.EventsFlushed.WithLabelValues("failed").Add(float64(failedCount))
	}
	slog.Debug("event buffer flushed", "count", len(batch), "failed", failedCount)

	// * Phase 4 step 2: the committed rows go to the ClickHouse shadow only now, after the commit —
	// * never before (a row Postgres refused or rolled back must not appear there) and never on the
	// * write's critical path (Submit queues and returns).
	if eb.shadow != nil {
		eb.shadow.Submit(committed)
	}

	// * Install-health telemetry — best-effort, AFTER the events are safely
	// * committed. One batched UPDATE touching one row per active site in this
	// * flush (never per event). A failure here must never affect event
	// * persistence, so it is logged and swallowed.
	eb.touchSiteActivity(ctx, batch)
	return flushed
}

func outcomeFor(err error) flushOutcome {
	if isTransient(err) {
		return flushRetry
	}
	return flushRejected
}

// * touchSiteActivity records first_event_at/last_event_at for the distinct
// * sites in a flushed batch. Called once per flush off the event-insert path.
func (eb *EventBuffer) touchSiteActivity(ctx context.Context, batch []*database.Event) {
	seen := make(map[string]struct{}, len(batch))
	siteIDs := make([]string, 0, len(batch))
	for _, event := range batch {
		if event.SiteID == "" {
			continue
		}
		if _, ok := seen[event.SiteID]; ok {
			continue
		}
		seen[event.SiteID] = struct{}{}
		siteIDs = append(siteIDs, event.SiteID)
	}
	if len(siteIDs) == 0 {
		return
	}
	if err := eb.db.TouchSitesActivity(ctx, siteIDs, time.Now().UTC()); err != nil {
		slog.Warn("event buffer failed to record site activity",
			"error", err, "sites", len(siteIDs))
	}
}

// * dropTestEvents removes IsTest events from a batch before persistence and
// * records how many were dropped. Returns the batch of real events (which may
// * be the same slice if none were test). Order is preserved for the survivors.
func (eb *EventBuffer) dropTestEvents(batch []*database.Event) []*database.Event {
	// Fast path: the common case is zero test events (test mode is off in prod).
	hasTest := false
	for _, e := range batch {
		if e.IsTest {
			hasTest = true
			break
		}
	}
	if !hasTest {
		return batch
	}
	kept := batch[:0:0] // new backing array so we don't mutate the caller's slice contents
	var dropped int
	for _, e := range batch {
		if e.IsTest {
			dropped++
			continue
		}
		kept = append(kept, e)
	}
	if dropped > 0 {
		metrics.TestEventsDropped.Add(float64(dropped))
		slog.Info("event buffer dropped test traffic before persistence", "dropped", dropped)
	}
	return kept
}

// * RefuseIfFull reports whether the buffer has no room at this moment, and when it has none counts the event its
// * caller is about to refuse exactly as a refused Enqueue does (the dropped count and pulse_events_dropped), so the
// * alert on dropped events reads both the same.
// *
// * For a caller that would do something it cannot take back for an event it then could not queue: ingest stamps a
// * site's first visit before it enqueues the event (api.CreateEventHandler), and asks here first, so that through
// * a time without room no site is stamped for an event that is turned away. It narrows, it does not reserve: room
// * that is here now can be gone when Enqueue comes.
func (eb *EventBuffer) RefuseIfFull() bool {
	if len(eb.eventsChan) < cap(eb.eventsChan) {
		return false
	}
	eb.dropped.Add(1)
	metrics.EventsDropped.Inc()
	return true
}

// * Stats returns current buffer statistics
func (eb *EventBuffer) Stats() (queued int, capacity int, dropped int64) {
	return len(eb.eventsChan), cap(eb.eventsChan), eb.dropped.Load()
}
