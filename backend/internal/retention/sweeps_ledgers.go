package retention

import (
	"context"
	"database/sql"
	"time"
)

// The bot filter's ledgers: cerberus_decisions, cerberus_verdict_scope and cerberus_verdicts. Ruled
// 19-10-2026: each site's own period, the same clock as its page views; a verdict with no site 12 months
// after its latest instant. Design: an internal note §3.4; the
// measured facts and the reader behind every guard below:
// an internal note
//
// THE CLOCK IS THE PAGE VIEWS': database.EventsRetentionCutoff, months × 730 HOURS before the run's clock.
// Not calendar months: the day-state, journeys, Bunny and PageSpeed purges use AddDate and differ from the
// events purge by up to ~12 h at 6 months, and the ledgers describe the events. ledgerSitesCTE computes it
// in SQL; TestLedgerSiteCutoffsAreTheEventsCutoff pins it to the Go function for every period a site can
// have. Only sites with a finite period that are not soft-deleted are swept: a keep-forever site (0) keeps
// its ledger as it keeps its page views, and a soft-deleted site's rows leave with its hard delete 7 days
// later (ON DELETE CASCADE).
//
// A row's clock is its DECISION's (decided_at, added_at, a verdict's latest instant), not its visit's: a
// population or backfill conviction can come up to ~90 days after the visit (measured max 88), so the
// privacy policy says "from the decision".
//
// WHAT AN AGE RULE ALONE WOULD BREAK, and the guard that prevents each:
//
//   - a HOLD (cerberus_session_holds) is the proof a session still has stored, marked events. The
//     customer's blocked-traffic stats and the console read the verdict and scope row of every held
//     session (an age-only rule would turn them into reason "unknown"). No decision or scope row of a
//     held session goes, and no verdict a hold names. The events purge deletes holds at this same cutoff,
//     so the guard is normally already true; it keeps the sweep right when that purge lags or a session
//     spans the cutoff.
//   - a LIVE verdict (enforcing, not revoked, not lapsed) and its scope rows stay. The operator views read
//     them (EnforcedScope), and the rebuttal invariant R1 needs them: a re-mark under a live verdict must
//     never re-add a scope row that an accepted rebuttal removed.
//   - a verdict's age is its LATEST instant, GREATEST(promoted_at, expires_at, evidence_to, revoked_at),
//     never promoted_at alone: a standing seal is renewed in place every hour, so its promoted_at stays at
//     its first creation.
//   - a verdict goes only when none of its scope rows stays: scope.verdict_id is ON DELETE CASCADE, so
//     deleting it would silently take in-retention scope rows with it. The delete itself also refuses a
//     verdict that still has any scope row at all, so no scope row is ever removed by the cascade.
//   - a revoked standing cohort stays at least cerberus.StandingCohortWindowDays (90) after its
//     revocation, whatever its site's period: an operator's revocation is a tombstone the cohort maintainer
//     reads for that window, and would otherwise re-arm (matters only for periods under 90 days).
//
// The rows those guards keep past their cutoff are counted (Held), so the gap between the period and what
// is stored is measured, not assumed. Batches delete what is due NOW; nothing here ever un-expires (a
// lapsed verdict is never renewed), so a crash or a timeout leaves a state the next run continues from.

// The ledger tables and their rules.
const (
	sweepTableDecisions = "cerberus_decisions"
	sweepTableScope     = "cerberus_verdict_scope"
	sweepTableVerdicts  = "cerberus_verdicts"
	// ruleSitePeriod: past its site's own period.
	ruleSitePeriod = "site_period"
	// ruleSiteless: a verdict with no site, 12 months after its latest instant.
	ruleSiteless = "siteless"
)

// ledgerSitesCTE is every site whose ledgers are swept, with its cutoff: database.EventsRetentionCutoff's
// definition, months*365*24/12 hours (exactly months*730) before the run's clock, which is $1 in every
// statement that uses it. The interval holds HOURS only, so no time-zone or DST rule can move it. The
// months are the team's plan's retention, which the server mirrors into data_retention_months
// (database.SyncSiteRetentionMirror): pulse_retention cannot read sites.organization_id to resolve it.
const ledgerSitesCTE = `ledger_sites AS (
		SELECT s.id AS site_id,
		       $1::timestamptz - make_interval(hours => s.data_retention_months * 730) AS cutoff
		  FROM sites s
		 WHERE s.data_retention_months > 0 AND s.deleted_at IS NULL
	)`

