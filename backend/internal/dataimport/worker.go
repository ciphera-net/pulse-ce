package dataimport

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

const (
	// tickInterval is how often the worker looks for work.
	tickInterval = 10 * time.Second
	// tickBudget is how long one tick may keep STARTING steps. A step already in flight
	// finishes; the lock is renewed underneath it.
	tickBudget = 40 * time.Second
	// lockTTL is the worker lock's TTL, renewed every lockTTL/3 while a tick runs.
	lockTTL  = 60 * time.Second
	lockName = "dataimport:worker"

	// maxInFlight is the fairness rule's estate-wide cap (§3.3); the per-organization cap of
	// one lives in ListDueDataImports.
	maxInFlight = 3
	// maxConsecutiveFailures transient failures in a row end the import as source_unavailable,
	// with its cursor and rows kept.
	maxConsecutiveFailures = 10
	backoffMin             = 10 * time.Second
	backoffMax             = 10 * time.Minute
	// maxWait caps a pause a source asks for: a daily quota resets within a day, so anything
	// longer is a bug in the adapter, not a reason to park an import for a year.
	maxWait = 25 * time.Hour
	// deferFor parks an import the worker cannot run (no adapter, unreadable plan). It is an
	// operator problem, not the customer's, so it never counts toward failure; the stuck
	// alert names it once it has gone database.DataImportStallAfter without progressing.
	deferFor = time.Hour
	// stepTimeout bounds one FetchStep call.
	stepTimeout = 2 * time.Minute
	// purgeMinSlice is the least time a tick gives the purge of cancelled imports' rows, so a
	// worker saturated by imports still makes deletion progress.
	purgeMinSlice = 10 * time.Second
	// revokeMinSlice is the same floor for draining the revocation queue.
	revokeMinSlice   = 10 * time.Second
	expirySweepBatch = 50
	// abandonSweepBatch bounds the abandoned uploads failed per tick; the rest wait for the next.
	abandonSweepBatch = 50
)

// Worker drives every import through its plan (design §3.3). One instance runs in every
// replica; a named Redis lock lets exactly one of them work at a time.
//
// 🔑 IT RUNS WHETHER OR NOT THE data-import-disabled KILL SWITCH IS ENGAGED. The switch decides only
// whether it steps imports (and purges cancelled ones' rows), and it is asked once per tick. The
// credential hygiene — expiring abandoned connects, draining the revocation queue — the
// abandoned-upload sweep and the health gauges run regardless: engaging the switch must not strand a
// live credential or leave a walked-away upload holding its site's one import slot, and the stuck
// alert must be able to see imports that stop being run because the switch is engaged. The switch
// fails open: until Unleash has answered once, imports are stepped.
//
// 🔴 IT NEVER STEPS AN UPLOAD (design §3.12b M2-b). The customer's browser pushes an upload's
// batches; ListDueDataImports never returns one, and no upload source has a pull adapter.
//
// 🔑 THE LOCK IS THE AGGREGATOR'S SHAPE, NOT RunExclusive. RunExclusive's callback gets no
// owner token, so it cannot Extend (distributed/exclusive.go). This worker does Acquire, a
// background renewal every lockTTL/3, then Release — and stops starting steps the moment a
// renewal fails, because another replica may by then hold the lock.
type Worker struct {
	db       *database.Client
	lock     *distributed.Lock
	registry *Registry
	revoker  *Revoker
	key      string
	// flags carries the data-import-disabled kill switch (see stepping).
	flags features.Flags
	// lastStepping is what the previous tick decided, so a change is logged once and not every ten
	// seconds. Nil before the first tick. Only the worker's own goroutine touches it.
	lastStepping *bool
	// notifier is M13's inline producer (notify.go); nil sends nothing.
	notifier *Notifier

	interval    time.Duration
	budget      time.Duration
	lockTTL     time.Duration
	stepTimeout time.Duration
	now         func() time.Time
}

