package retention

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

)

// The retention sweeps: one run a day (cmd/retention-sweeps, the pulse-retention CronJob) that enforces
// the retention periods the privacy policy publishes for records in the Postgres database `pulse`, then
// exits. Design: an internal note (§2, §3.1, §3.2, §3.4). Every
// measured fact about the tables it sweeps: an internal note*.json.
//
// It runs OUTSIDE the server, on purpose. Only a separate process can hold a separate credential
// (pulse_retention, holding exactly sweepGrantsSQL), it runs once a day at a chosen hour instead of at
// every pod start on two replicas, and the CronJob's own kube-state-metrics series say when it stopped,
// which the in-process purgers in this package cannot.
//
// Eight tables, in this order (newSweeper says why the order matters):
//
//   - opensource_applications (sweeps_applications.go): first the clocks (when a claimed application's
//     grant ended), then three rules: grant_ended (12 months after the grant ended), decided (a denied or
//     never-claimed application, 12 months after the decision) and undecided (12 months after it was
//     written).
//   - org_audit_log: deleted_team, every row of a team that no longer exists once the team's EARLIEST
//     org_deleted row is older than 90 days, per team, all of a team's rows in one statement; then age,
//     every row older than 12 calendar months.
//   - cerberus_decisions, cerberus_verdict_scope, cerberus_verdicts (sweeps_ledgers.go): the bot
//     filter's ledgers, each site's own period (site_period), and a verdict with no site 12 months after
//     its latest instant (siteless).
//   - team_sealed_names, team_sealed_emails, team_identity_keys (sweeps_team_names.go): end-to-end
//     encrypted team names, and members' email addresses sealed for owners and admins. A row a person
//     sealed for their teammates, 12 months after they left the team (sender_left); and every table's rows
//     of an erased person (erased), the backstop of the erase step.
//
// Every run measures first (the preview), refuses a mass delete (the brake), deletes in small batches,
// each in its own transaction, and measures again (the verify): with -apply, any row still past its
// period afterwards fails the run, and so does a claimed application whose clock the run left unsettled.

// The ruled periods. CONSTANTS, not environment knobs: a mis-set or missing variable must not be able to
// stop a sweep quietly, and the overdue gauge is computed from these same values, so it cannot be hidden
// by one either. TestSweepPeriodsArePinned pins both. Changing one is a change to the privacy policy's
// §12 row first, and to this code second.
const (
	// orgAuditRetentionMonths: org_audit_log rows are kept 12 CALENDAR months (time.AddDate, so a
	// window that spans 29 February is a day longer than 365 days).
	orgAuditRetentionMonths = 12
	// deletedTeamGraceDays: a deleted team's whole log goes 90 days after the deletion.
	deletedTeamGraceDays = 90
	// applicationRetentionMonths: a programme application is kept 12 calendar months after its clock (the
	// grant's end, the decision, or for one never decided its creation).
	applicationRetentionMonths = 12
	// sitelessVerdictRetentionMonths: a bot-filter verdict with no site (scope_site_id NULL) is kept 12
	// calendar months after its latest instant (ruled 19-10-2026 06:54, design §4.4). The ledgers' rows
	// that have a site follow that site's own period instead, its team's plan's retention, not a
	// constant: ledgerSitesCTE.
	sitelessVerdictRetentionMonths = 12
	// teamNamesKeptRetentionMonths: a sealed team name whose sender left the team is kept 12 calendar
	// months after the departure (ruled 07-11-2026, R54), the age at which the audit log's own age rule
	// has removed every entry that could name the person. A sealed email (migration 264) is kept exactly
	// as long, by ruling (08-11-2026, R75: "like names"), so the two share this period and its cutoff.
	teamNamesKeptRetentionMonths = 12
)

// sweepsLockKey is the Postgres advisory-lock key that stops two runs overlapping: the schedule and a
// hand-made `kubectl create job --from=cronjob/...`, say. A fixed value nothing else in this database
// uses. The other single-bigint keys are daystatebuilder's builderLockKey (9660260) and, until 26-11-2026,
// the previous bot filter's sweep locks (8215031 to 8215044, deleted with its code); 4207, 4208 and the journeys, site-events, MCP, session-hold
// and holds-mirror classes are two-int locks, a separate keyspace. TestSweepsLockKeyIsUnused pins it.
const sweepsLockKey int64 = 7406150

// Batches. The tables are small (on 19-10-2026: 544 audit rows, about 3 a day; 22,161 decisions, about
// 316 a day; 3,477 verdicts; 3,515 scope rows; 2 applications), so these bound the lock each statement
// holds rather than the run's length.
const (
	// sweepTeamBatch: the deleted_team rule deletes every row of up to this many teams per statement.
	sweepTeamBatch = 50
	// sweepRowBatch: the age rule and the applications' rules delete up to this many rows per statement.
	sweepRowBatch = 500
	// sweepLedgerBatch: each ledger rule deletes up to this many rows per statement. Larger than the audit
	// log's, because a customer lowering a site's period makes thousands of a site's rows due at once
	// (the brake then asks for an allowance first); 2,000 short rows per statement stays far inside the
	// statement timeout.
	sweepLedgerBatch = 2000
	// sweepPause between two batches of one rule: the sweep is never in a hurry.
	sweepPause = 200 * time.Millisecond
	// Every batch runs in its own transaction under these (SET LOCAL). A DELETE takes ROW EXCLUSIVE,
	// which queues behind a migration's ACCESS EXCLUSIVE; the lock_timeout makes the sweep give up
	// instead of making every request that touches the table queue behind it.
	sweepLockTimeout      = "5s"
	sweepStatementTimeout = "30s"
	// maxSweepBatches bounds one rule's loop. A rule that has not reached a short batch by then is not
	// converging (rows become due as fast as it deletes them), so the run stops and fails.
	maxSweepBatches = 10000
)

