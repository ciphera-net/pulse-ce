// Command retention-sweeps enforces the ruled retention periods in the Postgres database `pulse`, once,
// and exits. The pulse-retention CronJob runs it daily with -apply, under its own login,
// pulse_retention, which can delete from the eight tables below and read only the columns their rules
// need (internal/retention/sweeps.go: sweepGrantsSQL); its one other write is the applications' clock.
//
// What it deletes (internal/retention/sweeps*.go have the statements and the reasons):
//
//   - opensource_applications: a claimed application 12 months after its grant ended (the run first
//     stamps when that was); a denied or never-claimed one 12 months after the decision, once its claim
//     link no longer works; one never decided 12 months after it was written.
//   - org_audit_log: every row of a deleted team, 90 days after the team's earliest org_deleted row;
//     then every row older than 12 calendar months.
//   - cerberus_decisions, cerberus_verdict_scope, cerberus_verdicts (the bot filter's ledgers): past
//     their site's own period, as page views are, unless the bot filter still holds the session or the
//     verdict is still live; a verdict with no site 12 months after its latest instant.
//   - team_sealed_names, team_sealed_emails, team_identity_keys (end-to-end encrypted team names, and
//     members' email addresses sealed for owners and admins): a name or an address a person sealed for
//     their teammates 12 months after they left the team; and every table's rows of an erased person, the
//     backstop of the per-user erase step.
//
// By default it only measures and reports; -apply deletes. Before any delete, a brake refuses a run that
// would delete more than 2,000 rows in total, or more than half of a table of 200 rows or more, unless
// RETENTION_SWEEP_ALLOW names the exact total the run reports. After the deletes it measures again and
// fails if any row is still past its period.
//
//	# report only: read-only, run this first
//	RETENTION_DATABASE_URL=postgres://... ./retention-sweeps
//
//	# delete what is past its period
//	RETENTION_DATABASE_URL=postgres://... ./retention-sweeps -apply
//
//	# once, a run the brake refused, after reading its report: the exact total it printed
//	RETENTION_SWEEP_ALLOW=2412 RETENTION_DATABASE_URL=postgres://... ./retention-sweeps -apply
//
// Environment:
//
//   - RETENTION_DATABASE_URL (required): the pulse_retention login's URL. Deliberately not
//     DATABASE_URL, so this deleter can never pick up the server's credential by accident.
//   - RETENTION_SWEEP_ALLOW (optional): see the brake above. Malformed is a failure, never "unset".
//   - PUSHGATEWAY_URL (optional): an -apply run then POSTs its gauges, also when it fails, to
//     $PUSHGATEWAY_URL/metrics/job/pulse-retention/instance/sks-cronjob. A dry run pushes nothing:
//     its zero deletes would overwrite the record of the last run that enforced anything.
//
// Exit codes: 0 = done (nothing past its period is left), or a dry run, or another run held the lock.
// 1 = failed: an error, rows still past their period after -apply, a malformed setting or a failed
// push. 2 = refused by the brake (in a dry run: the brake would refuse the -apply).
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	_ "github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/retention"
)

// runTimeout bounds the whole run. The first production run deleted 120 rows in seconds, and a day's
// ledger rows at steady state are a few hundred; a run still going after this is stuck, and the CronJob's
// own deadline is the same 10 minutes.
const runTimeout = 10 * time.Minute

// pushTimeout bounds the push, which runs after the sweep on its own context so a run cancelled by
// SIGTERM or by runTimeout still reports that it failed.
const pushTimeout = 15 * time.Second

func main() { os.Exit(realMain()) }