// NewWorker returns a worker. A nil lock is single-instance mode (tests, redis-less
// development), the convention every other worker follows. flags carries the
// data-import-disabled kill switch and is required: a worker that could not be paused is worse than
// a server that does not start.
func NewWorker(db *database.Client, lock *distributed.Lock, registry *Registry, encryptionKey string, flags features.Flags) *Worker {
	if flags == nil {
		panic("dataimport: NewWorker needs the feature flags that carry " + features.DataImportDisabled)
	}
	return &Worker{
		db:          db,
		lock:        lock,
		registry:    registry,
		revoker:     NewRevoker(db, encryptionKey, registry),
		key:         encryptionKey,
		flags:       flags,
		interval:    tickInterval,
		budget:      tickBudget,
		lockTTL:     lockTTL,
		stepTimeout: stepTimeout,
		now:         time.Now,
	}
}

// WithNotifier gives the worker M13's producer, which it calls after each terminal transition
// that commits (design §3.10c M13-c). Without one it notifies nobody.
func (w *Worker) WithNotifier(n *Notifier) *Worker {
	w.notifier = n
	return w
}

// Start runs the worker until ctx ends.
func (w *Worker) Start(ctx context.Context) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	slog.Info("data import worker started", "component", "dataimport", "interval", w.interval,
		"kill_switch", features.DataImportDisabled, "sources", w.registry.Sources())

	w.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			slog.Info("data import worker stopped", "component", "dataimport")
			return
		case <-ticker.C:
			w.tick(ctx)
		}
	}
}

// tick refreshes the gauges (every replica) and, holding the lock, does one budget's work.
//
// 🔑 AN IDLE TICK TAKES NO LOCK. The lock logs every acquire, release and miss at INFO; at a
// ten-second cadence on two replicas that was ~26,000 lines a day of nothing (measured on
// staging, 26-09-2026). The gate is one indexed query, so work that appears is still picked up
// within one interval.
func (w *Worker) tick(ctx context.Context) {
	w.refreshGauges(ctx)

	// * Asked once, so the gate below and the work agree about this tick.
	stepping := w.stepping()
	if !w.workDue(ctx, stepping) {
		return
	}

	if w.lock == nil {
		w.runOnce(ctx, stepping)
		return
	}
	owner, err := w.lock.Acquire(ctx, lockName, w.lockTTL)
	if err != nil {
		slog.Error("data import: failed to acquire the worker lock", "component", "dataimport", "error", err)
		return
	}
	if owner == "" {
		slog.Debug("data import: another instance holds the worker lock", "component", "dataimport")
		return
	}

	workCtx, stopWork := context.WithCancel(ctx)
	defer stopWork()
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		t := time.NewTicker(w.lockTTL / 3)
		defer t.Stop()
		for {
			select {
			case <-workCtx.Done():
				return
			case <-t.C:
				if err := w.lock.Extend(workCtx, lockName, owner, w.lockTTL); err != nil {
					if workCtx.Err() != nil {
						return
					}
					// * Another replica may hold it now. Stop starting steps; an apply in flight is
					// * cancelled and rolls back, and the cursor guard refuses anything stale.
					slog.Error("data import: lost the worker lock; stopping this tick",
						"component", "dataimport", "error", err)
					stopWork()
					return
				}
			}
		}
	}()

	w.runOnce(workCtx, stepping)

	stopWork()
	<-renewed
	// * Released on a fresh context: at shutdown ctx is already cancelled, and a lock left to
	// * expire silences the other replica for a whole TTL for no reason.
	releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.lock.Release(releaseCtx, lockName, owner); err != nil {
		slog.Error("data import: failed to release the worker lock", "component", "dataimport", "error", err)
	}
}

