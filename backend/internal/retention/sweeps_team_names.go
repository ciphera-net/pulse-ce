package retention

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// End-to-end encrypted team names (migration 260; design an internal note
// §5.7, §5.8, §6.1) and team members' email addresses sealed for the team's owners and admins (migration 264;
// the same design, §16). Ruled 07-11-2026 (R54) for names and 08-11-2026 (R75) for emails: the rows a person
// sealed for their teammates are kept after they leave the team, so the team's activity log and Connected
// assistants keep naming them (and showing an owner or admin their address), for up to 12 calendar months, the
// age at which the log's own age rule has removed every entry that could name them. The rows sealed FOR a
// person need no rule: they go with the person's membership (a foreign key), and an email row also when the
// person stops being an owner or admin (migration 264's trigger).
//
//   - team_sealed_names and team_sealed_emails, rule erased: a row whose sender or recipient is erased
//     (deleted_users). The erase step already deletes these, fatally; a crash between the tombstone and that
//     step leaves them here, and this is the backstop.
//   - team_sealed_names and team_sealed_emails, rule sender_left: a row whose sender left the team
//     (sender_left_at, stamped and cleared by triggers on organization_members) 12 calendar months ago or more.
//   - team_identity_keys, rule erased: the key row of an erased person, the same backstop.
//
// The two sealed tables have the same columns and the same rules, so they share one statement template each
// for the measurement and the delete. Both run BEFORE team_identity_keys: a key row's delete cascades its
// sealed rows, which the brake and the report would then never count.
//
// The erased rules ask about tombstones written at or before the run's clock (deleted_at <= the clock), a
// no-op in production, which is what lets the DB tests' clock in 2001 see their own fixtures and nothing
// CI's other suites left behind.
//
// The sweeps' login reads only the columns these rules name (sweepGrantsSQL): never a key, a key id, a
// tag or a sealed row.

const (
	sweepTableSealedNames  = "team_sealed_names"
	sweepTableSealedEmails = "team_sealed_emails"
	sweepTableIdentityKeys = "team_identity_keys"
	ruleErased             = "erased"
	ruleSenderLeft         = "sender_left"
)

// The rules' conditions, each with one placeholder (%[1]s) for the instant it compares with, so every
// statement binds exactly the parameters it names (Postgres cannot type a parameter a statement never
// references). The sealed tables' two are written against the alias n, whichever table n is.
const (
	// sealedErasedCond: the sender or the recipient was erased at or before the run's clock.
	sealedErasedCond = `EXISTS (SELECT 1 FROM deleted_users d
	                           WHERE d.user_id IN (n.sender_id, n.recipient_id) AND d.deleted_at <= %[1]s)`
	// sealedSenderLeftCond: the sender left the team before the 12-month cutoff.
	sealedSenderLeftCond = `n.sender_left_at < %[1]s`
	// identityKeysErasedCond: the key's person was erased at or before the run's clock.
	identityKeysErasedCond = `EXISTS (SELECT 1 FROM deleted_users d WHERE d.user_id = k.user_id AND d.deleted_at <= %[1]s)`
)

// sealedMeasureSQL counts a sealed table's rows under each rule, in run order and without overlap: a row both
// erased and past its departure is the erased rule's. Oldest is the oldest departure among the kept rows; a
// row whose sender is still a member has no clock. $1 is the run's clock, $2 the 12-month cutoff.
func sealedMeasureSQL(table string) string {
	return `
	SELECT count(*),
	       count(*) FILTER (WHERE ` + fmt.Sprintf(sealedErasedCond, "$1") + `),
	       count(*) FILTER (WHERE ` + fmt.Sprintf(sealedSenderLeftCond, "$2") + `
	                          AND NOT ` + fmt.Sprintf(sealedErasedCond, "$1") + `),
	       min(n.sender_left_at)
	  FROM ` + table + ` n`
}

// identityKeysMeasureSQL: $1 is the run's clock.
var identityKeysMeasureSQL = `
	SELECT count(*), count(*) FILTER (WHERE ` + fmt.Sprintf(identityKeysErasedCond, "$1") + `) FROM team_identity_keys k`