// The brake. A run that would delete more than brakeMaxRows rows in total, or more than half of a table
// that holds brakeMinTableRows rows or more, deletes nothing unless RETENTION_SWEEP_ALLOW names the
// exact total the preview reports. The first run on production data deletes 120 rows of 544 (measured
// 19-10-2026), so the brake does not stop it; a bug that makes every team look deleted, or a cutoff in
// the future, would be stopped. TestSweepBrake pins both thresholds.
//
// ⏰ ONE REFUSAL IS EXPECTED, ON A KNOWN DATE: 2,343 of the site-less verdicts (ported referrer_domain
// rows, no scope row, no hold) lapsed within 9 ms of each other on 24-08-2026 19:33:33 UTC (measured
// 19-10-2026), so all of them fall due together at the 25-08-2027 03:55 UTC run: more than brakeMaxRows,
// and more than half of cerberus_verdicts. That run is refused BY DESIGN; read its report and run it once
// with RETENTION_SWEEP_ALLOW set to the total it names. A threshold that waved a "known" cohort through
// would be the special case the brake exists to refuse.
const (
	brakeMaxRows      int64 = 2000
	brakeMinTableRows int64 = 200
)

// The table and rule names: log fields, the report and the pushed gauges' labels.
const (
	sweepTableOrgAuditLog = "org_audit_log"
	ruleDeletedTeam       = "deleted_team"
	ruleAge               = "age"
)

// sweepGrantsSQL is every privilege the sweeps' login, pulse_retention, holds in database `pulse`, and
// all it needs. The advisory lock, SET LOCAL and current_user need nothing. CONNECT is granted by the
// database's CONNECT gate (Infra/Kubernetes/workloads/postgres-main/pulse-connect-gate.sql), not here.
//
//   - org_audit_log (whole table) and organizations.id: the audit log's rules, and the applications'
//     clock (a deleted team's org_deleted instant).
//   - the ledgers, the applications and the billing row: ONLY the columns the rules read. A statement
//     that names any other column is refused, so the deleter cannot read what it deletes: a decision's
//     evidence (basis), a verdict's grounds, an applicant's email, project or description.
//   - sites and cerberus_session_holds: read for the cutoffs and the hold guard, never written. Holds
//     are the events purge's to delete, and only a write would fire their change trigger.
//   - UPDATE on opensource_applications.grant_ended_at alone: the applications' clock (migration 244).
//   - team_sealed_names, team_sealed_emails and team_identity_keys (migrations 260, 264): ONLY the ids
//     and the departure, never a key, a key id, a tag or a sealed row; deleted_users' id and instant for
//     the erased rules. A key row's delete cascades its sealed rows as the table's owner, so it needs
//     nothing more.
//
// No SELECT ... FOR UPDATE anywhere: it needs UPDATE on the table (measured 19-10-2026), and the strict
// verify would fail a run that skipped a locked row anyway.
//
// 🔴 THIS IS THE SOURCE OF THE HAND-APPLIED GRANT FILE, and TestRetentionSweepsRunUnderTheProductionGrants
// runs the whole sweep under a throwaway role holding exactly these lines and nothing else. That test
// is the only check they get: CI connects as a superuser, which no privilege error ever reaches, so a
// grant missing here passes every other test and fails the first production run.
const sweepGrantsSQL = `GRANT SELECT, DELETE ON org_audit_log TO pulse_retention;
GRANT SELECT (id) ON organizations TO pulse_retention;
GRANT SELECT (id, data_retention_months, deleted_at) ON sites TO pulse_retention;
GRANT SELECT (site_id, session_id, verdict_id) ON cerberus_session_holds TO pulse_retention;
GRANT SELECT (id, site_id, session_id, decided_at), DELETE ON cerberus_decisions TO pulse_retention;
GRANT SELECT (verdict_id, site_id, session_id, added_at), DELETE ON cerberus_verdict_scope TO pulse_retention;
GRANT SELECT (id, subject_kind, scope_site_id, state, promoted_at, expires_at, evidence_to, revoked_at), DELETE ON cerberus_verdicts TO pulse_retention;
GRANT SELECT (id, kind, status, created_at, decided_at, claim_expires_at, claimed_at, organization_id, grant_ended_at), UPDATE (grant_ended_at), DELETE ON opensource_applications TO pulse_retention;
GRANT SELECT (organization_id, plan_id, subscription_status) ON organization_billing TO pulse_retention;
GRANT SELECT (organization_id, sender_id, recipient_id, sender_left_at), DELETE ON team_sealed_names TO pulse_retention;
GRANT SELECT (organization_id, sender_id, recipient_id, sender_left_at), DELETE ON team_sealed_emails TO pulse_retention;
GRANT SELECT (user_id), DELETE ON team_identity_keys TO pulse_retention;
GRANT SELECT (user_id, deleted_at) ON deleted_users TO pulse_retention;
`

