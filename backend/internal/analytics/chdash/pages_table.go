package chdash

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── The Pages table (PULSE-236 B1, plan §9.1) ──────────────────────────────────────────────────
//
// Two arms, tried in this order by the router consumer (internal/api/chread_pages_table.go):
//
//  1. GetPagesTableDaystate — an UNFILTERED range every day of which is servable from per-day
//     state: the dashboard's own pin (pinDaystateDays), then ONE merge statement
//     (daystate.MergePagesTableSQL). Same eligibility, same generation per day, as the dashboard.
//  2. GetPagesTableCH — anything else the router allows (today before its state exists, a range
//     with an ineligible day, every filtered range): ch_marks plus one final statement, under the
//     same row guard, watermark wait, memory/thread settings and execution clamp as the dashboard
//     build.
//
// Both return the Postgres leaf's row type in its scan order, with Trend left empty: the trend is
// page_daily's, read by the handler afterwards whichever engine produced the rows.

// GetPagesTableDaystate answers the Pages table for an unfiltered range from per-day state, or
// returns ErrDaystateIneligible when any requested day is not servable from state.
func (c *Client) GetPagesTableDaystate(ctx context.Context, siteID, tz string, loc *time.Location, start, end time.Time, limit int, openDayMode string) (rows []*database.PageTableRow, err error) {
	defer func() {
		if !errors.Is(err, ErrDaystateIneligible) {
			c.recordQueryAvailability(err)
		}
	}()
	pin, err := c.pinDaystateDays(ctx, siteID, tz, loc, start, end, openDayMode, time.Time{})
	if err != nil {
		return nil, err
	}
	qctx := withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	res, err := c.db.QueryContext(qctx, daystate.MergePagesTableSQL(),
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("days", daystate.DateStrings(pin.days)),
		clickhouse.Named("generations", pin.gens),
		clickhouse.Named("limit_n", uint32(limit)))
	if err != nil {
		return nil, fmt.Errorf("chdash: pages table: daystate merge: %w", err)
	}
	defer res.Close()
	rows, err = database.ScanPagesTableRows(res)
	if err != nil {
		return nil, fmt.Errorf("chdash: pages table: daystate scan: %w", err)
	}
	return rows, nil
}

// GetPagesTableCH answers the Pages table from raw rows. filterWhere/filterArgs are the compiled
// dashboard filter's row predicate ("" / nil for an unfiltered range); a filtered range is
// guarded by the rows its filter admits (PULSE-297), an unfiltered one by the range's rows.
func (c *Client) GetPagesTableCH(ctx context.Context, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration, filterWhere string, filterArgs []any, limit int) (rows []*database.PageTableRow, err error) {
	defer func() { c.recordQueryAvailability(err) }()

	baseArgs := namedParams(in)
	whereSQL, whereNamed := bindFilterPlaceholders(filterWhere, filterArgs, "wf")
	setupArgs := append(append([]any{}, baseArgs...), whereNamed...)

	if whereSQL == "" {
		err = c.checkRowGuard(ctx, in.SiteID, in.StartDate, in.EndDate, snapshotAt, watermarkBudget)
	} else {
		err = c.checkRowGuardWith(ctx, in.SiteID, snapshotAt, watermarkBudget, "in the filter's qualifying sessions", func(ctx context.Context) (int64, error) {
			return c.estimateFilteredRowCount(ctx, whereSQL, setupArgs)
		})
	}
	if err != nil {
		return nil, err
	}

	conn, connErr := c.db.Conn(ctx)
	if connErr != nil {
		err = fmt.Errorf("chdash: acquire connection: %w", connErr)
		return nil, err
	}
	defer conn.Close()

	// driverCtx for every statement on this connection, the pre-cleanup DROP included — see
	// GetDashboardCH's own comment on why (a clamp violation there poisons the connection).
	driverCtx, driverCancel := clampedExecutionCtx(ctx)
	defer driverCancel()
	dropTempTables(driverCtx, conn)
	defer dropTempTables(context.Background(), conn)

	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	for i, stmt := range database.PagesTableClickHouseSetupSQL(whereSQL) {
		if execErr := c.execSetupStage(ctx, settingsCtx, conn, stmt, setupArgs...); execErr != nil {
			err = fmt.Errorf("chdash: pages table setup stage %d: %w", i, execErr)
			return nil, err
		}
	}

	finalSQL := database.PagesTableClickHouseSQL
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		finalSQL = appendMaxExecutionTime(finalSQL, secs)
	}
	res, queryErr := conn.QueryContext(settingsCtx, finalSQL, clickhouse.Named("pages_table_limit", uint32(limit)))
	if queryErr != nil {
		err = fmt.Errorf("chdash: pages table query: %w", queryErr)
		return nil, err
	}
	rows, scanErr := database.ScanPagesTableRows(res)
	closeErr := res.Close()
	if scanErr != nil {
		err = fmt.Errorf("chdash: pages table scan: %w", scanErr)
		return nil, err
	}
	if closeErr != nil {
		err = fmt.Errorf("chdash: pages table rows: %w", closeErr)
		return nil, err
	}
	return rows, nil
}