// stepping says whether this tick may step imports and purge cancelled ones' rows: the
// data-import-disabled kill switch is not engaged. It fails OPEN, so a pod whose Unleash has not
// answered yet keeps the imports moving. A change is logged once.
func (w *Worker) stepping() bool {
	on := !w.flags.Disabled(features.DataImportDisabled, features.FailOpen)
	if w.lastStepping == nil || *w.lastStepping != on {
		if on {
			slog.Info("data import worker: stepping imports", "component", "dataimport")
		} else {
			slog.Warn("data import worker: not stepping imports, the data-import-disabled kill switch is engaged; "+
				"revocations, expiry and gauges still run", "component", "dataimport")
		}
		w.lastStepping = &on
	}
	return on
}

// runOnce is one tick's work: expire abandoned connects, fail abandoned uploads, step the due
// imports, revoke what the queue holds, then delete a share of cancelled imports' rows. With
// stepping false (the kill switch is engaged), only the two sweeps and the revocations.
func (w *Worker) runOnce(ctx context.Context, stepping bool) {
	deadline := w.now().Add(w.budget)

	w.sweepExpired(ctx)
	w.sweepAbandonedUploads(ctx)

	if stepping {
		w.stepDue(ctx, deadline)
	}

	w.revoker.Drain(ctx, w.sliceUntil(deadline, revokeMinSlice))

	if stepping {
		w.purgeCancelled(ctx, w.sliceUntil(deadline, purgeMinSlice))
	}
}

// sliceUntil is the end of a tick's next share of work: the tick's deadline, or `floor` from
// now when the imports have used the budget up.
func (w *Worker) sliceUntil(deadline time.Time, floor time.Duration) time.Time {
	if f := w.now().Add(floor); f.After(deadline) {
		return f
	}
	return deadline
}

// stepDue steps the imports due now, under the fairness rule, until the tick's deadline.
func (w *Worker) stepDue(ctx context.Context, deadline time.Time) {
	due, err := w.db.ListDueDataImports(ctx, maxInFlight)
	if err != nil {
		slog.Error("data import: failed to list due imports", "component", "dataimport", "error", err)
	}
	var wg sync.WaitGroup
	for _, imp := range due {
		wg.Add(1)
		go func(imp *database.DataImport) {
			defer wg.Done()
			w.runImport(ctx, deadline, imp)
		}(imp)
	}
	wg.Wait()
}