// sessionHeldSQL: the bot filter still holds the session of row alias x (a decision or a scope row).
const sessionHeldSQL = `EXISTS (SELECT 1 FROM cerberus_session_holds h
		         WHERE h.site_id = x.site_id AND h.session_id = x.session_id)`

// verdictLiveSQL: verdict v is live at the run's clock ($1). The same three conditions EnforcedScope and
// the evaluator read; ExpireVerdicts' relabel can lag, so expires_at is checked, not state alone.
const verdictLiveSQL = `(v.state = 'enforcing' AND v.revoked_at IS NULL AND v.expires_at > $1)`

// verdictLastSQL is verdict v's latest instant, its retention clock.
const verdictLastSQL = `GREATEST(v.promoted_at, v.expires_at, v.evidence_to, COALESCE(v.revoked_at, '-infinity'::timestamptz))`

// verdictTombstoneSQL: verdict v is a standing cohort revoked after the tombstone floor, which is $3 in
// every verdict statement. It keeps every revoked standing cohort for the window, the maintainer's own
// revocations too: a superset of the tombstones OperatorRevokedStandingCohorts reads, on purpose (the
// reason lists move; the window does not).
const verdictTombstoneSQL = `(v.subject_kind = 'standing_cohort' AND v.revoked_at IS NOT NULL AND v.revoked_at > $3)`

// --- cerberus_decisions --------------------------------------------------------------------------

// decisionsPastFROM is every decision past its site's cutoff, alias x, its site's row ls.
const decisionsPastFROM = `cerberus_decisions x JOIN ledger_sites ls ON ls.site_id = x.site_id
		 WHERE x.decided_at < ls.cutoff`

// decisionsMeasureSQL measures cerberus_decisions in one statement: rows, due, held, oldest decision.
const decisionsMeasureSQL = `
	WITH ` + ledgerSitesCTE + `,
	past AS (SELECT ` + sessionHeldSQL + ` AS held FROM ` + decisionsPastFROM + `)
	SELECT (SELECT count(*) FROM cerberus_decisions),
	       (SELECT count(*) FROM past WHERE NOT held),
	       (SELECT count(*) FROM past WHERE held),
	       (SELECT min(decided_at) FROM cerberus_decisions)`

// decisionsDeleteSQL deletes up to $2 due decisions, oldest first. Decisions are never updated, so the
// selection cannot be overtaken by a concurrent write to the same row.
const decisionsDeleteSQL = `
	WITH ` + ledgerSitesCTE + `
	DELETE FROM cerberus_decisions
	 WHERE id IN (SELECT x.id FROM ` + decisionsPastFROM + `
	                 AND NOT ` + sessionHeldSQL + `
	               ORDER BY x.decided_at
	               LIMIT $2)`

func measureDecisions(ctx context.Context, tx *sql.Tx, cut SweepCutoffs) (SweepTableState, error) {
	st := SweepTableState{Table: sweepTableDecisions}
	var due int64
	var oldest sql.NullTime
	if err := tx.QueryRowContext(ctx, decisionsMeasureSQL, cut.Now).Scan(&st.Rows, &due, &st.Held, &oldest); err != nil {
		return st, err
	}
	st.Due = []SweepRuleRows{{Rule: ruleSitePeriod, Rows: due}}
	st.Oldest = utcOrNil(oldest)
	return st, nil
}

func deleteDecisionsBatch(ctx context.Context, tx *sql.Tx, cut SweepCutoffs, limit int) (batchResult, error) {
	return execBatch(ctx, tx, decisionsDeleteSQL, cut.Now, limit)
}

// --- cerberus_verdict_scope ----------------------------------------------------------------------