// orgAuditDeletedTeamsCTE selects the teams the deleted_team rule takes. The preview and the delete share
// it, so the two cannot disagree about which teams they mean. A team counts as deleted only when BOTH
// hold:
//
//   - no row in organizations carries its id. Team deletion is a hard delete, so an absent row is a
//     deleted team; a live team, a team restored from a backup, and a team whose deletion aborted after
//     writing its marker (before F-D6 the cascade wrote it first, team_delete.go) keep their log.
//   - its EARLIEST org_deleted row is older than the cutoff ($1). The earliest, because a team can carry
//     several (14 do in production: the old webhook path and a re-run of the cascade each wrote one), and
//     the first is when it was deleted. Since migration 200 dropped the tombstone table, these rows are
//     the only record of that moment.
//
// A deleted team with no org_deleted row at all (4 in production, from a lost best-effort audit write)
// is not this rule's: its rows fall to the 12-month rule.
const orgAuditDeletedTeamsCTE = `deleted_teams AS (
		SELECT m.org_id, m.deleted_at
		  FROM (SELECT org_id, min(occurred_at) AS deleted_at
		          FROM org_audit_log
		         WHERE action = 'org_deleted'
		         GROUP BY org_id) m
		 WHERE m.deleted_at < $1
		   AND NOT EXISTS (SELECT 1 FROM organizations o WHERE o.id = m.org_id)
	)`

// orgAuditPreviewSQL measures the table in ONE statement, so every number comes from one snapshot. The
// age count leaves the deleted teams' rows out: the deleted_team rule runs first and takes them, so the
// two counts are what the two rules will delete, and their sum is every row past its period. $1 is the
// deleted-team cutoff, $2 the age cutoff.
const orgAuditPreviewSQL = `
	WITH ` + orgAuditDeletedTeamsCTE + `
	SELECT (SELECT count(*) FROM org_audit_log),
	       (SELECT count(*) FROM deleted_teams),
	       (SELECT count(*) FROM org_audit_log l
	         WHERE EXISTS (SELECT 1 FROM deleted_teams d WHERE d.org_id = l.org_id)),
	       (SELECT count(*) FROM org_audit_log l
	         WHERE l.occurred_at < $2
	           AND NOT EXISTS (SELECT 1 FROM deleted_teams d WHERE d.org_id = l.org_id)),
	       (SELECT min(occurred_at) FROM org_audit_log)`

// orgAuditDeleteDeletedTeamsSQL deletes every row of up to $2 deleted teams, the longest-deleted first,
// in one statement. Per team and never per row: a row-batched delete could take a team's org_deleted
// marker first and strand its other rows, which would then wait 12 months under the age rule. A row a
// writer adds for one of these teams after the statement's snapshot (a late import finishing, an
// operator's grant) is not seen; it outlives its marker and ages out under the age rule.
const orgAuditDeleteDeletedTeamsSQL = `
	WITH ` + orgAuditDeletedTeamsCTE + `,
	batch AS (
		SELECT org_id FROM deleted_teams ORDER BY deleted_at, org_id LIMIT $2
	),
	deleted AS (
		DELETE FROM org_audit_log l
		 USING batch b
		 WHERE l.org_id = b.org_id
		RETURNING l.org_id
	)
	SELECT count(*), count(DISTINCT org_id) FROM deleted`

// orgAuditDeleteAgedSQL deletes up to $2 rows older than the age cutoff ($1), oldest first. Keyed on the
// primary key, not ctid: a concurrent actor_email scrub (the only UPDATE this table sees, on a user
// erasure) moves a row to a new ctid, which a ctid-keyed batch could then skip or miss.
const orgAuditDeleteAgedSQL = `
	DELETE FROM org_audit_log
	 WHERE id IN (SELECT id FROM org_audit_log
	               WHERE occurred_at < $1
	               ORDER BY occurred_at
	               LIMIT $2)`

// ErrSweepRefused is returned when the brake stopped the run before any delete (exit code 2). The report
// says why and which allowance would let exactly this run through.
var ErrSweepRefused = errors.New("retention sweep refused by the brake")

// ErrSweepOverdue is returned when, after an -apply run's deletes, rows are still past their period, or a
// claimed application's clock is still unsettled. The deletes and the verify use the same cutoffs and the
// same selection, so this means a writer is backdating rows faster than the sweep removes them, or the
// two statements have drifted apart.
var ErrSweepOverdue = errors.New("rows are still past their retention period after the sweep")

// SweepOptions is one run's input.
type SweepOptions struct {
	// Apply deletes. Without it the run measures, evaluates the brake and reports, and changes nothing.
	Apply bool
	// Allow is RETENTION_SWEEP_ALLOW: the exact number of rows an operator allows a run the brake would
	// refuse to delete. nil when it is not set. It never widens anything: a run the brake does not stop
	// ignores it, and a run whose total differs from it is refused.
	Allow *int64
	// Now is the run's clock. The cutoffs are computed from it once, in UTC, and passed to every
	// statement as parameters; nothing compares against the database's now(). Zero means time.Now().
	Now time.Time
}