// runImport steps one import until it finishes, pauses, fails, or the tick's budget runs out.
func (w *Worker) runImport(ctx context.Context, deadline time.Time, imp *database.DataImport) {
	if sourceid.IsUploadKind(imp.Kind) {
		// * ListDueDataImports never returns an upload; reaching here is a bug in that query. Touch
		// * nothing: deferring it would write status 'waiting' onto an import the browser is pushing.
		slog.Error("data import: the worker was handed an upload; leaving it to the browser",
			"component", "dataimport", "import_id", imp.ID, "source", imp.Source)
		return
	}
	adapter, ok := w.registry.Get(imp.Source)
	if !ok {
		w.deferImport(ctx, imp, "no adapter is registered for its source")
		return
	}
	steps, err := DecodeSteps(imp.Plan)
	if err != nil || len(steps) == 0 || imp.StepsTotal == nil || *imp.StepsTotal != len(steps) {
		w.deferImport(ctx, imp, "its plan is missing or unreadable")
		return
	}

	var credential []byte
	if adapter.Kind().holdsCredential() {
		if len(imp.EncryptedCredential) == 0 {
			w.fail(ctx, imp, CodeReconnectRequired, errors.New("no credential stored"))
			return
		}
		credential, err = openCredential(w.key, imp.EncryptedCredential)
		if err != nil {
			// * The GSC precedent: a credential that cannot be decrypted can only be replaced by
			// * reconnecting. The error names the cipher, never the bytes.
			w.fail(ctx, imp, CodeReconnectRequired, err)
			return
		}
	}

	job := Job{
		ImportID:   imp.ID,
		SiteID:     imp.SiteID,
		Options:    imp.SourceOptions,
		Flags:      imp.Flags,
		Credential: credential,
	}
	if imp.SourcePropertyID != nil {
		job.PropertyID = *imp.SourcePropertyID
	}
	if imp.SourceTimezone != nil {
		job.SourceTimezone = *imp.SourceTimezone
	}

	cursor := database.DataImportCursor{Step: imp.CursorStep, Offset: imp.CursorOffset}
	attempts := imp.Attempts
	for {
		if cursor.Step >= len(steps) {
			w.finish(ctx, imp)
			return
		}
		if ctx.Err() != nil || !w.now().Before(deadline) {
			return
		}
		step := steps[cursor.Step]

		stepCtx, cancel := context.WithTimeout(ctx, w.stepTimeout)
		res, err := adapter.FetchStep(stepCtx, job, step, cursor.Offset)
		cancel()
		if err == nil && res == nil {
			err = errors.New("the adapter returned neither rows nor an error")
		}
		if err == nil && len(res.Split) == 0 && !res.Exhausted && res.Returned <= 0 {
			// * A page that consumed nothing and did not finish the step would be fetched again,
			// * forever. It is an adapter bug; count it as a failure so it ends.
			err = errors.New("the adapter returned an empty page without finishing the step")
		}
		if err != nil {
			if ctx.Err() != nil {
				// * Shutdown or a lost lock, not the source's failure: the cursor is where the last
				// * committed page left it, and the next holder resumes there.
				return
			}
			w.handleFetchError(ctx, imp, attempts, err)
			return
		}

		if res.Credential != nil {
			if w.storeCredential(ctx, imp, res.Credential) {
				credential, job.Credential = res.Credential, res.Credential
			}
		}

		if len(res.Split) > 0 {
			encoded, err := EncodeSteps(res.Split)
			if err != nil {
				w.retry(ctx, imp, attempts, err)
				return
			}
			total, err := w.db.SplitDataImportStep(ctx, imp.ID, cursor.Step, cursor.Offset, encoded)
			if errors.Is(err, database.ErrDataImportStale) {
				w.stale(imp, "split")
				return
			}
			if err != nil {
				w.retry(ctx, imp, attempts, err)
				return
			}
			next := make([]Step, 0, total)
			next = append(next, steps[:cursor.Step]...)
			next = append(next, res.Split...)
			next = append(next, steps[cursor.Step+1:]...)
			steps = next
			cursor.Offset = 0
			metrics.DataImportSteps.WithLabelValues("split").Inc()
			slog.Info("data import: a sampled step was split",
				"component", "dataimport", "import_id", imp.ID, "step", cursor.Step, "into", len(res.Split))
			continue
		}

		next, err := w.db.ApplyDataImportStep(ctx, database.DataImportStepResult{
			ImportID:  imp.ID,
			Step:      cursor.Step,
			Offset:    cursor.Offset,
			Returned:  res.Returned,
			Exhausted: res.Exhausted,
			Report:    step.Report,
			Flags:     res.Flags,
			Rows:      res.Rows,
		})
		if errors.Is(err, database.ErrDataImportStale) {
			w.stale(imp, "apply")
			return
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			w.retry(ctx, imp, attempts, err)
			return
		}
		cursor = next
		attempts = 0
		metrics.DataImportSteps.WithLabelValues("applied").Inc()
	}
}

