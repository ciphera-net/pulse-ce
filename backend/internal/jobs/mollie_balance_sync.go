//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// mollieBalanceSyncLock is the distributed-lock name so only one replica runs the
// balance-sync pass when the backend is horizontally scaled.
const mollieBalanceSyncLock = "mollie-balance-sync"

// mollieBalanceSyncLockTTL bounds how long the lock is held per pass; the pass
// releases it as soon as it finishes.
const mollieBalanceSyncLockTTL = 10 * time.Minute

// mollieBalanceSyncBatchLimit caps how many due mirror rows one pass pushes to
// Odoo, so a large backlog is worked through incrementally rather than in one
// long tick.
const mollieBalanceSyncBatchLimit = 50

// mollieBalanceSyncAlertAttempts is the consecutive-failure count at which a
// stuck balance-transaction row fires an ops alert (mirrors odooSyncAlertAttempts
// on the invoice path). odoo_sync_attempts is bumped once per failed attempt.
const mollieBalanceSyncAlertAttempts = 5

// mollieFeeInvoiceAlertRuns is the number of consecutive passes a fee-invoice
// create may fail before the worker pages ops. Unlike balance transactions (which
// carry a durable per-row attempt count), fee invoices have no local mirror, so
// the counter lives in memory on the worker struct — acceptable because the
// worker is a lock-singleton and a restart simply resets the count.
const mollieFeeInvoiceAlertRuns = 3

// mollieOrgTokenPrefix is the prefix every Mollie organization access token
// carries. A token lacking it (e.g. a payment API key pasted by mistake) cannot
// reach the org-level balance/invoice endpoints, so the worker treats it as
// unconfigured rather than failing every pass with a 401.
const mollieOrgTokenPrefix = "access_"

// MollieBalanceSyncWorker mirrors the Mollie organization balance ledger into a
// local table and books each transaction into the Odoo MOL1 bank journal, and
// files Mollie's monthly fee invoices as DRAFT vendor bills (design 16-07-2026
// §3.2). It runs on a 6-hour ticker under a distributed lock. All money writes
// are idempotent: balance transactions dedup on their Mollie id (mirror + Odoo
// statement-line ref), and fee invoices dedup on the Mollie reference in Odoo.
//
// The worker no-ops (single debug log) when MOLLIE_ORG_TOKEN is empty or Odoo is
// unconfigured — there is no separate feature flag.
type MollieBalanceSyncWorker struct {
	db       *database.Client
	cfg      *config.Config
	alerter  *alerts.Alerter
	lock     *distributed.Lock
	interval time.Duration

	// feeInvoiceFailures counts consecutive failed create attempts per Mollie
	// invoice reference, cleared on success. In-memory is fine: the worker is a
	// lock-singleton, so no two instances race this map, and a restart resetting
	// the count is harmless (worst case, the ops page is delayed one extra run).
	feeInvoiceFailures map[string]int

	// tokenWarnOnce ensures the "token set but not an org access token" warning is
	// logged at most once per process rather than every 6-hour pass.
	tokenWarnOnce sync.Once
}

// NewMollieBalanceSyncWorker constructs the worker. lock may be nil
// (single-instance mode); alerter may be nil (Fire is nil-safe).
func NewMollieBalanceSyncWorker(db *database.Client, cfg *config.Config, alerter *alerts.Alerter, lock *distributed.Lock, interval time.Duration) *MollieBalanceSyncWorker {
	WarmMetrics() // pre-warm panics_total cells so increase()>0 catches a first-ever panic
	return &MollieBalanceSyncWorker{
		db:                 db,
		cfg:                cfg,
		alerter:            alerter,
		lock:               lock,
		interval:           interval,
		feeInvoiceFailures: make(map[string]int),
	}
}

// Start begins the balance-sync loop with a short initial delay, respecting ctx
// cancellation throughout.
func (w *MollieBalanceSyncWorker) Start(ctx context.Context) {
	RunWorkerLoop(ctx, workerBalanceSync, 2*time.Minute, w.interval,
		func() RunOutcome { return w.run(ctx) })
}