// SweepCutoffs are one run's cutoffs, computed once from its clock.
type SweepCutoffs struct {
	// Now is the run's clock. Every "is it still live" question (a verdict not lapsed, a claim link not
	// expired) is asked of it, and each site's ledger cutoff is computed from it in SQL (ledgerSitesCTE),
	// so no statement reads the database's own now().
	Now time.Time
	// AuditAge: org_audit_log rows that occurred before it are past their 12 months.
	AuditAge time.Time
	// DeletedTeam: a deleted team whose earliest org_deleted row occurred before it is past its 90 days.
	DeletedTeam time.Time
	// Application: an application whose clock (the grant's end, the decision, or its creation) is before
	// it is past its 12 months.
	Application time.Time
	// SitelessVerdict: a verdict with no site whose latest instant is before it is past its 12 months.
	SitelessVerdict time.Time
	// StandingTombstone: a standing-cohort verdict revoked after it was still a tombstone the previous
	// filter's cohort maintainer read over its 90-day window (standingTombstoneDays), so it stays
	// whatever its site's period. Unchanged until the previous filter's tables are dropped.
	StandingTombstone time.Time
	// SenderLeft: a sealed team name or email whose sender left the team before it is past its 12 months.
	SenderLeft time.Time
}

// standingTombstoneDays is the previous filter's standing-cohort window (its cohort maintainer read revoked
// standing verdicts that far back); its code is deleted, its tables stay until Cerberus v2's PR 3.
const standingTombstoneDays = 90

// sweepCutoffsAt computes the cutoffs from the compiled periods, in UTC.
func sweepCutoffsAt(now time.Time) SweepCutoffs {
	now = now.UTC()
	return SweepCutoffs{
		Now:               now,
		AuditAge:          now.AddDate(0, -orgAuditRetentionMonths, 0),
		DeletedTeam:       now.AddDate(0, 0, -deletedTeamGraceDays),
		Application:       now.AddDate(0, -applicationRetentionMonths, 0),
		SitelessVerdict:   now.AddDate(0, -sitelessVerdictRetentionMonths, 0),
		StandingTombstone: now.AddDate(0, 0, -standingTombstoneDays),
		SenderLeft:        now.AddDate(0, -teamNamesKeptRetentionMonths, 0),
	}
}

// SweepRuleRows is a count of rows for one rule.
type SweepRuleRows struct {
	Rule string
	Rows int64
}

// SweepTableState is one table as one read-only pass measured it.
type SweepTableState struct {
	Table string
	// Rows is every row in the table.
	Rows int64
	// Due is, per rule and in the order the rules run, the rows the rule would delete now.
	Due []SweepRuleRows
	// Teams is how many deleted teams the deleted_team rule would take (org_audit_log only).
	Teams int64
	// Held is how many rows are past their period but kept by a guard: a session the bot filter still
	// holds, a verdict still live, an operator's tombstone, a claim link still live. Never due, never
	// overdue; measured so the gap between the period and what is stored is a number, not a guess.
	Held int64
	// Clocks is, for a table whose period starts at an event the sweep records itself
	// (opensource_applications: the end of a claimed grant), the clock changes the next -apply run makes,
	// per change ("start", "clear"). nil for a table without clocks. After a sound -apply run, all 0.
	Clocks []SweepRuleRows
	// Oldest is the oldest row's clock: the timestamp its period counts from (for a verdict, its latest
	// instant); nil when the table is empty.
	Oldest *time.Time
}

// Overdue is every row of the table still past its period: the sum of Due, whose counts never overlap.
func (s SweepTableState) Overdue() int64 {
	var n int64
	for _, d := range s.Due {
		n += d.Rows
	}
	return n
}

// Unsettled is how many clock changes the table still waits for: the sum of Clocks.
func (s SweepTableState) Unsettled() int64 {
	var n int64
	for _, c := range s.Clocks {
		n += c.Rows
	}
	return n
}

// DueFor is what one rule would delete now; 0 for a rule the table does not have.
func (s SweepTableState) DueFor(rule string) int64 {
	for _, d := range s.Due {
		if d.Rule == rule {
			return d.Rows
		}
	}
	return 0
}

// ClockFor is how many rows one clock change still waits for; 0 for a change the table does not have.
func (s SweepTableState) ClockFor(change string) int64 {
	for _, c := range s.Clocks {
		if c.Rule == change {
			return c.Rows
		}
	}
	return 0
}

// SweepDeleted is what one rule deleted in this run.
type SweepDeleted struct {
	Table string
	Rule  string
	Rows  int64
	// Teams is how many deleted teams' rows the deleted_team rule removed; 0 for the age rule.
	Teams int64
}

// SweepClockChange is how many rows one clock change touched in this run: "start" stamps the moment a
// claimed application's grant was seen to end, "clear" removes a stamp whose plan runs again.
type SweepClockChange struct {
	Table  string
	Change string
	Rows   int64
}

// SweepReport is what one run did. RunSweeps returns it whatever happened, so the caller can report and
// push what was measured and deleted before a failure.
type SweepReport struct {
	Apply   bool
	Now     time.Time
	Cutoffs SweepCutoffs
	// Role is the database role the run connected as (current_user), so the log says whether the
	// run used its own login.
	Role string
	// LockHeld: another run held the advisory lock, so this one measured and deleted nothing.
	LockHeld bool
	// Before is the preview; nil when the run stopped before it.
	Before []SweepTableState
	// Deleted has one entry per table and rule, in the order the rules run, from the start of the run:
	// a rule that deleted nothing, or never ran, reads 0.
	Deleted []SweepDeleted
	// Clocked has one entry per table with clocks and change, from the start of the run, 0 included.
	Clocked []SweepClockChange
	// After is the verify pass; nil unless an -apply run got that far.
	After []SweepTableState
	// Refused is why the brake stopped the run (or, in a dry run, would stop the -apply); "" otherwise.
	Refused string
	// Overridden: the brake tripped and RETENTION_SWEEP_ALLOW named the exact total, so the run went on.
	Overridden bool
}