// handleFetchError sorts an adapter's error into pacing, terminal and transient.
func (w *Worker) handleFetchError(ctx context.Context, imp *database.DataImport, attempts int, err error) {
	var wait *WaitError
	if errors.As(err, &wait) {
		now := w.now()
		until := wait.Until
		if !until.After(now) {
			until = now.Add(backoffMin)
		}
		if until.After(now.Add(maxWait)) {
			until = now.Add(maxWait)
		}
		if err := w.db.MarkDataImportWaiting(ctx, imp.ID, until, CodeQuotaWaiting); err != nil {
			if errors.Is(err, database.ErrDataImportStale) {
				w.stale(imp, "wait")
				return
			}
			slog.Error("data import: failed to record a quota wait", "component", "dataimport", "import_id", imp.ID, "error", err)
			return
		}
		metrics.DataImportQuotaWaits.Inc()
		metrics.DataImportSteps.WithLabelValues("waited").Inc()
		slog.Info("data import: paused on the source's quota", "component", "dataimport",
			"import_id", imp.ID, "source", imp.Source, "until", until, "reason", wait.Reason)
		return
	}

	var term *TerminalError
	if errors.As(err, &term) {
		code := term.Code
		if code == "" {
			code = CodeSourceUnavailable
		}
		w.fail(ctx, imp, code, err)
		return
	}

	w.retry(ctx, imp, attempts, err)
}

// retry counts a transient failure and backs off; the tenth in a row fails the import.
func (w *Worker) retry(ctx context.Context, imp *database.DataImport, attempts int, cause error) {
	n, err := w.db.RecordDataImportRetry(ctx, imp.ID, backoff(attempts+1))
	if errors.Is(err, database.ErrDataImportStale) {
		w.stale(imp, "retry")
		return
	}
	if err != nil {
		slog.Error("data import: failed to record a transient failure", "component", "dataimport",
			"import_id", imp.ID, "error", err, "cause", cause)
		return
	}
	metrics.DataImportSteps.WithLabelValues("retried").Inc()
	slog.Warn("data import: step failed, will retry", "component", "dataimport",
		"import_id", imp.ID, "source", imp.Source, "attempt", n, "error", cause)
	if n >= maxConsecutiveFailures {
		w.fail(ctx, imp, CodeSourceUnavailable, cause)
	}
}

// backoff is the wait before the n-th consecutive retry: 10 s doubling to a 10 min ceiling.
func backoff(n int) time.Duration {
	return doubling(n, backoffMin, backoffMax)
}

// doubling is lo for n = 1, doubling with each n after, capped at hi.
func doubling(n int, lo, hi time.Duration) time.Duration {
	d := lo
	for i := 1; i < n && d < hi; i++ {
		d *= 2
	}
	return min(d, hi)
}

// fail ends an import with a §3.8 code. Its rows and cursor are kept; its credential is
// forgotten — and, in the same transaction, queued for revocation, which the drain at the end
// of the tick attempts — because principle 7 allows no standing credential on an import that is
// not running. A retry reconnects, and resumes from the cursor.
func (w *Worker) fail(ctx context.Context, imp *database.DataImport, code string, cause error) {
	if err := w.db.FailDataImport(ctx, imp.ID, code); err != nil {
		if errors.Is(err, database.ErrDataImportStale) {
			w.stale(imp, "fail")
			return
		}
		slog.Error("data import: failed to record a failure", "component", "dataimport",
			"import_id", imp.ID, "code", code, "error", err)
		return
	}
	metrics.DataImportSteps.WithLabelValues("failed").Inc()
	slog.Warn("data import failed", "component", "dataimport",
		"import_id", imp.ID, "source", imp.Source, "code", code, "error", cause)
	w.audit(ctx, imp, AuditFailed, map[string]any{"error_code": code})
	// * After the fail committed: M13-d decides whether this cause is told, and nothing it does can
	// * undo the transition.
	w.notifier.Stopped(ctx, imp, code)
}

// finish completes an import (§3.3 Finish): completed, sites.import_through and the credential
// forgotten and queued for revocation, in one transaction; then the audit. The revoke itself is
// the drain's, so a pod killed right after this commit loses nothing. The notification (M13) is
// produced after the commit, and its failure is only logged.
func (w *Worker) finish(ctx context.Context, imp *database.DataImport) {
	if err := w.db.CompleteDataImport(ctx, imp.ID); err != nil {
		if errors.Is(err, database.ErrDataImportStale) {
			w.stale(imp, "complete")
			return
		}
		slog.Error("data import: failed to complete", "component", "dataimport", "import_id", imp.ID, "error", err)
		return
	}
	payload := map[string]any{}
	if imp.RangeStart != nil && imp.RangeEnd != nil {
		payload["range_start"] = imp.RangeStart.Format(time.DateOnly)
		payload["range_end"] = imp.RangeEnd.Format(time.DateOnly)
	}
	w.audit(ctx, imp, AuditCompleted, payload)
	slog.Info("data import completed", "component", "dataimport", "import_id", imp.ID, "source", imp.Source)
	w.notifier.Completed(ctx, imp)
}

