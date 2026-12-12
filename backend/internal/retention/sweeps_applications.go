package retention

import (
	"context"
	"database/sql"
	"fmt"
)

// Programme applications (opensource_applications, both the open-source and the startups programme).
// Ruled 19-10-2026 06:54 (design §3.2, §4.5): an approved and claimed application is kept while its plan
// runs and 12 months after the grant ends; a denied or never-claimed one 12 months after the decision.
// The table holds what a person wrote to us in plain text (contact_email, project, description), and
// nothing else deletes it (migration 175: "Nothing sweeps this table").
//
// WHERE A GRANT'S END LIVES, measured 19-10-2026. The claim grants the plan with an end date,
// organization_billing.grant_expires_on, written only by AdminGrantPlan and never enforced: reaching it
// downgrades nothing (migration 142), so "the plan runs" is the entitlement, not the date. And deleting
// the team erases the billing row (DeleteTeamCascade), then 90 days later its org_deleted audit row. So
// the end is stamped on the application itself, grant_ended_at (migration 244), by this sweep:
//
//   - the plan RUNS while the team exists and its billing row carries the programme's plan, entitled
//     (applicationPlanRunsSQL). A grant past its date that nobody renewed still runs, so the record of
//     whom to ask stays with it.
//   - clock "start": a claimed application whose plan no longer runs and that has no stamp gets one: the
//     team's org_deleted instant when the team is gone and that row still exists, else the run's clock.
//     Daily, so at most about a day late, never early.
//   - clock "clear": a stamped application whose plan runs again (a restored team, a re-grant) loses it.
//
// The three rules, 12 calendar months each:
//
//   - grant_ended: a claimed application 12 months after its stamp, while its plan still does not run.
//   - decided: a denied application, or an approved one that never named a team, 12 months after the
//     decision, but never while its claim link still works: an operator can re-send the link at any age
//     and it lives 30 days, so a re-send in the last 30 days keeps the row until the link expires (Held
//     counts these). The only reader outside Warden's queue is that link.
//   - undecided: never decided (none exist), 12 months after it was written.
//
// Every statement asks about rows decided or written before the run's clock (decided_at / created_at <=
// $1). A no-op in production, where both are always in the past; it is what lets the DB-backed tests'
// clock in 2001 see their own rows and nothing CI's other suites left behind.

const (
	sweepTableApplications = "opensource_applications"
	ruleGrantEnded         = "grant_ended"
	ruleDecided            = "decided"
	ruleUndecided          = "undecided"
	clockStart             = "start"
	clockClear             = "clear"
)

// applicationLinkedSQL: application a named a team, by its claim or by hand.
const applicationLinkedSQL = `(a.claimed_at IS NOT NULL OR a.organization_id IS NOT NULL)`

// applicationPlanRunsSQL: application a's team exists and is entitled to the programme's plan. The plan is
// the application's kind as internal/api's planForKind maps it (startups -> startups, nonprofit -> nonprofit,
// anything else -> opensource). Entitled is billing.ResolveEntitlement's entitled set: active, trialing, past_due (a grant
// has no provider subscription; canceled and the empty status resolve to the free tier).
// TestApplicationPlanRunsMatchesTheEntitlement pins the statuses to that function.
const applicationPlanRunsSQL = `EXISTS (
		SELECT 1 FROM organizations o
		  JOIN organization_billing b ON b.organization_id = o.id
		 WHERE o.id = a.organization_id
		   AND b.plan_id = CASE a.kind WHEN 'startups' THEN 'startups' WHEN 'nonprofit' THEN 'nonprofit' ELSE 'opensource' END
		   AND b.subscription_status IN ('active', 'trialing', 'past_due'))`

// The rules' conditions on application a. $1 is the run's clock, $2 the 12-month cutoff.
const (
	applicationGrantEndedDueSQL = `a.status = 'approved' AND a.decided_at <= $1 AND ` + applicationLinkedSQL + `
	   AND a.grant_ended_at < $2 AND NOT ` + applicationPlanRunsSQL
	applicationDecidedDueSQL = `a.decided_at < $2
	   AND (a.status = 'denied'
	        OR (a.status = 'approved' AND NOT ` + applicationLinkedSQL + `
	            AND (a.claim_expires_at IS NULL OR a.claim_expires_at <= $1)))`
	applicationUndecidedDueSQL = `a.status = 'pending' AND a.created_at <= $1 AND a.created_at < $2`
	// applicationHeldSQL: past its 12 months after the decision, kept only because its claim link works.
	applicationHeldSQL = `a.status = 'approved' AND NOT ` + applicationLinkedSQL + `
	   AND a.decided_at < $2 AND a.claim_expires_at > $1`
	// The clocks: a claimed application whose plan stopped and has no stamp, and a stamped one whose
	// plan runs again.
	applicationClockStartSQL = `a.status = 'approved' AND a.decided_at <= $1 AND ` + applicationLinkedSQL + `
	   AND a.grant_ended_at IS NULL AND NOT ` + applicationPlanRunsSQL
	applicationClockClearSQL = `a.decided_at <= $1 AND a.grant_ended_at IS NOT NULL AND ` + applicationPlanRunsSQL
)