// Latest is the last measurement the run made: the verify pass when there was one, else the preview.
// nil when the run measured nothing.
func (r SweepReport) Latest() []SweepTableState {
	if r.After != nil {
		return r.After
	}
	return r.Before
}

// DeletedFor is what one rule of one table deleted in this run.
func (r SweepReport) DeletedFor(table, rule string) SweepDeleted {
	for _, d := range r.Deleted {
		if d.Table == table && d.Rule == rule {
			return d
		}
	}
	return SweepDeleted{Table: table, Rule: rule}
}

// ClockedFor is how many rows one clock change of one table touched in this run.
func (r SweepReport) ClockedFor(table, change string) int64 {
	for _, c := range r.Clocked {
		if c.Table == table && c.Change == change {
			return c.Rows
		}
	}
	return 0
}

// StateFor is one table's state in a measurement; ok is false when the measurement does not hold it.
func StateFor(states []SweepTableState, table string) (SweepTableState, bool) {
	for _, st := range states {
		if st.Table == table {
			return st, true
		}
	}
	return SweepTableState{Table: table}, false
}

// SweepExitCode maps a run's error to the binary's exit code: 0 done, 2 refused by the brake, 1 anything
// else (a failure, or rows still past their period after -apply).
func SweepExitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, ErrSweepRefused):
		return 2
	default:
		return 1
	}
}

// ParseSweepAllowance reads RETENTION_SWEEP_ALLOW: blank or unset is no allowance (nil); anything else
// must be a whole number of rows, 0 or more. A malformed value is an error, never "no allowance": the
// operator who set it meant something, and the run must not guess what.
func ParseSweepAllowance(v string) (*int64, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return nil, fmt.Errorf("RETENTION_SWEEP_ALLOW=%q is not a whole number of rows", v)
	}
	return &n, nil
}

// brakeDecision is the brake's verdict on one preview.
type brakeDecision struct {
	// Total is every row the run would delete, across tables and rules.
	Total int64
	// Reasons is why the run is too large to delete unasked; empty when it is not.
	Reasons []string
	// Overridden: Reasons is not empty and the allowance names Total exactly.
	Overridden bool
}

// Refused says whether the run must stop before any delete.
func (d brakeDecision) Refused() bool { return len(d.Reasons) > 0 && !d.Overridden }

// evaluateBrake applies the brake's two thresholds to a preview and weighs the allowance. A table that
// holds exactly twice what it would lose is not refused (half is not "more than half"); neither is a run
// of exactly brakeMaxRows rows.
func evaluateBrake(states []SweepTableState, allow *int64) brakeDecision {
	var d brakeDecision
	var tables []string
	for _, s := range states {
		due := s.Overdue()
		d.Total += due
		if s.Rows >= brakeMinTableRows && 2*due > s.Rows {
			tables = append(tables, fmt.Sprintf("%d of the %d rows of %s, more than half of the table", due, s.Rows, s.Table))
		}
	}
	if d.Total > brakeMaxRows {
		d.Reasons = append(d.Reasons, fmt.Sprintf("%d rows in total, more than %d", d.Total, brakeMaxRows))
	}
	d.Reasons = append(d.Reasons, tables...)
	d.Overridden = len(d.Reasons) > 0 && allow != nil && *allow == d.Total
	return d
}

// refusal is the report's sentence for a refused run: what tripped, and the one allowance that would
// let exactly this run through.
func (d brakeDecision) refusal(allow *int64) string {
	msg := "the run would delete " + strings.Join(d.Reasons, "; ")
	if allow != nil {
		return msg + fmt.Sprintf("; RETENTION_SWEEP_ALLOW=%d does not match the %d rows this run would delete", *allow, d.Total)
	}
	return msg + fmt.Sprintf("; to delete exactly these rows, run once with RETENTION_SWEEP_ALLOW=%d", d.Total)
}

// batchResult is what one batch removed.
type batchResult struct {
	rows int64
	// teams is how many deleted teams' rows the batch removed (the deleted_team rule only).
	teams int64
	// units is what the batch's limit counts: teams for deleted_team, rows for age. A batch with fewer
	// units than its limit was the last one.
	units int64
}

// sweepStep is one rule of one table: how to delete one batch of what is past its period.
type sweepStep struct {
	rule  string
	limit int
	batch func(ctx context.Context, tx *sql.Tx, cut SweepCutoffs, limit int) (batchResult, error)
}

// sweepTable is one table: how to measure it, and its rules in the order they run.
type sweepTable struct {
	name    string
	measure func(ctx context.Context, tx *sql.Tx, cut SweepCutoffs) (SweepTableState, error)
	// clock, when set, settles the table's clocks before its rules run, in -apply only (a dry run
	// writes nothing): it returns how many rows each of clockChanges touched, in that order.
	clock        func(ctx context.Context, tx *sql.Tx, cut SweepCutoffs) ([]int64, error)
	clockChanges []string
	steps        []sweepStep
}