// realMain returns the exit code instead of calling os.Exit itself, so every deferred close and unlock
// runs before the process ends.
func realMain() int {
	apply := flag.Bool("apply", false, "delete what is past its period; without it the run only measures and reports")
	flag.Parse()
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))

	pushURL := strings.TrimSpace(os.Getenv("PUSHGATEWAY_URL"))
	push := func(rep retention.SweepReport, runErr error, code int) int {
		if pushURL == "" || !rep.Apply || rep.LockHeld {
			return code
		}
		ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
		defer cancel()
		if err := retention.PushSweepMetrics(ctx, &http.Client{Timeout: pushTimeout}, pushURL, rep, runErr); err != nil {
			slog.Error("retention sweep: pushing the gauges failed", "error", err)
			if code == 0 {
				return 1
			}
		}
		return code
	}
	// fail reports a run that could not start: run_ok=0 still reaches the Pushgateway.
	fail := func(msg string, err error) int {
		slog.Error(msg, "error", err)
		return push(retention.SweepReport{Apply: *apply, Now: time.Now().UTC()}, err, 1)
	}

	dsn := strings.TrimSpace(os.Getenv("RETENTION_DATABASE_URL"))
	if dsn == "" {
		return fail("retention sweep: RETENTION_DATABASE_URL is required (the pulse_retention login's URL)",
			errors.New("RETENTION_DATABASE_URL is not set"))
	}
	allow, err := retention.ParseSweepAllowance(os.Getenv("RETENTION_SWEEP_ALLOW"))
	if err != nil {
		return fail("retention sweep: bad RETENTION_SWEEP_ALLOW", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return fail("retention sweep: open the database", err)
	}
	defer db.Close()
	// The run holds one connection for its whole length (the advisory lock's); a second is headroom,
	// never used concurrently. The role's connection limit is sized for two runs overlapping by mistake.
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)

	rep, runErr := retention.RunSweeps(ctx, db, retention.SweepOptions{Apply: *apply, Allow: allow, Now: time.Now()})
	code := retention.SweepExitCode(runErr)
	logSummary(rep, runErr, code)
	return push(rep, runErr, code)
}

// logSummary is the run's one line to read: counts, cutoffs and timestamps, never a row's content.
func logSummary(rep retention.SweepReport, runErr error, code int) {
	attrs := []any{
		"apply", rep.Apply, "role", rep.Role, "exit_code", code,
		"age_cutoff", rep.Cutoffs.AuditAge, "team_cutoff", rep.Cutoffs.DeletedTeam,
		"application_cutoff", rep.Cutoffs.Application, "siteless_verdict_cutoff", rep.Cutoffs.SitelessVerdict,
		"tombstone_floor", rep.Cutoffs.StandingTombstone, "sender_left_cutoff", rep.Cutoffs.SenderLeft,
	}
	if rep.LockHeld {
		slog.Info("retention sweep: skipped, another run holds the lock", attrs...)
		return
	}
	for _, c := range rep.Clocked {
		attrs = append(attrs, "clock_"+c.Table+"_"+c.Change, c.Rows)
	}
	for _, d := range rep.Deleted {
		attrs = append(attrs, "deleted_"+d.Table+"_"+d.Rule, d.Rows)
		if d.Teams > 0 {
			attrs = append(attrs, "deleted_"+d.Table+"_teams", d.Teams)
		}
	}
	for _, st := range rep.Before {
		attrs = append(attrs, "rows_before_"+st.Table, st.Rows, "overdue_before_"+st.Table, st.Overdue(), "held_before_"+st.Table, st.Held)
	}
	for _, st := range rep.After {
		attrs = append(attrs, "rows_after_"+st.Table, st.Rows, "overdue_after_"+st.Table, st.Overdue(), "held_after_"+st.Table, st.Held)
		if st.Oldest != nil {
			attrs = append(attrs, "oldest_after_"+st.Table, *st.Oldest)
		}
	}
	if rep.Overridden {
		attrs = append(attrs, "brake_overridden", true)
	}
	switch {
	case runErr == nil:
		slog.Info("retention sweep: done", attrs...)
	case errors.Is(runErr, retention.ErrSweepRefused):
		slog.Error("retention sweep: refused", append(attrs, "reason", rep.Refused)...)
	default:
		slog.Error("retention sweep: failed", append(attrs, "error", runErr)...)
	}
}