// scopeKeptSQL: scope row x stays though it is past its site's cutoff: its session is held, or its
// verdict is still live.
const scopeKeptSQL = `(` + sessionHeldSQL + `
	    OR EXISTS (SELECT 1 FROM cerberus_verdicts v WHERE v.id = x.verdict_id AND ` + verdictLiveSQL + `))`

// scopePastFROM is every scope row past its site's cutoff, alias x.
const scopePastFROM = `cerberus_verdict_scope x JOIN ledger_sites ls ON ls.site_id = x.site_id
		 WHERE x.added_at < ls.cutoff`

const scopeMeasureSQL = `
	WITH ` + ledgerSitesCTE + `,
	past AS (SELECT ` + scopeKeptSQL + ` AS kept FROM ` + scopePastFROM + `)
	SELECT (SELECT count(*) FROM cerberus_verdict_scope),
	       (SELECT count(*) FROM past WHERE NOT kept),
	       (SELECT count(*) FROM past WHERE kept),
	       (SELECT min(added_at) FROM cerberus_verdict_scope)`

// scopeDeleteSQL deletes up to $2 due scope rows by their primary key, oldest first. A concurrent rebuttal
// writes rebutted_at, which no guard reads, and a lapsed verdict is never live again, so the selection
// cannot be overtaken.
const scopeDeleteSQL = `
	WITH ` + ledgerSitesCTE + `
	DELETE FROM cerberus_verdict_scope
	 WHERE (verdict_id, site_id, session_id) IN (
	       SELECT x.verdict_id, x.site_id, x.session_id FROM ` + scopePastFROM + `
	          AND NOT ` + scopeKeptSQL + `
	        ORDER BY x.added_at
	        LIMIT $2)`

func measureScope(ctx context.Context, tx *sql.Tx, cut SweepCutoffs) (SweepTableState, error) {
	st := SweepTableState{Table: sweepTableScope}
	var due int64
	var oldest sql.NullTime
	if err := tx.QueryRowContext(ctx, scopeMeasureSQL, cut.Now).Scan(&st.Rows, &due, &st.Held, &oldest); err != nil {
		return st, err
	}
	st.Due = []SweepRuleRows{{Rule: ruleSitePeriod, Rows: due}}
	st.Oldest = utcOrNil(oldest)
	return st, nil
}

func deleteScopeBatch(ctx context.Context, tx *sql.Tx, cut SweepCutoffs, limit int) (batchResult, error) {
	return execBatch(ctx, tx, scopeDeleteSQL, cut.Now, limit)
}

// --- cerberus_verdicts ---------------------------------------------------------------------------

// verdictScopeStaysSQL: verdict v has a scope row that is NOT due, so it stays after the scope step: its
// site has no swept period, it is inside that period, or its session is held. (Whether v is live is
// asked by verdictKeptSQL itself.) This is the preview's view of "no scope row left", so the brake counts
// the verdicts the scope step frees in the same run.
const verdictScopeStaysSQL = `EXISTS (
		SELECT 1 FROM cerberus_verdict_scope x
		  LEFT JOIN ledger_sites lx ON lx.site_id = x.site_id
		 WHERE x.verdict_id = v.id
		   AND (lx.site_id IS NULL OR x.added_at >= lx.cutoff OR ` + sessionHeldSQL + `))`

// verdictKeptSQL: verdict v stays though it is past its cutoff.
const verdictKeptSQL = `(` + verdictLiveSQL + `
	        OR ` + verdictTombstoneSQL + `
	        OR EXISTS (SELECT 1 FROM cerberus_session_holds h WHERE h.verdict_id = v.id)
	        OR ` + verdictScopeStaysSQL + `)`

// verdictClocksCTE is every verdict a rule could take, with its cutoff and whether a guard keeps it: a
// site verdict of a swept site against that site's cutoff, a verdict with no site against $2. A verdict
// of a keep-forever or soft-deleted site is not in it at all.
const verdictClocksCTE = `verdict_clocks AS (
		SELECT v.id,
		       (v.scope_site_id IS NULL) AS siteless,
		       ` + verdictLastSQL + ` AS last_at,
		       CASE WHEN v.scope_site_id IS NULL THEN $2::timestamptz ELSE ls.cutoff END AS cutoff,
		       ` + verdictKeptSQL + ` AS kept
		  FROM cerberus_verdicts v
		  LEFT JOIN ledger_sites ls ON ls.site_id = v.scope_site_id
		 WHERE v.scope_site_id IS NULL OR ls.site_id IS NOT NULL
	)`

