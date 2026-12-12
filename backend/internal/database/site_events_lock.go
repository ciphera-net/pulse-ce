package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// siteEventsLockNamespace is the first key of the two-int32 advisory lock every change to a site's
// STORED events takes once ClickHouse is their system of record (Phase 4 step 6,
// an internal note §4A.11); the second is hashtext(site_id).
// Distinct from orgProvisioningLockNamespace (4207), pageRulesReprocessLockNamespace (4208) and the
// two users of 4209 (journeysSiteLockClass, sessionHoldsLockNamespace).
const siteEventsLockNamespace = 4210

// ErrSiteEventsBusy is WithSiteEventsLock's answer when the wait ran out.
var ErrSiteEventsBusy = errors.New("another change to this site's stored events is in progress")

// WithSiteEventsLock runs fn while holding the site's events lock, waiting at most `wait` for it
// (0: no bound). Its holders are the ClickHouse page-rule rewrite (one hold per rewrite window), the
// deletion primitive (one hold per delete) and a site reset (one hold per phase, internal/sitereset).
//
// WHY. A lightweight DELETE masks the rows that exist when it runs; a row inserted afterwards is
// visible. A rewrite that read a row before a delete and re-inserted it after would bring a deleted
// row back. Holding one lock across each rewrite window's read-and-insert and across each delete makes
// them strictly ordered, so a delete masks every version a rewrite wrote before it, and a rewrite after
// it reads only what the delete left. The page-rules reprocess lock (4208) is a different lock: it
// keeps two REPROCESSES of one site apart and is try-only, so a deletion holding it would make a rule
// edit silently skip its reprocess.
//
// Transaction-scoped (pg_advisory_xact_lock under SET LOCAL lock_timeout), like WithJourneysSiteLock:
// a crashed holder's lock goes with its connection, and the transaction does nothing else.
func (c *Client) WithSiteEventsLock(ctx context.Context, siteID string, wait time.Duration, fn func(ctx context.Context) error) error {
	return withSiteEventsLock(ctx, c.getDB(), false, siteID, wait, fn)
}

// WithSiteEventsLockShared runs fn holding the same lock in SHARED mode, on db (the per-day state
// builder's own Postgres pool, cmd/pulse-daystate). Shared holders do not wait for each other; they
// wait for, and keep out, every exclusive holder above.
//
// WHY THE BUILDER TAKES IT (§4A.13). A site reset deletes the site's per-day state pointers and then
// its events. A build of that site in flight across those two steps would have read the pre-reset
// events and write its state AFTER the pointers were deleted, and readers would serve the pre-reset
// numbers from it. Every build (daystatebuilder.Loop.buildChunk) runs under the shared lock, so a reset
// waits for the build in flight and no build of the site starts until the reset's phase is done.
// Before the ingest cut nothing takes the lock exclusively, so the builder never waits.
func WithSiteEventsLockShared(ctx context.Context, db *sql.DB, siteID string, wait time.Duration, fn func(ctx context.Context) error) error {
	return withSiteEventsLock(ctx, db, true, siteID, wait, fn)
}

// txBeginner is what the lock needs from a pool: the Client's own handle or a bare *sql.DB.
type txBeginner interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

func withSiteEventsLock(ctx context.Context, db txBeginner, shared bool, siteID string, wait time.Duration, fn func(ctx context.Context) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("site events lock: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // * the rollback IS the release on every error path.
	if wait > 0 {
		ms := wait.Milliseconds()
		if ms < 1 {
			ms = 1
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = '%dms'`, ms)); err != nil {
			return fmt.Errorf("site events lock: set lock_timeout: %w", err)
		}
	}
	take := `SELECT pg_advisory_xact_lock($1, hashtext($2))`
	if shared {
		take = `SELECT pg_advisory_xact_lock_shared($1, hashtext($2))`
	}
	if _, err := tx.ExecContext(ctx, take, siteEventsLockNamespace, siteID); err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "55P03" { // lock_not_available: lock_timeout expired
			return ErrSiteEventsBusy
		}
		return fmt.Errorf("site events lock: %w", err)
	}
	if err := fn(ctx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("site events lock: release: %w", err)
	}
	return nil
}