// run acquires the distributed lock (if configured) and performs one sync pass:
// pull the balance ledger into the local mirror, push due rows to the Odoo bank
// journal, file any new Mollie fee invoices as draft vendor bills, then publish
// the backlog gauges. It returns the tick outcome for
// pulse_billing_worker_runs_total: disabled when unconfigured (no org token, no
// Odoo, or a non-org token), lock_busy when another instance holds the lock, error
// on a lock failure, otherwise success (the phases handle their own errors in-band).
func (w *MollieBalanceSyncWorker) run(ctx context.Context) RunOutcome {
	// Zero-config disable: no org token or no Odoo → nothing to do.
	if w.cfg.MollieOrgToken == "" || !billing.IsOdooConfigured() {
		slog.Debug("mollie balance sync skipped (org token or odoo unconfigured)", "component", "billing")
		return RunDisabled
	}
	// A token that is set but is not an organization access token (e.g. a payment
	// API key) cannot reach the org endpoints — treat it as unconfigured and warn
	// once rather than 401 on every pass.
	if !strings.HasPrefix(w.cfg.MollieOrgToken, mollieOrgTokenPrefix) {
		w.tokenWarnOnce.Do(func() {
			slog.Warn("MOLLIE_ORG_TOKEN set but not an organization access token; balance sync disabled", "component", "billing")
		})
		return RunDisabled
	}

	owner := ""
	if w.lock != nil {
		var err error
		owner, err = w.lock.Acquire(ctx, mollieBalanceSyncLock, mollieBalanceSyncLockTTL)
		if err != nil {
			slog.Debug("mollie balance sync skipped (lock error)", "component", "billing", "error", err)
			return RunError
		}
		if owner == "" {
			slog.Debug("mollie balance sync skipped (lock held by another instance)", "component", "billing")
			return RunLockBusy
		}
		defer func() {
			if err := w.lock.Release(ctx, mollieBalanceSyncLock, owner); err != nil {
				slog.Error("mollie balance sync: release lock failed", "component", "billing", "error", err)
			}
		}()
	}

	mollie := billing.GlobalMollieOrgClient()
	odoo := billing.GlobalOdooClient()

	w.pullBalanceLedger(ctx, mollie)
	// Extend the lock after the (potentially long) full ledger walk so phase B/C
	// do not run past the TTL. An extend failure is logged, not fatal: the phases
	// are all idempotent, so a lost lock at worst lets another instance overlap.
	w.extendLock(ctx, owner)
	w.pushDueTransactions(ctx, odoo)
	w.extendLock(ctx, owner)
	w.fileFeeInvoices(ctx, mollie, odoo)
	w.publishBacklogGauges(ctx)
	return RunSuccess
}

// publishBacklogGauges samples the balance-transaction Odoo-sync backlog and
// oldest-age each pass and sets pulse_mollie_balance_sync_backlog{status} +
// pulse_mollie_balance_sync_oldest_age_seconds. A query error is logged, not fatal:
// the gauge holds its prior value rather than zeroing on a transient DB blip.
func (w *MollieBalanceSyncWorker) publishBacklogGauges(ctx context.Context) {
	byStatus, err := w.db.CountBalanceTxBySyncStatus(ctx)
	if err != nil {
		slog.Error("mollie balance sync: count backlog failed", "component", "billing", "error", err)
	} else {
		for status, n := range byStatus {
			metrics.MollieBalanceSyncBacklog.WithLabelValues(status).Set(float64(n))
		}
	}

	age, err := w.db.OldestPendingBalanceTxAge(ctx)
	if err != nil {
		slog.Error("mollie balance sync: oldest backlog age failed", "component", "billing", "error", err)
		return
	}
	metrics.MollieBalanceSyncOldestAge.Set(age.Seconds())
}

// extendLock refreshes the distributed lock's TTL mid-pass when a lock is held.
// A nil lock (single-instance mode) is a no-op; an extend failure is logged but
// never aborts the pass.
func (w *MollieBalanceSyncWorker) extendLock(ctx context.Context, owner string) {
	if w.lock == nil || owner == "" {
		return
	}
	if err := w.lock.Extend(ctx, mollieBalanceSyncLock, owner, mollieBalanceSyncLockTTL); err != nil {
		slog.Warn("mollie balance sync: extend lock failed (continuing)", "component", "billing", "error", err)
	}
}