// sweeper is the run's configuration. Production uses newSweeper's; tests shrink the batches to drive
// the loops, keep only the tables they seed, and drop a rule to prove the verify pass catches what it
// leaves.
type sweeper struct {
	tables []sweepTable
	pause  time.Duration
}

// table is one table's configuration by name, for tests to adjust; nil when the sweeper has none.
func (s *sweeper) table(name string) *sweepTable {
	for i := range s.tables {
		if s.tables[i].name == name {
			return &s.tables[i]
		}
	}
	return nil
}

// newSweeper is the production configuration. The order of the tables matters twice:
//
//   - opensource_applications FIRST: its clocks read a deleted team's org_deleted row, which the
//     org_audit_log deleted_team rule deletes 90 days after the deletion. Settled first, a clock started
//     in this run still gets the exact instant (a run is normally a day after the deletion; this only
//     matters after a long outage, and then it is what keeps the clock exact).
//   - cerberus_verdict_scope BEFORE cerberus_verdicts: a verdict goes only when none of its scope rows
//     is left, so the scope rows that are due go first and their verdicts in the same run. The verdicts'
//     preview counts them already (verdictKeptSQL), so the brake sees what the run will really delete.
//   - team_sealed_names and team_sealed_emails BEFORE team_identity_keys: a key row's delete cascades
//     its sealed rows, which would then go uncounted by the preview, the brake and the report.
func newSweeper() *sweeper {
	return &sweeper{
		pause: sweepPause,
		tables: []sweepTable{
			{
				name:         sweepTableApplications,
				measure:      measureApplications,
				clock:        settleApplicationClocks,
				clockChanges: []string{clockStart, clockClear},
				steps: []sweepStep{
					{rule: ruleGrantEnded, limit: sweepRowBatch, batch: deleteApplicationsBatch(applicationGrantEndedDueSQL)},
					{rule: ruleDecided, limit: sweepRowBatch, batch: deleteApplicationsBatch(applicationDecidedDueSQL)},
					{rule: ruleUndecided, limit: sweepRowBatch, batch: deleteApplicationsBatch(applicationUndecidedDueSQL)},
				},
			},
			{
				name:    sweepTableOrgAuditLog,
				measure: measureOrgAuditLog,
				// 🔴 deleted_team FIRST. It takes every row of a team, marker included, in one statement. Run
				// second, the age rule would take a long-deleted team's marker (an org_deleted row older than 12
				// months) on its own, and strand the rows written after it for up to another 12 months.
				steps: []sweepStep{
					{rule: ruleDeletedTeam, limit: sweepTeamBatch, batch: deleteDeletedTeamsBatch},
					{rule: ruleAge, limit: sweepRowBatch, batch: deleteAgedAuditBatch},
				},
			},
			{
				name:    sweepTableDecisions,
				measure: measureDecisions,
				steps:   []sweepStep{{rule: ruleSitePeriod, limit: sweepLedgerBatch, batch: deleteDecisionsBatch}},
			},
			{
				name:    sweepTableScope,
				measure: measureScope,
				steps:   []sweepStep{{rule: ruleSitePeriod, limit: sweepLedgerBatch, batch: deleteScopeBatch}},
			},
			{
				name:    sweepTableVerdicts,
				measure: measureVerdicts,
				steps: []sweepStep{
					{rule: ruleSitePeriod, limit: sweepLedgerBatch, batch: deleteVerdictsBatch(false)},
					{rule: ruleSiteless, limit: sweepLedgerBatch, batch: deleteVerdictsBatch(true)},
				},
			},
			{
				name:    sweepTableSealedNames,
				measure: measureSealed(sweepTableSealedNames),
				steps:   sealedSteps(sweepTableSealedNames),
			},
			{
				name:    sweepTableSealedEmails,
				measure: measureSealed(sweepTableSealedEmails),
				steps:   sealedSteps(sweepTableSealedEmails),
			},
			{
				name:    sweepTableIdentityKeys,
				measure: measureIdentityKeys,
				steps:   []sweepStep{{rule: ruleErased, limit: sweepRowBatch, batch: deleteIdentityKeysBatch}},
			},
		},
	}
}

// RunSweeps runs every sweep once: lock, preview, brake, deletes (with Apply), verify. It returns the
// report whatever happened, with ErrSweepRefused when the brake stopped it (or would stop the -apply,
// in a dry run), ErrSweepOverdue when rows are still past their period after the deletes, and any other
// error as a failure. Another run holding the lock is not an error: the report says LockHeld.
func RunSweeps(ctx context.Context, db *sql.DB, opts SweepOptions) (SweepReport, error) {
	return newSweeper().run(ctx, db, opts)
}

