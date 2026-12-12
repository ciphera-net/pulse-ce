package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ─── Journeys: the producer's completion record (PUL-17) ────────────────────────────────────────
//
// A site's Journeys rows live on ClickHouse only (internal/analytics/chjourneys: journey_flows,
// journey_transitions and the journey_days pointer). The Postgres tables that held them until
// 11-10-2026, session_flows and path_transitions, are retired: nothing reads or writes them, and
// migration 235 drops them (an internal note §9, §13).
//
// What stays in Postgres is journey_day_state: one row per (site, day) the producer has finished,
// the forward aggregator's resume watermark (GetLastCompletedFlowDate). It is transactional
// progress state, like rollup_state, not analytics. CommitFlowDay and ReplaceFlowDay write it in
// one transaction with the day's store write, under the site's Journeys lock (journeys_lock.go):
// the store write runs first and the completion row commits only after it succeeded, so a day is
// never recorded complete unless its rows were stored.

// * SessionFlowRecord is one session's page flow for a given site-local day — what the producer
// * computes (ComputeJourneyDay) and writes to the Journeys store (journey_flows).
type SessionFlowRecord struct {
	SiteID          string
	FlowDate        time.Time
	SessionID       string
	PageSequence    []string
	EntryPath       string
	ExitPath        string
	Pageviews       int
	DurationSeconds float64
	Referrer        *string
	Country         *string
	DeviceType      *string
}

// * TransitionKey uniquely identifies a page-to-page transition at a given step.
type TransitionKey struct {
	FromPath  string
	ToPath    string
	StepIndex int
}

// * EntryPoint represents an entry page with its session count.
type EntryPoint struct {
	Path         string `json:"path"`
	SessionCount int    `json:"session_count"`
}

// journeyExecer is what the completion-row statements need from a *sql.Tx.
type journeyExecer interface {
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
}

// journeyWriteStatementTimeout bounds each statement inside a Journeys day transaction
// (CommitFlowDay, ReplaceFlowDay) — SET LOCAL, the FIRST statement after BEGIN, so the wait for
// the site's Journeys lock (the next statement) is governed by it rather than whatever the
// connection inherited — the same ordering rule internal/aggregator's rollup writer uses
// (rollups.go's A1 comment). It reverts automatically at COMMIT/ROLLBACK.
//
// 270s (4.5 minutes — Postgres's GUC duration syntax takes `s`/`min`/`h`/`d`, not `m`) leaves
// margin under the forward aggregator's own per-job budget (journeys.workerTimeout, 5 minutes) for
// the store write and the COMMIT that follow the lock, and the caller's ctx is used AS GIVEN (it is
// not shrunk to SlowQueryTimeout): a site's largest day takes about a second to write
// (an internal note §4.2), but a lock held by a reset or the
// retention purge can take longer to come free.
const journeyWriteStatementTimeout = "270s"

// JourneyDayWrite stores one computed day's rows (internal/journeys' writeDayCH: the ClickHouse
// Journeys store). CommitFlowDay / ReplaceFlowDay run it under the site's Journeys lock, before
// the completion row, and roll back on its error.
type JourneyDayWrite func(ctx context.Context) error

// ErrJourneyDayNoWrite is a day completion asked for with no store write: the day's rows would be
// stored nowhere, and a completion row would then make the forward aggregator skip the day for
// good. Refused, never recorded.
var ErrJourneyDayNoWrite = errors.New("journeys: a day is completed only together with the write that stores its rows")

// upsertJourneyDayState records (or refreshes) the completion marker for one site-day — the LAST
// statement in CommitFlowDay's and ReplaceFlowDay's transactions, so it can never be true of a day
// whose store write did not succeed.
func upsertJourneyDayState(ctx context.Context, ex journeyExecer, siteID, day string, sessions int) error {
	if _, err := ex.ExecContext(ctx, `
		INSERT INTO journey_day_state (site_id, day, completed_at, sessions)
		VALUES ($1, $2::date, NOW(), $3)
		ON CONFLICT (site_id, day) DO UPDATE SET
			completed_at = EXCLUDED.completed_at,
			sessions = EXCLUDED.sessions`,
		siteID, day, sessions); err != nil {
		return fmt.Errorf("upsert journey day state: %w", err)
	}
	return nil
}