// pullBalanceLedger walks every EUR balance's transactions to exhaustion each
// pass, converting the wire rows into mirror rows and upserting them (ON CONFLICT
// DO NOTHING — immutable facts). A pull failure on one balance is logged and does
// not abort the others.
func (w *MollieBalanceSyncWorker) pullBalanceLedger(ctx context.Context, mollie billing.MollieOrgAPI) {
	balances, err := mollie.ListBalances(ctx)
	if err != nil {
		slog.Error("mollie balance sync: list balances failed", "component", "billing", "error", err)
		return
	}

	for _, bal := range balances {
		if !strings.EqualFold(bal.Currency, "EUR") {
			continue
		}
		w.pullOneBalance(ctx, mollie, bal.ID)
	}
}

// pullOneBalance paginates a single balance's transactions to exhaustion (empty
// next cursor), upserting each page ON CONFLICT DO NOTHING.
//
// A full walk every pass — no newest-id watermark, no stop-on-zero-inserts — is
// deliberate. A watermark that advances on the newest id would permanently strand
// older transactions the moment a middle page fails partway through a walk: the
// watermark moves past them but they were never mirrored. Volume is tiny (a
// handful of ledger rows per pass), so re-walking the whole history and letting
// the ON CONFLICT dedup absorb the overlap is the robust choice.
func (w *MollieBalanceSyncWorker) pullOneBalance(ctx context.Context, mollie billing.MollieOrgAPI, balanceID string) {
	fromID := ""
	totalInserted := 0
	for {
		wireTxs, nextFromID, err := mollie.ListBalanceTransactions(ctx, balanceID, fromID)
		if err != nil {
			slog.Error("mollie balance sync: list balance transactions failed", "component", "billing", "balance_id", balanceID, "error", err)
			return
		}
		if len(wireTxs) == 0 {
			break
		}

		rows := make([]database.MollieBalanceTransaction, 0, len(wireTxs))
		for _, wt := range wireTxs {
			rows = append(rows, database.MollieBalanceTransaction{
				ID:            wt.ID,
				BalanceID:     wt.BalanceID,
				Type:          wt.Type,
				AmountCents:   int(wt.ResultCents),
				InitialCents:  int(wt.InitialCents),
				Currency:      wt.Currency,
				ContextJSON:   wt.ContextJSON,
				TransactionAt: wt.CreatedAt,
			})
		}

		inserted, err := w.db.UpsertMollieBalanceTransactions(ctx, rows)
		if err != nil {
			slog.Error("mollie balance sync: upsert balance transactions failed", "component", "billing", "balance_id", balanceID, "error", err)
			return
		}
		totalInserted += inserted

		// Paginate to exhaustion: only an empty next cursor ends the walk.
		if nextFromID == "" {
			break
		}
		fromID = nextFromID
	}

	if totalInserted > 0 {
		slog.Info("mollie balance sync: mirrored new balance transactions", "component", "billing", "balance_id", balanceID, "inserted", totalInserted)
	}
}

// pushDueTransactions books each due mirror row into the Odoo bank journal. A
// missing journal is a config problem, not a data problem: it alerts once and
// leaves every due row pending (no attempt bump), so the batch is retried
// unchanged once the journal exists. Per-row Odoo failures increment the row's
// attempt count with the shared backoff ladder and page ops after five in a row.
func (w *MollieBalanceSyncWorker) pushDueTransactions(ctx context.Context, odoo *billing.OdooClient) {
	now := time.Now()
	due, err := w.db.ListBalanceTxDueOdooSync(ctx, now, mollieBalanceSyncBatchLimit)
	if err != nil {
		slog.Error("mollie balance sync: list due transactions failed", "component", "billing", "error", err)
		return
	}
	if len(due) == 0 {
		return
	}

	slog.Info("mollie balance sync: processing due balance transactions", "component", "billing", "count", len(due))
	for i := range due {
		select {
		case <-ctx.Done():
			return
		default:
		}
		// A missing journal parks the whole run: the config must be fixed before any
		// row can book, and bumping attempts/backoff on a config fault would be wrong.
		if stop := w.pushOneTransaction(ctx, odoo, &due[i]); stop {
			return
		}
	}
}

