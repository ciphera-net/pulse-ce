package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// ─── One writer of a site's Journeys at a time (PUL-17) ───────────────────────────────────────────
//
// A site's Journeys have four writers: the forward aggregator's day (CommitFlowDay), the rebuild
// after a page-rule change (ReplaceFlowDay), a site data reset, and the retention purge. Each
// changes the ClickHouse Journeys store (internal/analytics/chjourneys) AND the Postgres completion
// record journey_day_state. Their own locks never exclude each other (journeys:flow-aggregator is a
// Redis lock over the aggregator alone, the page-rules reprocess lock over reprocess passes alone,
// retention:purge over the purger alone). Unserialised, two of them interleave and leave a result
// neither asked for:
//
//   - two day writes of the same (site, day): the store keeps whichever write published LAST, so a
//     day computed before a conviction and published after the rebuild that saw it brings the
//     convicted session back, and journey_day_state's session count is the other writer's.
//   - a reset during a rebuild: the reset tombstones the store and clears journey_day_state, then
//     the rebuild publishes its day and records it complete — data the reset reported deleted
//     survives.
//
// So every writer takes ONE advisory lock per site, (journeysSiteLockClass, hashtext(site_id)),
// and holds it across the store write and the journey_day_state change. It is transaction-scoped
// (pg_advisory_xact_lock): it is released by COMMIT or ROLLBACK, or by the backend going away, so a
// crashed or cancelled writer can never strand it. The day writers take it as the first statement
// after SET LOCAL statement_timeout of the transaction that then records completion — one
// connection each, and no row lock is held before it, so no writer can wait on another's row while
// holding the lock the other wants. Readers take nothing.
//
// The day computation (reading the day's events) stays outside the lock: holding a connection idle
// in a transaction while another one reads events would double each writer's pool use. A day
// computed before a regrouping and written after a rebuild of the same day is therefore still the
// last writer's day; the lock makes the store and journey_day_state agree on which writer that is.

// journeysSiteLockClass is this lock's namespace: the first argument of the two-int32
// pg_advisory_xact_lock form. Distinct from orgProvisioningLockNamespace (4207),
// pageRulesReprocessLockNamespace (4208) and mcpGrantLockClass (0x4D4350); the single-bigint locks
// (sweep, billing, rollups) live in a key space Postgres keeps apart from this one.
const journeysSiteLockClass = 4209

// ErrJourneysSiteBusy is returned by WithJourneysSiteLock when another writer held the site's
// Journeys lock for longer than the caller was willing to wait.
var ErrJourneysSiteBusy = errors.New("another Journeys write for this site is in progress")

// lockJourneysSiteTx takes the site's Journeys lock inside tx; it is held until tx ends.
func lockJourneysSiteTx(ctx context.Context, tx *sql.Tx, siteID string) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, journeysSiteLockClass, siteID); err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "55P03" { // lock_not_available: lock_timeout expired
			return ErrJourneysSiteBusy
		}
		return fmt.Errorf("journeys site lock: %w", err)
	}
	return nil
}

// WithJourneysSiteLock runs fn while holding the site's Journeys lock, waiting at most wait for
// it (ErrJourneysSiteBusy past that). For the writers that are not one transaction of their own
// that could take the lock itself — a site data reset (the ClickHouse tombstones plus
// ResetSiteData) and the retention purge. The lock rides a transaction on its own connection that
// does nothing else: it never takes a snapshot past the lock statement and never writes, so it
// holds back no vacuum horizon however long fn runs (production has no idle-in-transaction
// timeout; were one added below fn's duration it would end the lock early, so keep fn bounded).
func (c *Client) WithJourneysSiteLock(ctx context.Context, siteID string, wait time.Duration, fn func(ctx context.Context) error) error {
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("journeys site lock: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // * the rollback IS the release on every error path.
	if wait > 0 {
		ms := wait.Milliseconds()
		if ms < 1 {
			ms = 1
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = '%dms'`, ms)); err != nil {
			return fmt.Errorf("journeys site lock: set lock_timeout: %w", err)
		}
	}
	if err := lockJourneysSiteTx(ctx, tx, siteID); err != nil {
		return err
	}
	if err := fn(ctx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("journeys site lock: release: %w", err)
	}
	return nil
}