// deleteJourneyDayState clears a site-day's completion marker — used only when a rebuild
// recomputes a day down to zero sessions (every pageview since convicted or excluded), so it goes
// back to looking exactly like a day that was never written, the same as the forward aggregator's
// own silent skip of a zero-session day.
func deleteJourneyDayState(ctx context.Context, ex journeyExecer, siteID, day string) error {
	if _, err := ex.ExecContext(ctx, `DELETE FROM journey_day_state WHERE site_id = $1 AND day = $2::date`, siteID, day); err != nil {
		return fmt.Errorf("delete journey day state: %w", err)
	}
	return nil
}

// journeyDayTx runs one day's write and its completion change in one transaction holding the
// site's Journeys lock: SET LOCAL statement_timeout, the lock, write (the store), then complete
// (the journey_day_state statement), then COMMIT, which releases the lock. A write error rolls the
// transaction back with nothing recorded, so the day stays due.
func (c *Client) journeyDayTx(ctx context.Context, what, siteID string, write JourneyDayWrite, complete func(ctx context.Context, tx *sql.Tx) error) error {
	if write == nil {
		return fmt.Errorf("%s: %w", what, ErrJourneyDayNoWrite)
	}
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: begin: %w", what, err)
	}
	defer tx.Rollback() //nolint:errcheck // * no-op after Commit.

	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '`+journeyWriteStatementTimeout+`'`); err != nil {
		return fmt.Errorf("%s: set statement_timeout: %w", what, err)
	}
	if err := lockJourneysSiteTx(ctx, tx, siteID); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if err := write(ctx); err != nil {
		return err
	}
	if err := complete(ctx, tx); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: commit: %w", what, err)
	}
	return nil
}

// CommitFlowDay is the forward aggregator's one write per (site, day) (PULSE-284,
// pulse-backend#992; PUL-17): under the site's Journeys lock it runs write — the day's rows to the
// Journeys store — and then records the day complete in journey_day_state with its session count,
// commit or nothing. sessions must be positive: the caller (journeys.processDay) skips a
// zero-session day before ever reaching here. write must not be nil (ErrJourneyDayNoWrite).
func (c *Client) CommitFlowDay(ctx context.Context, siteID string, flowDate time.Time, sessions int, write JourneyDayWrite) error {
	if sessions <= 0 {
		return fmt.Errorf("commit flow day: %d sessions (caller should skip a zero-session day instead)", sessions)
	}
	day := flowDate.Format("2006-01-02")
	return c.journeyDayTx(ctx, "commit flow day", siteID, write, func(ctx context.Context, tx *sql.Tx) error {
		return upsertJourneyDayState(ctx, tx, siteID, day, sessions)
	})
}

// ReplaceFlowDay is a rebuild's write of one site-day it already completed (journeys.RebuildRange,
// PULSE-131): under the site's Journeys lock it runs write — the store replaces the day whole, an
// empty day becoming a tombstone — and keeps journey_day_state in step with the result: a
// non-empty day's completion marker is refreshed with the new session count; an empty day's marker
// (if any) is cleared, so it goes back to looking like a day that was never written. Callers must
// only pass days whose raw events still exist — see journeys.RebuildRange's window bounds — or
// this replaces history with what can no longer be recomputed.
func (c *Client) ReplaceFlowDay(ctx context.Context, siteID string, flowDate time.Time, sessions int, write JourneyDayWrite) error {
	day := flowDate.Format("2006-01-02")
	return c.journeyDayTx(ctx, "replace flow day", siteID, write, func(ctx context.Context, tx *sql.Tx) error {
		if sessions > 0 {
			return upsertJourneyDayState(ctx, tx, siteID, day, sessions)
		}
		return deleteJourneyDayState(ctx, tx, siteID, day)
	})
}

// GetLastCompletedFlowDate returns the most recent DAY a site has a journey_day_state row for —
// the most recent day whose rows were stored and whose completion marker was committed with them,
// by CommitFlowDay or ReplaceFlowDay (PULSE-284, pulse-backend#992). This is the resume watermark
// journeys.FlowAggregator.run() uses. Returns the zero time if the site has never completed a day.
func (c *Client) GetLastCompletedFlowDate(ctx context.Context, siteID string) (time.Time, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var day sql.NullTime
	err := c.getDB().QueryRowContext(ctx,
		`SELECT MAX(day) FROM journey_day_state WHERE site_id = $1`, siteID,
	).Scan(&day)
	if err != nil {
		return time.Time{}, fmt.Errorf("get last completed flow date: %w", err)
	}
	if day.Valid {
		return day.Time, nil
	}
	return time.Time{}, nil
}