// pushOneTransaction books one balance transaction into Odoo and records the
// outcome on its mirror row. It returns stop=true when the run must abort early
// because the configured bank journal is missing (a config fault that would
// affect every remaining row identically) — the row is left pending, untouched.
func (w *MollieBalanceSyncWorker) pushOneTransaction(ctx context.Context, odoo *billing.OdooClient, row *database.MollieBalanceTransaction) (stop bool) {
	lineIDs, err := w.bookTransaction(ctx, odoo, row)
	if err != nil {
		if isJournalMissing(err) {
			// Config problem: alert once per run and leave rows pending. Do NOT mark
			// skipped/failed — once the journal exists the next run books them as-is.
			w.alerter.Fire(alerts.Alert{
				Type:     alerts.MollieJournalMissing,
				Severity: alerts.Error,
				Title:    "Mollie bank journal missing in Odoo",
				Details: fmt.Sprintf(
					"The Odoo bank journal with code %q (ODOO_MOLLIE_JOURNAL_CODE) was not found.\n\n"+
						"Every Mollie balance transaction is parked as pending until the journal exists. "+
						"Create a bank journal with that code in Odoo, then the next sync pass books the backlog automatically.",
					w.cfg.OdooMollieJournalCode),
			})
			slog.Error("mollie balance sync: bank journal missing, rows left pending", "component", "billing", "journal_code", w.cfg.OdooMollieJournalCode)
			// This returns stop=true, but run() still returns RunSuccess — so the worker
			// heartbeat keeps advancing and PulseBillingBalanceSyncWorkerStale will NOT
			// fire while the whole queue is parked. This gauge is the only signal that
			// distinguishes "nothing to do" from "cannot do anything".
			metrics.MollieJournalMissing.Set(1)
			return true
		}
		w.markFailed(ctx, row, err)
		return false
	}

	// A successful booking proves the journal resolves — clear the config-fault gauge.
	metrics.MollieJournalMissing.Set(0)

	if err := w.db.MarkBalanceTxSynced(ctx, row.ID, strings.Join(lineIDs, ",")); err != nil {
		slog.Error("mollie balance sync: mark synced failed", "component", "billing", "transaction_id", row.ID, "error", err)
	}
	return false
}

// bookTransaction creates the Odoo statement line(s) for one balance transaction
// and returns the created/found line id(s) as strings. A payment-type row whose
// gross differs from its net (a fee was deducted in the same transaction) books
// TWO lines — a gross money-in line and a negative fee line — so the invoice
// reconciles against gross while the fee cost stays visible. Everything else
// books a single line for the net effect on the balance.
func (w *MollieBalanceSyncWorker) bookTransaction(ctx context.Context, odoo *billing.OdooClient, row *database.MollieBalanceTransaction) ([]string, error) {
	journal := w.cfg.OdooMollieJournalCode
	date := row.TransactionAt

	// Split into gross + fee lines only for a payment that actually carries a
	// distinct gross. initial_cents == 0 means Mollie omitted initialAmount on the
	// wire (a plain movement with no fee to derive), so book a single line rather
	// than inventing a fee equal to the whole amount.
	if row.Type == "payment" && row.InitialCents > 0 && row.InitialCents != row.AmountCents {
		paymentID := paymentIDFromContext(row.ContextJSON)

		grossID, _, err := odoo.EnsureBankStatementLine(ctx, journal, row.ID,
			"Mollie payment "+paymentID, row.InitialCents, date)
		if err != nil {
			return nil, fmt.Errorf("book gross line: %w", err)
		}
		feeCents := row.AmountCents - row.InitialCents // negative: fee deducted from balance
		feeID, _, err := odoo.EnsureBankStatementLine(ctx, journal, row.ID+"-fee",
			"Mollie transaction fees on "+paymentID, feeCents, date)
		if err != nil {
			return nil, fmt.Errorf("book fee line: %w", err)
		}
		return []string{itoa(grossID), itoa(feeID)}, nil
	}

	lineID, _, err := odoo.EnsureBankStatementLine(ctx, journal, row.ID,
		fmt.Sprintf("Mollie %s %s", row.Type, row.ID), row.AmountCents, date)
	if err != nil {
		return nil, err
	}
	return []string{itoa(lineID)}, nil
}