// deferImport parks an import the worker cannot run, without counting it against the customer.
func (w *Worker) deferImport(ctx context.Context, imp *database.DataImport, why string) {
	slog.Error("data import: cannot run this import; deferred", "component", "dataimport",
		"import_id", imp.ID, "source", imp.Source, "reason", why)
	if err := w.db.MarkDataImportWaiting(ctx, imp.ID, w.now().Add(deferFor), ""); err != nil &&
		!errors.Is(err, database.ErrDataImportStale) {
		slog.Error("data import: failed to defer", "component", "dataimport", "import_id", imp.ID, "error", err)
		return
	}
	metrics.DataImportSteps.WithLabelValues("deferred").Inc()
}

// storeCredential seals and stores a credential the source refreshed. Reports whether it was
// stored: a refused store (the import was cancelled meanwhile) must not keep using it either.
func (w *Worker) storeCredential(ctx context.Context, imp *database.DataImport, plaintext []byte) bool {
	sealed, err := SealCredential(w.key, plaintext)
	if err != nil {
		slog.Error("data import: could not seal a refreshed credential", "component", "dataimport", "import_id", imp.ID, "error", err)
		return false
	}
	if err := w.db.UpdateDataImportCredential(ctx, imp.ID, sealed); err != nil {
		if !errors.Is(err, database.ErrDataImportStale) {
			slog.Error("data import: could not store a refreshed credential", "component", "dataimport", "import_id", imp.ID, "error", err)
		}
		return false
	}
	return true
}

func (w *Worker) stale(imp *database.DataImport, at string) {
	metrics.DataImportSteps.WithLabelValues("stale").Inc()
	slog.Info("data import changed underneath the worker; leaving it", "component", "dataimport",
		"import_id", imp.ID, "at", at)
}

// sweepExpired cancels connects whose property was never confirmed. The cancel forgets the
// credential and queues it for revocation in one transaction, and the drain later in the tick
// revokes it. ExpireDataImport re-checks the expiry under the row lock, so a property confirmed a
// moment before the sweep keeps its credential.
func (w *Worker) sweepExpired(ctx context.Context) {
	expired, err := w.db.ListExpiredAwaitingDataImports(ctx, expirySweepBatch)
	if err != nil {
		slog.Error("data import: failed to list expired connects", "component", "dataimport", "error", err)
		return
	}
	for _, imp := range expired {
		_, err := w.db.ExpireDataImport(ctx, imp.ID)
		if errors.Is(err, database.ErrDataImportStale) {
			continue
		}
		if err != nil {
			slog.Error("data import: failed to expire a connect", "component", "dataimport", "import_id", imp.ID, "error", err)
			continue
		}
		w.audit(ctx, imp, AuditExpired, nil)
		slog.Info("data import: expired an unconfirmed connect", "component", "dataimport",
			"import_id", imp.ID, "source", imp.Source)
	}
}

