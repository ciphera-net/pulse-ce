package chdash

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// firstPageviewConfirmWindow and firstPageviewMaxWindows bound FirstCountedPageviewCH's search: each
// candidate is confirmed over one day, and after this many unconfirmed days the rest of the history
// is read exactly in one pass.
const (
	firstPageviewConfirmWindow = 24 * time.Hour
	firstPageviewMaxWindows    = 8
)

// firstPageviewCountedPredicate is database.firstCountedPageview's own WHERE: a counted native
// pageview — not excluded, not convicted, not a deleted row, not in a held session. The candidate
// step below reads it WITHOUT FINAL and the bound it relies on still holds: a row whose latest
// version is counted and whose session is not held is a candidate, so the candidate can only be at
// or before the answer.
func firstPageviewCountedPredicate() string {
	return `site_id = {site_id:UUID} AND _deleted = 0
   AND excluded = false` + database.MarkedRowsExcludedCH("") + database.HeldSessionsExcludedCH("", database.HoldsScopeSite) + ` AND event_name = 'pageview'`
}

// FirstCountedPageviewCH is database.firstCountedPageview's ClickHouse twin (PUL-17): the instant of
// the site's first counted native pageview, invalid when it has none. It is EXACT — the import
// planner and the imported-history clip use this instant as where native history starts.
//
// A FINAL scan of a site's whole history to find one row is far too much work on the largest
// sites, so the read is two cheap steps, repeated while needed:
//  1. a candidate: the first matching row WITHOUT FINAL, read in primary-key order (site_id,
//     timestamp) with LIMIT 1. Every row whose LATEST version is counted has that version in the
//     table, so the true first counted pageview is at or after the candidate; an older version of
//     a row since convicted, excluded or deleted can only make the candidate EARLIER.
//  2. a confirmation: FINAL over [candidate, candidate + one day). A counted row there is the
//     answer (nothing counted precedes the candidate). If none, nothing counted precedes the end of
//     that day either, and the search continues from there.
//
// After firstPageviewMaxWindows unconfirmed days the remaining history is read with FINAL in one
// pass. Measured on production 09-10-2026, busiest site, read only: step 1 126 ms / 305k rows,
// step 2 111 ms / 473k rows.
func (c *Client) FirstCountedPageviewCH(ctx context.Context, siteID string, snapshotAt time.Time, watermarkBudget time.Duration) (first sql.NullTime, err error) {
	defer func() { c.recordQueryAvailability(err) }()

	if err = c.WaitForWatermark(ctx, snapshotAt, watermarkBudget); err != nil {
		return sql.NullTime{}, err
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	secs := chMaxExecutionTimeSeconds(ctx)
	withTime := func(q string) string {
		if secs > 0 {
			return appendMaxExecutionTime(q, secs)
		}
		return q
	}

	candidateSQL := withTime(`SELECT timestamp FROM pulse.events
 WHERE ` + firstPageviewCountedPredicate() + ` AND timestamp >= {from:DateTime64(6)}
 ORDER BY timestamp LIMIT 1`)
	confirmSQL := withTime(`SELECT count(), min(timestamp) FROM pulse.events FINAL
 WHERE ` + firstPageviewCountedPredicate() + ` AND timestamp >= {from:DateTime64(6)} AND timestamp < {until:DateTime64(6)}
SETTINGS do_not_merge_across_partitions_select_final = 1`)
	restSQL := withTime(`SELECT count(), min(timestamp) FROM pulse.events FINAL
 WHERE ` + firstPageviewCountedPredicate() + ` AND timestamp >= {from:DateTime64(6)}
SETTINGS do_not_merge_across_partitions_select_final = 1`)

	// The search starts before any event can exist (the driver cannot bind the Unix epoch itself as
	// a DateTime64 parameter).
	from := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < firstPageviewMaxWindows; i++ {
		var candidate time.Time
		scanErr := c.db.QueryRowContext(settingsCtx, candidateSQL,
			clickhouse.Named("site_id", siteID), clickhouse.Named("from", from)).Scan(&candidate)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return sql.NullTime{}, nil
		}
		if scanErr != nil {
			err = fmt.Errorf("chdash: first counted pageview: candidate: %w", scanErr)
			return sql.NullTime{}, err
		}
		until := candidate.Add(firstPageviewConfirmWindow)
		var n uint64
		var minTS time.Time
		if scanErr = c.db.QueryRowContext(settingsCtx, confirmSQL,
			clickhouse.Named("site_id", siteID), clickhouse.Named("from", candidate.UTC()), clickhouse.Named("until", until.UTC())).Scan(&n, &minTS); scanErr != nil {
			err = fmt.Errorf("chdash: first counted pageview: confirm: %w", scanErr)
			return sql.NullTime{}, err
		}
		if n > 0 {
			return sql.NullTime{Time: minTS.UTC(), Valid: true}, nil
		}
		from = until.UTC()
	}
	var n uint64
	var minTS time.Time
	if scanErr := c.db.QueryRowContext(settingsCtx, restSQL,
		clickhouse.Named("site_id", siteID), clickhouse.Named("from", from)).Scan(&n, &minTS); scanErr != nil {
		err = fmt.Errorf("chdash: first counted pageview: rest: %w", scanErr)
		return sql.NullTime{}, err
	}
	if n == 0 {
		return sql.NullTime{}, nil
	}
	return sql.NullTime{Time: minTS.UTC(), Valid: true}, nil
}

// FirstPageviewCHArm binds FirstCountedPageviewCH to the engine's per-attempt budgets for
// internal/database's data-window read (database.SetFirstPageviewCHArm), which cannot import this
// package. The window ends at the request's read snapshot (database.ReadSnapshotAt).
func (c *Client) FirstPageviewCHArm(timeout, watermarkBudget time.Duration) database.FirstPageviewCHArm {
	return func(ctx context.Context, siteID string) (sql.NullTime, error) {
		snapshotAt := database.ReadSnapshotAt(ctx)
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.FirstCountedPageviewCH(attemptCtx, siteID, snapshotAt, watermarkBudget)
	}
}
