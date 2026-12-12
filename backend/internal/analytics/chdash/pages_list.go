package chdash

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── The Pages list's hours and scroll-depth reads ──────────────────────────────────────────────
//
// Both stage ch_src (database.PagesListClickHouseSetupSQL, the Pages table's and the dashboard's
// first stage) and run one statement over it, under the same row guard, watermark wait,
// memory/thread settings and execution clamp as GetPagesTableCH. The hours read is independent of
// which arm answered the table (per-day state has no ch_src): it reads the raw rows of the same
// range under the same filter.

// runPagesListRead stages ch_src for in's range under filterWhere/filterArgs on one connection and
// runs query over it. label names the read in errors.
func (c *Client) runPagesListRead(ctx context.Context, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration,
	filterWhere string, filterArgs []any, label, query string, queryArgs []any, scan func(*sql.Rows) error) (err error) {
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
		return err
	}

	conn, connErr := c.db.Conn(ctx)
	if connErr != nil {
		err = fmt.Errorf("chdash: acquire connection: %w", connErr)
		return err
	}
	defer conn.Close()

	// driverCtx for every statement on this connection, the pre-cleanup DROP included (see
	// GetDashboardCH's comment on why).
	driverCtx, driverCancel := clampedExecutionCtx(ctx)
	defer driverCancel()
	dropTempTables(driverCtx, conn)
	defer dropTempTables(context.Background(), conn)

	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	for i, stmt := range database.PagesListClickHouseSetupSQL(whereSQL) {
		if execErr := c.execSetupStage(ctx, settingsCtx, conn, stmt, setupArgs...); execErr != nil {
			err = fmt.Errorf("chdash: %s setup stage %d: %w", label, i, execErr)
			return err
		}
	}

	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	res, queryErr := conn.QueryContext(settingsCtx, query, queryArgs...)
	if queryErr != nil {
		err = fmt.Errorf("chdash: %s query: %w", label, queryErr)
		return err
	}
	scanErr := scan(res)
	closeErr := res.Close()
	if scanErr != nil {
		err = fmt.Errorf("chdash: %s scan: %w", label, scanErr)
		return err
	}
	if closeErr != nil {
		err = fmt.Errorf("chdash: %s rows: %w", label, closeErr)
		return err
	}
	return nil
}

// GetPageHoursCH reads paths' pageviews by site-local hour of day over in's range
// (database.PageHoursClickHouseSQL). filterWhere/filterArgs are the compiled dashboard filter's row
// predicate, the same the Pages table's raw arm takes ("" / nil unfiltered). No paths, no read.
func (c *Client) GetPageHoursCH(ctx context.Context, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration, filterWhere string, filterArgs []any, paths []string) ([]database.PageHourPoint, error) {
	points := []database.PageHourPoint{}
	if len(paths) == 0 {
		return points, nil
	}
	err := c.runPagesListRead(ctx, in, snapshotAt, watermarkBudget, filterWhere, filterArgs, "page hours",
		database.PageHoursClickHouseSQL,
		[]any{clickhouse.Named("tz", in.Timezone), clickhouse.Named("paths", paths)},
		func(rows *sql.Rows) error {
			for rows.Next() {
				var p database.PageHourPoint
				var hour uint8
				if err := rows.Scan(&p.Path, &hour, &p.Pageviews); err != nil {
					return err
				}
				p.Hour = int(hour)
				points = append(points, p)
			}
			return rows.Err()
		})
	if err != nil {
		return nil, err
	}
	return points, nil
}

// GetPageScrollCH reads a page's scroll-depth distribution, for every visit and per value of by
// (database.PageScrollClickHouseSQL), at most limit values. filterWhere/filterArgs must already
// carry the page (`page is <path>`) next to the request's own filters.
func (c *Client) GetPageScrollCH(ctx context.Context, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration, filterWhere string, filterArgs []any, by string, limit int) (*database.PageScrollBreakdown, error) {
	query, err := database.PageScrollClickHouseSQL(by)
	if err != nil {
		return nil, err
	}
	out := &database.PageScrollBreakdown{By: by, Rows: []database.PageScrollRow{}}
	sawAll := false
	err = c.runPagesListRead(ctx, in, snapshotAt, watermarkBudget, filterWhere, filterArgs, "page scroll", query,
		[]any{clickhouse.Named("scroll_limit", uint32(limit))},
		func(rows *sql.Rows) error {
			for rows.Next() {
				var isAll uint8
				var value sql.NullString
				var s25, s50, s75, s100, total int64
				if err := rows.Scan(&isAll, &value, &s25, &s50, &s75, &s100, &total); err != nil {
					return err
				}
				d := database.ScrollDepthDistribution{Scroll25: int(s25), Scroll50: int(s50), Scroll75: int(s75), Scroll100: int(s100), TotalSessions: int(total)}
				if isAll == 1 {
					out.All = d
					sawAll = true
					continue
				}
				out.Rows = append(out.Rows, database.PageScrollRow{Value: value.String, Depth: d})
			}
			return rows.Err()
		})
	if err != nil {
		return nil, err
	}
	if !sawAll {
		return nil, fmt.Errorf("chdash: page scroll: the statement returned no row for every visit")
	}
	return out, nil
}