// markFailed records a failed Odoo push (attempts++, shared backoff ladder) and
// pages ops once the row has failed the alert-threshold number of times in a row.
func (w *MollieBalanceSyncWorker) markFailed(ctx context.Context, row *database.MollieBalanceTransaction, cause error) {
	slog.Error("mollie balance sync: book transaction failed", "component", "billing", "transaction_id", row.ID, "type", row.Type, "error", cause)
	if err := w.db.MarkBalanceTxFailed(ctx, row.ID, cause.Error()); err != nil {
		slog.Error("mollie balance sync: mark failed failed", "component", "billing", "transaction_id", row.ID, "error", err)
		return
	}
	// MarkBalanceTxFailed bumps odoo_sync_attempts by exactly one, so the new count
	// is the due-scan value + 1 — no re-read needed. Page ops once the consecutive-
	// The per-row "Mollie balance sync stuck" email was removed 04-08-2026 and replaced by
	// PulseMollieBalanceSyncStuck, on pulse_mollie_balance_sync_backlog{status="failed"}
	// — a gauge publishBacklogGauges was already emitting and which NOTHING was watching.
	// The Odoo invoice queue had exactly this rule (PulseBillingOdooSyncBacklogStuck);
	// the Mollie balance queue did not. A pure asymmetry, now closed.
	//
	// The Prometheus rule has no attempt threshold, so it catches a row wedged from its
	// first failure rather than waiting for the fifth — strictly better than this was.
	// MarkBalanceTxFailed above has already moved the row into that gauge.
	//
	// The fee-invoice path (recordFeeInvoiceFailure) keeps its email: it names a specific
	// invoice a human must file by hand in Odoo. That is a work item, not a fault count.
}

// fileFeeInvoices files any Mollie monthly fee invoice not yet booked in Odoo as
// a DRAFT vendor bill (intra-EU reverse charge, left for the accountant to
// validate), attaching the PDF, and alerts (Info) on each new draft. Dedup is on
// the Mollie reference (EnsureDraftVendorBill searches by ref) — no local mirror
// table (volume is 12/year).
func (w *MollieBalanceSyncWorker) fileFeeInvoices(ctx context.Context, mollie billing.MollieOrgAPI, odoo *billing.OdooClient) {
	invoices, err := mollie.ListInvoices(ctx)
	if err != nil {
		slog.Error("mollie balance sync: list invoices failed", "component", "billing", "error", err)
		return
	}

	for _, inv := range invoices {
		if inv.Reference == "" {
			// A draft/open Mollie invoice may have no reference yet; nothing to dedup
			// on, so skip until it is finalized.
			continue
		}
		w.fileOneFeeInvoice(ctx, mollie, odoo, inv)
	}
}

// fileOneFeeInvoice books a single Mollie invoice as a draft vendor bill. The PDF
// is best-effort: a fetch failure files the bill without an attachment rather
// than skipping the booking entirely (the reference still dedups next run).
//
// EnsureDraftVendorBill has three outcomes:
//   - created && err==nil: fresh draft (attachment succeeded or no PDF) → alert.
//   - created && err!=nil:  the draft WAS created but attaching the PDF failed →
//     still alert (the bill exists and needs validation) and log the attach error;
//     the next pass heals the attachment via the dedup path.
//   - !created && err!=nil: the create itself failed → count a consecutive
//     failure and page ops once it fails mollieFeeInvoiceAlertRuns passes running.
func (w *MollieBalanceSyncWorker) fileOneFeeInvoice(ctx context.Context, mollie billing.MollieOrgAPI, odoo *billing.OdooClient, inv billing.MollieOrgInvoice) {
	var pdf []byte
	if inv.PDFURL != "" {
		data, err := mollie.FetchInvoicePDF(ctx, inv.PDFURL)
		if err != nil {
			slog.Warn("mollie balance sync: fetch invoice pdf failed (booking without attachment)", "component", "billing", "reference", inv.Reference, "error", err)
		} else {
			pdf = data
		}
	}

	narration := fmt.Sprintf(
		"Mollie fees %s. Reverse charge — art. 196 / intra-EU services (grids 88/55/59). "+
			"Fees already deducted from Mollie balance — do not pay; reconcile against balance fee deductions.",
		inv.Reference)

	moveID, created, err := odoo.EnsureDraftVendorBill(ctx, inv.Reference, "Mollie B.V.", "NL",
		int(inv.NetCents), inv.IssuedAt, narration, pdf)

	// A hard create failure (no move exists): count it and page ops after enough
	// consecutive passes. The draft-created-but-attach-failed case falls through to
	// the alert below — the bill exists, so it is not a create failure.
	if err != nil && !created {
		slog.Error("mollie balance sync: file fee invoice failed", "component", "billing", "reference", inv.Reference, "error", err)
		w.recordFeeInvoiceFailure(inv.Reference, err)
		return
	}

	// From here the bill exists (created, possibly with a failed attach). Clear any
	// prior failure streak for this reference.
	delete(w.feeInvoiceFailures, inv.Reference)

	if err != nil {
		// created && err!=nil: the attach failed but the draft is there. Log the
		// attach error; the alert still fires so the accountant validates the bill,
		// and the next pass heals the missing attachment via the dedup path.
		slog.Error("mollie balance sync: vendor bill created but pdf attach failed (bill still needs validation)", "component", "billing", "reference", inv.Reference, "move_id", moveID, "error", err)
	} else if !created {
		// Dedup hit, nothing new to alert on.
		return
	} else {
		slog.Info("mollie balance sync: filed draft vendor bill for mollie fee invoice", "component", "billing", "reference", inv.Reference, "move_id", moveID)
	}

	w.alerter.Fire(alerts.Alert{
		Type:     alerts.MollieFeeInvoiceReceived,
		Severity: alerts.Info,
		Title:    "Mollie fee invoice booked as draft vendor bill",
		Details: fmt.Sprintf(
			"Mollie invoice %s (net €%.2f) has been booked as a DRAFT vendor bill in Odoo (move %d).\n\n"+
				"Validate its tax before posting: intra-EU services reverse charge (art. 196, grids 88/55/59) — NOT 21%% Belgian input VAT. "+
				"The fees are already deducted from the Mollie balance; the bill is not to be paid, only reconciled.",
			inv.Reference, float64(inv.NetCents)/100, moveID),
	})
}