const verdictsMeasureSQL = `
	WITH ` + ledgerSitesCTE + `,
	` + verdictClocksCTE + `
	SELECT (SELECT count(*) FROM cerberus_verdicts),
	       count(*) FILTER (WHERE NOT siteless AND last_at < cutoff AND NOT kept),
	       count(*) FILTER (WHERE siteless AND last_at < cutoff AND NOT kept),
	       count(*) FILTER (WHERE last_at < cutoff AND kept),
	       (SELECT min(` + verdictLastSQL + `) FROM cerberus_verdicts v)
	  FROM verdict_clocks`

// verdictsDeleteSQL deletes up to $5 due verdicts of one rule ($4: the site-less ones or not), longest
// lapsed first. Two layers, on purpose:
//
//   - the selection additionally refuses a verdict with ANY scope row left: after the scope step it is
//     the same set as the preview's, and if that step did not finish, the verdict waits rather than
//     cascading its scope rows away uncounted.
//   - the DELETE re-states the row's own conditions against the verdict it locks. A revocation or a
//     relabel committing between the selection and the delete makes Postgres re-check the WHERE clause
//     on the new row version, so a verdict revoked a moment ago (its latest instant now) is not deleted.
const verdictsDeleteSQL = `
	WITH ` + ledgerSitesCTE + `,
	` + verdictClocksCTE + `,
	due AS (
		SELECT vc.id, vc.cutoff FROM verdict_clocks vc
		 WHERE vc.siteless = $4 AND vc.last_at < vc.cutoff AND NOT vc.kept
		   AND NOT EXISTS (SELECT 1 FROM cerberus_verdict_scope x WHERE x.verdict_id = vc.id)
		 ORDER BY vc.last_at
		 LIMIT $5
	)
	DELETE FROM cerberus_verdicts v
	 USING due
	 WHERE v.id = due.id
	   AND ` + verdictLastSQL + ` < due.cutoff
	   AND NOT ` + verdictLiveSQL + `
	   AND NOT ` + verdictTombstoneSQL

func measureVerdicts(ctx context.Context, tx *sql.Tx, cut SweepCutoffs) (SweepTableState, error) {
	st := SweepTableState{Table: sweepTableVerdicts}
	var sited, siteless int64
	var oldest sql.NullTime
	if err := tx.QueryRowContext(ctx, verdictsMeasureSQL, cut.Now, cut.SitelessVerdict, cut.StandingTombstone).
		Scan(&st.Rows, &sited, &siteless, &st.Held, &oldest); err != nil {
		return st, err
	}
	st.Due = []SweepRuleRows{{Rule: ruleSitePeriod, Rows: sited}, {Rule: ruleSiteless, Rows: siteless}}
	st.Oldest = utcOrNil(oldest)
	return st, nil
}

// deleteVerdictsBatch is one rule's batch: the verdicts with no site, or those of a swept site.
func deleteVerdictsBatch(siteless bool) func(context.Context, *sql.Tx, SweepCutoffs, int) (batchResult, error) {
	return func(ctx context.Context, tx *sql.Tx, cut SweepCutoffs, limit int) (batchResult, error) {
		return execBatch(ctx, tx, verdictsDeleteSQL, cut.Now, cut.SitelessVerdict, cut.StandingTombstone, siteless, limit)
	}
}

// --- shared --------------------------------------------------------------------------------------

// execBatch runs one row-counted delete; its limit is its last argument and counts rows.
func execBatch(ctx context.Context, tx *sql.Tx, stmt string, args ...any) (batchResult, error) {
	res, err := tx.ExecContext(ctx, stmt, args...)
	if err != nil {
		return batchResult{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return batchResult{}, err
	}
	return batchResult{rows: n, units: n}, nil
}

// utcOrNil is a nullable timestamp in UTC, or nil.
func utcOrNil(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	u := t.Time.UTC()
	return &u
}