// sealedDeleteSQL deletes up to $2 rows of a sealed table (%[2]s) under one rule (%[1]s, its condition on
// $1), keyed on the primary key. The condition is stated twice: once to select, and once against the row the
// DELETE locks, so a sender who rejoins while the batch runs (their stamp cleared) keeps their rows.
const sealedDeleteSQL = `
	DELETE FROM %[2]s n
	 WHERE (n.organization_id, n.sender_id, n.recipient_id) IN (
	        SELECT n.organization_id, n.sender_id, n.recipient_id FROM %[2]s n
	         WHERE %[1]s ORDER BY n.organization_id, n.sender_id, n.recipient_id LIMIT $2)
	   AND %[1]s`

// identityKeysDeleteSQL deletes up to $2 key rows of people erased at or before $1. Each delete cascades
// whatever sealed row a writer added since the sealed tables' rules ran.
var identityKeysDeleteSQL = `
	DELETE FROM team_identity_keys k
	 WHERE k.user_id IN (SELECT k.user_id FROM team_identity_keys k
	                      WHERE ` + fmt.Sprintf(identityKeysErasedCond, "$1") + `
	                      ORDER BY k.user_id LIMIT $2)
	   AND ` + fmt.Sprintf(identityKeysErasedCond, "$1")

// measureSealed is one sealed table's preview and verify.
func measureSealed(table string) func(context.Context, *sql.Tx, SweepCutoffs) (SweepTableState, error) {
	stmt := sealedMeasureSQL(table)
	return func(ctx context.Context, tx *sql.Tx, cut SweepCutoffs) (SweepTableState, error) {
		st := SweepTableState{Table: table}
		var erased, left int64
		var oldest sql.NullTime
		if err := tx.QueryRowContext(ctx, stmt, cut.Now, cut.SenderLeft).Scan(&st.Rows, &erased, &left, &oldest); err != nil {
			return st, err
		}
		st.Due = []SweepRuleRows{{Rule: ruleErased, Rows: erased}, {Rule: ruleSenderLeft, Rows: left}}
		st.Oldest = utcOrNil(oldest)
		return st, nil
	}
}

// sealedSteps are one sealed table's two rules, in the order they run: erased, then sender_left.
func sealedSteps(table string) []sweepStep {
	return []sweepStep{
		{rule: ruleErased, limit: sweepRowBatch, batch: deleteSealedBatch(table, sealedErasedCond, sweepClockOf)},
		{rule: ruleSenderLeft, limit: sweepRowBatch, batch: deleteSealedBatch(table, sealedSenderLeftCond, senderLeftCutoffOf)},
	}
}

// deleteSealedBatch is one rule's batch on one sealed table: cond compared with the instant at(cut) picks.
func deleteSealedBatch(table, cond string, at func(SweepCutoffs) time.Time) func(context.Context, *sql.Tx, SweepCutoffs, int) (batchResult, error) {
	stmt := fmt.Sprintf(sealedDeleteSQL, fmt.Sprintf(cond, "$1"), table)
	return func(ctx context.Context, tx *sql.Tx, cut SweepCutoffs, limit int) (batchResult, error) {
		return execBatch(ctx, tx, stmt, at(cut), limit)
	}
}

func sweepClockOf(c SweepCutoffs) time.Time       { return c.Now }
func senderLeftCutoffOf(c SweepCutoffs) time.Time { return c.SenderLeft }

func measureIdentityKeys(ctx context.Context, tx *sql.Tx, cut SweepCutoffs) (SweepTableState, error) {
	st := SweepTableState{Table: sweepTableIdentityKeys}
	var erased int64
	if err := tx.QueryRowContext(ctx, identityKeysMeasureSQL, cut.Now).Scan(&st.Rows, &erased); err != nil {
		return st, err
	}
	st.Due = []SweepRuleRows{{Rule: ruleErased, Rows: erased}}
	return st, nil
}

func deleteIdentityKeysBatch(ctx context.Context, tx *sql.Tx, cut SweepCutoffs, limit int) (batchResult, error) {
	return execBatch(ctx, tx, identityKeysDeleteSQL, cut.Now, limit)
}