// recordFeeInvoiceFailure bumps the in-memory consecutive-failure counter for a
// fee-invoice reference and pages ops once a create has failed
// mollieFeeInvoiceAlertRuns passes in a row. The counter is cleared on success.
func (w *MollieBalanceSyncWorker) recordFeeInvoiceFailure(ref string, cause error) {
	w.feeInvoiceFailures[ref]++
	n := w.feeInvoiceFailures[ref]
	// Counted on EVERY failure, before the alert threshold, and deliberately so:
	// w.feeInvoiceFailures is an in-process map that a restart wipes, so a fee invoice
	// failing once per run across a deploy could never reach mollieFeeInvoiceAlertRuns
	// and would page nobody, forever. The counter survives what the map does not.
	metrics.MollieFeeInvoiceFailures.Inc()
	if n < mollieFeeInvoiceAlertRuns {
		return
	}
	w.alerter.Fire(alerts.Alert{
		Type:     alerts.MollieBalanceSyncFailed,
		Severity: alerts.Error,
		Title:    "Mollie fee invoice filing stuck",
		Details: fmt.Sprintf(
			"Mollie fee invoice %s has failed to file as a draft vendor bill %d passes in a row.\nLast error: %s\n\n"+
				"The worker will keep retrying, but manual filing in Odoo may be required.",
			ref, n, cause.Error()),
	})
}

// paymentIDFromContext extracts the paymentId from a Mollie balance-transaction
// context object. Returns "" when the context is empty or carries no paymentId
// (the payment ref then simply omits the id — it is descriptive text, not a key).
func paymentIDFromContext(contextJSON string) string {
	if contextJSON == "" {
		return ""
	}
	var ctxObj struct {
		PaymentID string `json:"paymentId"`
	}
	if err := json.Unmarshal([]byte(contextJSON), &ctxObj); err != nil {
		slog.Warn("mollie balance sync: parse transaction context failed", "component", "billing", "error", err)
		return ""
	}
	return ctxObj.PaymentID
}

// isJournalMissing reports whether an Odoo booking error is the "bank journal not
// found" config fault. It matches the billing.ErrJournalNotFound sentinel via
// errors.Is, so a generic Odoo error whose text merely contains "not found" (e.g.
// an account or partner lookup miss) does NOT park the batch — it takes the normal
// attempts++/backoff failure path.
func isJournalMissing(err error) bool {
	return errors.Is(err, billing.ErrJournalNotFound)
}

// itoa is a tiny local alias so the line-id formatting reads clearly at the call
// sites (statement line ids are stored as a csv of decimal strings).
func itoa(n int) string {
	return fmt.Sprintf("%d", n)
}