// applicationsMeasureSQL measures the table in one statement. $1 is the run's clock, $2 the cutoff.
const applicationsMeasureSQL = `
	SELECT count(*),
	       count(*) FILTER (WHERE ` + applicationGrantEndedDueSQL + `),
	       count(*) FILTER (WHERE ` + applicationDecidedDueSQL + `),
	       count(*) FILTER (WHERE ` + applicationUndecidedDueSQL + `),
	       count(*) FILTER (WHERE ` + applicationHeldSQL + `),
	       count(*) FILTER (WHERE ` + applicationClockStartSQL + `),
	       count(*) FILTER (WHERE ` + applicationClockClearSQL + `),
	       min(created_at)
	  FROM opensource_applications a`

// applicationClockStartStmt stamps the clocks that start. The instant is a deleted team's FIRST
// org_deleted row written at or after the claim (an earlier one would be an aborted deletion from before
// 25-08-2026, when the cascade still wrote its marker first; F-D6), when the team is gone and that row
// still exists; else the run's clock. LEAST keeps a row written a moment ago by a clock ahead of the
// run's from stamping the future.
const applicationClockStartStmt = `
	UPDATE opensource_applications a
	   SET grant_ended_at = LEAST($1::timestamptz, COALESCE(
	         (SELECT min(l.occurred_at) FROM org_audit_log l
	           WHERE l.org_id = a.organization_id AND l.action = 'org_deleted'
	             AND l.occurred_at >= COALESCE(a.claimed_at, a.decided_at)
	             AND NOT EXISTS (SELECT 1 FROM organizations o WHERE o.id = a.organization_id)),
	         $1::timestamptz))
	 WHERE ` + applicationClockStartSQL

const applicationClockClearStmt = `
	UPDATE opensource_applications a SET grant_ended_at = NULL WHERE ` + applicationClockClearSQL

// applicationsDeleteSQL deletes up to $3 rows under one rule (%[1]s, its condition), oldest first. The
// condition is stated twice: once to select, and once against the row the DELETE locks, so an operator
// re-sending a claim link while the batch runs (a new claim_expires_at) is seen and the row kept.
const applicationsDeleteSQL = `
	DELETE FROM opensource_applications a
	 WHERE a.id IN (SELECT a.id FROM opensource_applications a WHERE %[1]s ORDER BY a.created_at LIMIT $3)
	   AND %[1]s`

func measureApplications(ctx context.Context, tx *sql.Tx, cut SweepCutoffs) (SweepTableState, error) {
	st := SweepTableState{Table: sweepTableApplications}
	var ended, decided, undecided, start, clear int64
	var oldest sql.NullTime
	if err := tx.QueryRowContext(ctx, applicationsMeasureSQL, cut.Now, cut.Application).
		Scan(&st.Rows, &ended, &decided, &undecided, &st.Held, &start, &clear, &oldest); err != nil {
		return st, err
	}
	st.Due = []SweepRuleRows{{Rule: ruleGrantEnded, Rows: ended}, {Rule: ruleDecided, Rows: decided}, {Rule: ruleUndecided, Rows: undecided}}
	st.Clocks = []SweepRuleRows{{Rule: clockStart, Rows: start}, {Rule: clockClear, Rows: clear}}
	st.Oldest = utcOrNil(oldest)
	return st, nil
}

// settleApplicationClocks starts, then clears, in one transaction; counts in clockChanges' order.
func settleApplicationClocks(ctx context.Context, tx *sql.Tx, cut SweepCutoffs) ([]int64, error) {
	counts := make([]int64, 0, 2)
	for _, stmt := range []string{applicationClockStartStmt, applicationClockClearStmt} {
		res, err := tx.ExecContext(ctx, stmt, cut.Now)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		counts = append(counts, n)
	}
	return counts, nil
}

// deleteApplicationsBatch is one rule's batch.
func deleteApplicationsBatch(cond string) func(context.Context, *sql.Tx, SweepCutoffs, int) (batchResult, error) {
	stmt := fmt.Sprintf(applicationsDeleteSQL, cond)
	return func(ctx context.Context, tx *sql.Tx, cut SweepCutoffs, limit int) (batchResult, error) {
		return execBatch(ctx, tx, stmt, cut.Now, cut.Application, limit)
	}
}