func (s *sweeper) run(ctx context.Context, db *sql.DB, opts SweepOptions) (SweepReport, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	rep := SweepReport{Apply: opts.Apply, Now: now, Cutoffs: sweepCutoffsAt(now)}
	for _, t := range s.tables {
		for _, ch := range t.clockChanges {
			rep.Clocked = append(rep.Clocked, SweepClockChange{Table: t.name, Change: ch})
		}
		for _, st := range t.steps {
			rep.Deleted = append(rep.Deleted, SweepDeleted{Table: t.name, Rule: st.rule})
		}
	}
	for _, t := range s.tables {
		for _, st := range t.steps {
			// A limit of 0 would delete nothing and never come back short: refuse it rather than spin.
			if st.limit <= 0 {
				return rep, fmt.Errorf("retention sweep: %s %s: batch limit %d, want at least 1", t.name, st.rule, st.limit)
			}
		}
	}

	// ONE connection for the whole run: the advisory lock is session-scoped, and running every statement
	// on the session that holds it means a dropped connection stops the run instead of letting it go on
	// unlocked while a second run starts.
	conn, err := db.Conn(ctx)
	if err != nil {
		return rep, fmt.Errorf("retention sweep: connect: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `SET application_name = 'retention-sweeps'`); err != nil {
		return rep, fmt.Errorf("retention sweep: set application_name: %w", err)
	}
	if err := conn.QueryRowContext(ctx, `SELECT current_user`).Scan(&rep.Role); err != nil {
		return rep, fmt.Errorf("retention sweep: current_user: %w", err)
	}

	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, sweepsLockKey).Scan(&locked); err != nil {
		return rep, fmt.Errorf("retention sweep: advisory lock: %w", err)
	}
	if !locked {
		rep.LockHeld = true
		slog.Info("retention sweep: another run holds the lock; this one does nothing", "role", rep.Role)
		return rep, nil
	}
	defer func() {
		// WithoutCancel: a cancelled run must still unlock. If the connection is gone, Postgres has
		// already released the lock with it.
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, sweepsLockKey)
	}()

	rep.Before, err = s.measure(ctx, conn, rep.Cutoffs)
	if err != nil {
		return rep, err
	}
	logSweepStates("retention sweep: preview", rep, rep.Before)

	brake := evaluateBrake(rep.Before, opts.Allow)
	if brake.Refused() {
		rep.Refused = brake.refusal(opts.Allow)
		if opts.Apply {
			slog.Error("retention sweep: refused before any delete", "reason", rep.Refused)
		} else {
			slog.Warn("retention sweep: dry run; the brake would refuse the -apply run", "reason", rep.Refused)
		}
		return rep, fmt.Errorf("%w: %s", ErrSweepRefused, rep.Refused)
	}
	if brake.Overridden {
		rep.Overridden = true
		slog.Warn("retention sweep: the brake tripped and RETENTION_SWEEP_ALLOW names the exact total; going on",
			"rows", brake.Total, "reasons", strings.Join(brake.Reasons, "; "))
	}

	if !opts.Apply {
		slog.Info("retention sweep: dry run; nothing deleted (pass -apply to delete)")
		return rep, nil
	}

	k, c := 0, 0 // rep.Deleted and rep.Clocked hold the steps and the clock changes in this same order
	for _, t := range s.tables {
		if t.clock != nil {
			if err := s.settleClocks(ctx, conn, rep.Cutoffs, rep.Clocked[c:c+len(t.clockChanges)], t); err != nil {
				return rep, err
			}
		}
		c += len(t.clockChanges)
		for _, st := range t.steps {
			if err := s.runStep(ctx, conn, rep.Cutoffs, &rep.Deleted[k], st); err != nil {
				return rep, err
			}
			k++
		}
	}

	rep.After, err = s.measure(ctx, conn, rep.Cutoffs)
	if err != nil {
		return rep, err
	}
	logSweepStates("retention sweep: verify", rep, rep.After)
	var overdue []string
	for _, st := range rep.After {
		if n := st.Overdue(); n > 0 {
			overdue = append(overdue, fmt.Sprintf("%d rows of %s", n, st.Table))
		}
		// A clock the run just settled cannot be unsettled a moment later unless a team was deleted or a
		// plan changed in that moment, or the clock's statement and its measurement have drifted apart.
		if n := st.Unsettled(); n > 0 {
			overdue = append(overdue, fmt.Sprintf("%d unsettled clocks of %s", n, st.Table))
		}
	}
	if len(overdue) > 0 {
		return rep, fmt.Errorf("%w: %s", ErrSweepOverdue, strings.Join(overdue, ", "))
	}
	return rep, nil
}

// settleClocks runs one table's clock statement in its own transaction and records what it changed.
// changes is the table's slice of rep.Clocked, in the table's clockChanges order.
func (s *sweeper) settleClocks(ctx context.Context, conn *sql.Conn, cut SweepCutoffs, changes []SweepClockChange, t sweepTable) error {
	var counts []int64
	err := inSweepTx(ctx, conn, false, func(tx *sql.Tx) error {
		var err error
		counts, err = t.clock(ctx, tx, cut)
		return err
	})
	if err != nil {
		return fmt.Errorf("retention sweep: %s clocks: %w", t.name, err)
	}
	if len(counts) != len(changes) {
		return fmt.Errorf("retention sweep: %s clocks: %d counts for %d changes", t.name, len(counts), len(changes))
	}
	for i, n := range counts {
		changes[i].Rows = n
		if n > 0 {
			slog.Info("retention sweep: clocks settled", "table", t.name, "change", changes[i].Change, "rows", n)
		}
	}
	return nil
}