// sweepAbandonedUploads fails every upload no batch has reached for
// database.DataImportUploadAbandonAfter with upload_abandoned (design §3.12b M2-h). Its rows are kept
// and shown as partial (FailDataImport's rule, which works because an upload's steps keep their
// start and end), the site's import slot is free again, and the customer can resume — the next
// accepted batch revives it — or delete it. AbandonUploadDataImport re-checks the idleness under the
// row lock, so a batch that lands between the listing and the fail wins.
func (w *Worker) sweepAbandonedUploads(ctx context.Context) {
	abandoned, err := w.db.ListAbandonedUploadDataImports(ctx, abandonSweepBatch)
	if err != nil {
		slog.Error("data import: failed to list abandoned uploads", "component", "dataimport", "error", err)
		return
	}
	for _, imp := range abandoned {
		err := w.db.AbandonUploadDataImport(ctx, imp.ID)
		if errors.Is(err, database.ErrDataImportStale) {
			continue
		}
		if err != nil {
			slog.Error("data import: failed to fail an abandoned upload", "component", "dataimport", "import_id", imp.ID, "error", err)
			continue
		}
		metrics.DataImportSteps.WithLabelValues("abandoned").Inc()
		w.audit(ctx, imp, AuditFailed, map[string]any{"error_code": CodeUploadAbandoned})
		slog.Info("data import: failed an upload no batch reached for a day", "component", "dataimport",
			"import_id", imp.ID, "source", imp.Source, "step", imp.CursorStep, "part", imp.CursorOffset)
		w.notifier.Stopped(ctx, imp, CodeUploadAbandoned)
	}
}

// purgeCancelled deletes cancelled imports' rows in 50k-row batches until `until`.
func (w *Worker) purgeCancelled(ctx context.Context, until time.Time) {
	pctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	n, err := w.db.DeleteCancelledDataImportRows(pctx, database.DataImportCancelledRowsBatch)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		slog.Error("data import: failed to delete a cancelled import's rows", "component", "dataimport",
			"deleted", n, "error", err)
		return
	}
	if n > 0 {
		slog.Info("data import: deleted rows of cancelled imports", "component", "dataimport", "deleted", n)
	}
}

// workDue says whether this tick should take the lock. stepping is whether the tick may step
// imports (the kill switch is clear): with it false, a due import is not work. An error counts as
// work: a gate that failed closed would stop the sweep and the revocations on a transient database
// error.
func (w *Worker) workDue(ctx context.Context, stepping bool) bool {
	due, err := w.db.DataImportWorkDue(ctx, w.registry.Sources(), stepping)
	if err != nil {
		slog.Error("data import: failed to check for work; running the tick", "component", "dataimport", "error", err)
		return true
	}
	return due
}

// refreshGauges reads the tables' state into the gauges. Every replica does it every tick, so
// whichever pod Prometheus scrapes reports the same truth — and it does so whether or not the
// kill switch lets this worker step imports, so an import the switch stopped running still goes
// stalled.
func (w *Worker) refreshGauges(ctx context.Context) {
	h, err := w.db.GetDataImportHealth(ctx)
	if err != nil {
		slog.Error("data import: failed to read import health", "component", "dataimport", "error", err)
		return
	}
	metrics.DataImportActive.Set(float64(h.Active))
	metrics.DataImportExpiryOverdue.Set(float64(h.ExpiryOverdue))
	metrics.DataImportStalled.Set(float64(h.Stalled))
	metrics.DataImportRevocationsOverdue.Set(float64(h.RevocationsOverdue))
	metrics.DataImportAbandonOverdue.Set(float64(h.AbandonOverdue))
}

// audit writes one org_audit_log row. The payload names the import, the site and the source —
// never the source account's label, which for GA4 is a Google address (Limited Use).
func (w *Worker) audit(ctx context.Context, imp *database.DataImport, action string, extra map[string]any) {
	if imp.OrganizationID == nil {
		return
	}
	payload := map[string]any{"import_id": imp.ID, "site_id": imp.SiteID, "source": imp.Source}
	for k, v := range extra {
		payload[k] = v
	}
	if err := w.db.InsertAuditLog(ctx, *imp.OrganizationID, nil, nil, action, AuditResourceType, payload); err != nil {
		slog.Error("audit log write failed", "component", "dataimport", "action", action,
			"import_id", imp.ID, "error", err)
	}
}