// runStep deletes one rule's rows in batches until a batch comes back short, adding what each batch
// removed to total as it goes, so a failure part-way still reports what was deleted. Every batch is its
// own transaction; a pause separates two batches.
func (s *sweeper) runStep(ctx context.Context, conn *sql.Conn, cut SweepCutoffs, total *SweepDeleted, st sweepStep) error {
	for n := 0; ; n++ {
		if n == maxSweepBatches {
			return fmt.Errorf("retention sweep: %s %s: no short batch after %d batches; stopping", total.Table, st.rule, n)
		}
		if n > 0 && s.pause > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("retention sweep: %s %s: %w", total.Table, st.rule, ctx.Err())
			case <-time.After(s.pause):
			}
		}
		var res batchResult
		err := inSweepTx(ctx, conn, false, func(tx *sql.Tx) error {
			var err error
			res, err = st.batch(ctx, tx, cut, st.limit)
			return err
		})
		if err != nil {
			return fmt.Errorf("retention sweep: %s %s: batch %d: %w", total.Table, st.rule, n+1, err)
		}
		total.Rows += res.rows
		total.Teams += res.teams
		if res.rows > 0 {
			slog.Info("retention sweep: batch deleted", "table", total.Table, "rule", st.rule, "rows", res.rows, "teams", res.teams)
		}
		if res.units < int64(st.limit) {
			return nil
		}
	}
}

// measure runs every table's read-only measurement, each in its own read-only transaction.
func (s *sweeper) measure(ctx context.Context, conn *sql.Conn, cut SweepCutoffs) ([]SweepTableState, error) {
	states := make([]SweepTableState, 0, len(s.tables))
	for _, t := range s.tables {
		var st SweepTableState
		err := inSweepTx(ctx, conn, true, func(tx *sql.Tx) error {
			var err error
			st, err = t.measure(ctx, tx, cut)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("retention sweep: measure %s: %w", t.name, err)
		}
		states = append(states, st)
	}
	return states, nil
}

// inSweepTx runs fn in its own transaction on conn, under the sweep's lock and statement timeouts. No
// transaction spans two batches: a crash or a timeout loses one batch at most, and the next run carries
// on from whatever state it left, because every statement deletes by "is it past its period now".
func inSweepTx(ctx context.Context, conn *sql.Conn, readOnly bool, fn func(*sql.Tx) error) error {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '`+sweepLockTimeout+`'`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '`+sweepStatementTimeout+`'`); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// measureOrgAuditLog is org_audit_log's preview and verify.
func measureOrgAuditLog(ctx context.Context, tx *sql.Tx, cut SweepCutoffs) (SweepTableState, error) {
	st := SweepTableState{Table: sweepTableOrgAuditLog}
	var teamRows, ageRows int64
	var oldest sql.NullTime
	if err := tx.QueryRowContext(ctx, orgAuditPreviewSQL, cut.DeletedTeam, cut.AuditAge).
		Scan(&st.Rows, &st.Teams, &teamRows, &ageRows, &oldest); err != nil {
		return st, err
	}
	st.Due = []SweepRuleRows{{Rule: ruleDeletedTeam, Rows: teamRows}, {Rule: ruleAge, Rows: ageRows}}
	if oldest.Valid {
		o := oldest.Time.UTC()
		st.Oldest = &o
	}
	return st, nil
}

// deleteDeletedTeamsBatch is one batch of the deleted_team rule: every row of up to limit teams.
func deleteDeletedTeamsBatch(ctx context.Context, tx *sql.Tx, cut SweepCutoffs, limit int) (batchResult, error) {
	var r batchResult
	if err := tx.QueryRowContext(ctx, orgAuditDeleteDeletedTeamsSQL, cut.DeletedTeam, limit).Scan(&r.rows, &r.teams); err != nil {
		return batchResult{}, err
	}
	r.units = r.teams
	return r, nil
}

// deleteAgedAuditBatch is one batch of the age rule: up to limit rows.
func deleteAgedAuditBatch(ctx context.Context, tx *sql.Tx, cut SweepCutoffs, limit int) (batchResult, error) {
	res, err := tx.ExecContext(ctx, orgAuditDeleteAgedSQL, cut.AuditAge, limit)
	if err != nil {
		return batchResult{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return batchResult{}, err
	}
	return batchResult{rows: n, units: n}, nil
}

// logSweepStates logs one measurement: counts, cutoffs and timestamps, never a row's content or an id.
func logSweepStates(msg string, rep SweepReport, states []SweepTableState) {
	for _, st := range states {
		attrs := []any{
			"apply", rep.Apply, "role", rep.Role, "table", st.Table, "rows", st.Rows, "overdue", st.Overdue(), "held", st.Held,
		}
		switch st.Table {
		case sweepTableOrgAuditLog:
			attrs = append(attrs, "deleted_teams_due", st.Teams, "age_cutoff", rep.Cutoffs.AuditAge, "team_cutoff", rep.Cutoffs.DeletedTeam)
		case sweepTableApplications:
			attrs = append(attrs, "cutoff", rep.Cutoffs.Application)
		case sweepTableVerdicts:
			attrs = append(attrs, "siteless_cutoff", rep.Cutoffs.SitelessVerdict, "tombstone_floor", rep.Cutoffs.StandingTombstone)
		case sweepTableSealedNames, sweepTableSealedEmails:
			attrs = append(attrs, "sender_left_cutoff", rep.Cutoffs.SenderLeft)
		}
		for _, d := range st.Due {
			attrs = append(attrs, "due_"+d.Rule, d.Rows)
		}
		for _, c := range st.Clocks {
			attrs = append(attrs, "clock_"+c.Rule, c.Rows)
		}
		if st.Oldest != nil {
			attrs = append(attrs, "oldest", *st.Oldest)
		}
		slog.Info(msg, attrs...)
	}
}
