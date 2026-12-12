package chdash

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── The Journeys tab's reads on ClickHouse (PUL-17; surface journeys_read) ───────────────────
//
// The entry points, /journeys/flow's Sankey (database/journeys_flow.go has its shape) and the data
// window's Journeys floor, over the tables chjourneys.Store writes (chjourneys/schema.sql) — the
// only store of Journeys since the Postgres session_flows / path_transitions were retired. Each
// read pins every day of its range to that day's live generation first (pinJourneyDays), then
// reads the data rows of exactly those pairs — chjourneys/read_sql.go's header on why that takes
// two statements.
//
// No CDC watermark wait: these tables are written by the Journeys producer itself, never by
// pulse-cdc, so the watermark says nothing about them. A day the producer has not written is
// simply absent here.

// JourneyDayPins is a range's live (day, generation) pairs, in day order.
type JourneyDayPins struct {
	Days        []string
	Generations []uint64
}

// dayParam is a range bound as a calendar date: t's own-location calendar date (a site-local
// midnight, or a site-local 23:59:59.999999), the date the retired Postgres readers compared
// against (lib/pq sent a time.Time as text in its own location and Postgres cast it to DATE).
func dayParam(t time.Time) string { return t.Format("2006-01-02") }

// queryCtx is the per-statement plumbing every chdash read applies: the execution clamp, the
// memory/thread caps and the server-side execution time derived from ctx's own deadline.
func (c *Client) queryCtx(ctx context.Context, stmt string) (context.Context, context.CancelFunc, string) {
	driverCtx, cancel := clampedExecutionCtx(ctx)
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		stmt = appendMaxExecutionTime(stmt, secs)
	}
	return settingsCtx, cancel, stmt
}

// pinJourneyDays resolves [start, end]'s days to their live generations (chjourneys.PinnedDaysSQL).
func (c *Client) pinJourneyDays(ctx context.Context, siteID, startDay, endDay string) (JourneyDayPins, error) {
	qctx, cancel, q := c.queryCtx(ctx, chjourneys.PinnedDaysSQL)
	defer cancel()
	rows, err := c.db.QueryContext(qctx, q,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("start_day", startDay),
		clickhouse.Named("end_day", endDay))
	if err != nil {
		return JourneyDayPins{}, fmt.Errorf("pin days: %w", err)
	}
	defer rows.Close()
	var pins JourneyDayPins
	for rows.Next() {
		var (
			day string
			gen uint64
		)
		if err := rows.Scan(&day, &gen); err != nil {
			return JourneyDayPins{}, fmt.Errorf("pin days: scan: %w", err)
		}
		pins.Days = append(pins.Days, day)
		pins.Generations = append(pins.Generations, gen)
	}
	if err := rows.Err(); err != nil {
		return JourneyDayPins{}, fmt.Errorf("pin days: %w", err)
	}
	return pins, nil
}

// pinnedArgs is the data statements' shared parameters: the site, the range and the pinned pairs.
func pinnedArgs(siteID, startDay, endDay string, pins JourneyDayPins) []any {
	return []any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("start_day", startDay),
		clickhouse.Named("end_day", endDay),
		clickhouse.Named("days", pins.Days),
		clickhouse.Named("generations", pins.Generations),
	}
}

// JourneyEntryPointsCH is the entry points: the 50 most common entry pages of the range (EntryPointsSQL).
func (c *Client) JourneyEntryPointsCH(ctx context.Context, siteID string, startDate, endDate time.Time, pf database.PageFilters) (out []*database.EntryPoint, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	filterWhere, filterArgs, err := compileJourneyFilters(pf.Dimensions, pf.Any)
	if err != nil {
		return nil, fmt.Errorf("chdash: journey entry points: %w", err)
	}
	// Event conditions on journey_flows.session_id (one row per session): the journeys of the visitors who
	// did it, over the request's own instants.
	filterWhere, filterArgs = appendEventConditions(filterWhere, filterArgs, pf.Events, siteID, startDate, endDate)
	startDay, endDay := dayParam(startDate), dayParam(endDate)
	pins, err := c.pinJourneyDays(ctx, siteID, startDay, endDay)
	if err != nil {
		return nil, fmt.Errorf("chdash: journey entry points: %w", err)
	}
	if len(pins.Days) == 0 {
		return nil, nil
	}
	args := append(pinnedArgs(siteID, startDay, endDay, pins), filterArgs...)
	qctx, cancel, q := c.queryCtx(ctx, chjourneys.EntryPointsSQL(filterWhere))
	defer cancel()
	rows, err := c.db.QueryContext(qctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("chdash: journey entry points: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			path     string
			sessions int64
		)
		if serr := rows.Scan(&path, &sessions); serr != nil {
			err = fmt.Errorf("chdash: journey entry points: scan: %w", serr)
			return nil, err
		}
		out = append(out, &database.EntryPoint{Path: path, SessionCount: int(sessions)})
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: journey entry points: %w", rerr)
		return nil, err
	}
	return out, nil
}

// JourneyFlowCH is the Sankey (/journeys/flow, §12.9 of the Journeys doc): pin the range's days,
// then chjourneys.FlowColumnsSQL and chjourneys.FlowLinksSQL over exactly those (day, generation)
// pairs — so both statements read one set of rows. Unfiltered it reads
// journey_transitions; an entry page or a filter reads journey_flows, filtered by chfilter (the
// same compiler, operators and NULL handling the dashboard engine uses) against journey_flows'
// per-session referrer / country / device_type columns, which carry the same names as the events
// columns the compiler was built for.
func (c *Client) JourneyFlowCH(ctx context.Context, siteID string, startDate, endDate time.Time, depth int, entryPath string, pf database.PageFilters) (out database.JourneyFlow, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if depth < database.JourneyFlowMinDepth {
		return database.JourneyFlow{}, fmt.Errorf("chdash: journey flow: depth %d below %d", depth, database.JourneyFlowMinDepth)
	}
	// An event condition needs a session to test, so it reads journey_flows, never journey_transitions
	// (which has no session), exactly as a dimension filter does.
	filtered := entryPath != "" || !pf.Empty()
	filterWhere, filterArgs, err := compileJourneyFilters(pf.Dimensions, pf.Any)
	if err != nil {
		return database.JourneyFlow{}, fmt.Errorf("chdash: journey flow: %w", err)
	}
	filterWhere, filterArgs = appendEventConditions(filterWhere, filterArgs, pf.Events, siteID, startDate, endDate)
	startDay, endDay := dayParam(startDate), dayParam(endDate)
	pins, err := c.pinJourneyDays(ctx, siteID, startDay, endDay)
	if err != nil {
		return database.JourneyFlow{}, fmt.Errorf("chdash: journey flow: %w", err)
	}
	flow := database.NewJourneyFlow(depth)
	if len(pins.Days) == 0 {
		return flow, nil
	}

	// * Each statement gets exactly the parameters it names: the pinned range, the bound (hops
	// * over journey_transitions; cols over journey_flows' columns, hops over its links), the entry
	// * page and the filter values, and for the links one top per column.
	base := pinnedArgs(siteID, startDay, endDay, pins)
	entryWhere := ""
	if entryPath != "" {
		entryWhere = chjourneys.EntryPathWhere
		base = append(base, clickhouse.Named("entry_path", entryPath))
	}
	base = append(base, filterArgs...)
	hops := clickhouse.Named("hops", uint32(depth-1))

	colArgs := append(append([]any{}, base...), hops)
	if filtered {
		colArgs = append(append([]any{}, base...), clickhouse.Named("cols", uint32(depth)))
	}
	if err = c.scanFlowColumns(ctx, chjourneys.FlowColumnsSQL(filtered, entryWhere, filterWhere, database.JourneyFlowTopPages), colArgs, &flow); err != nil {
		return database.JourneyFlow{}, fmt.Errorf("chdash: journey flow: columns: %w", err)
	}
	// The visits that left after their first page, by that page's rank in column 0's top (PUL-85): read
	// even when no journey went past its first page, as then every visit is one of them.
	top0 := flow.TopPaths()[0]
	onlyArgs := append([]any{}, base...)
	if len(top0) > 0 {
		onlyArgs = append(onlyArgs, clickhouse.Named(chjourneys.FlowTopParam(0), top0))
	}
	if err = c.scanFlowEntryOnly(ctx, chjourneys.FlowEntryOnlySQL(entryWhere, filterWhere, len(top0) > 0), onlyArgs, &flow); err != nil {
		return database.JourneyFlow{}, fmt.Errorf("chdash: journey flow: one-page visits: %w", err)
	}
	if flow.TotalSessions == 0 {
		return flow, nil
	}

	linkArgs := append(append([]any{}, base...), hops)
	for col, paths := range flow.TopPaths() {
		linkArgs = append(linkArgs, clickhouse.Named(chjourneys.FlowTopParam(col), paths))
	}
	if err = c.scanFlowLinks(ctx, chjourneys.FlowLinksSQL(filtered, entryWhere, filterWhere, depth), linkArgs, &flow); err != nil {
		return database.JourneyFlow{}, fmt.Errorf("chdash: journey flow: links: %w", err)
	}
	return flow, nil
}

func (c *Client) scanFlowEntryOnly(ctx context.Context, stmt string, args []any, flow *database.JourneyFlow) error {
	qctx, cancel, q := c.queryCtx(ctx, stmt)
	defer cancel()
	rows, err := c.db.QueryContext(qctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var idx, sessions int64
		if err := rows.Scan(&idx, &sessions); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
		if err := flow.AddEntryOnly(int(idx), int(sessions)); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (c *Client) scanFlowColumns(ctx context.Context, stmt string, args []any, flow *database.JourneyFlow) error {
	qctx, cancel, q := c.queryCtx(ctx, stmt)
	defer cancel()
	rows, err := c.db.QueryContext(qctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			col, total, pages int64
			paths             []string
			counts            []int64
		)
		if err := rows.Scan(&col, &total, &pages, &paths, &counts); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
		if len(paths) != len(counts) {
			return fmt.Errorf("column %d: %d paths, %d counts", col, len(paths), len(counts))
		}
		top := make([]database.JourneyFlowPage, len(paths))
		for i := range paths {
			top[i] = database.JourneyFlowPage{Path: paths[i], Sessions: int(counts[i])}
		}
		if err := flow.SetColumn(int(col), int(total), int(pages), top); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (c *Client) scanFlowLinks(ctx context.Context, stmt string, args []any, flow *database.JourneyFlow) error {
	qctx, cancel, q := c.queryCtx(ctx, stmt)
	defer cancel()
	rows, err := c.db.QueryContext(qctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var hop, from, to, sessions int64
		if err := rows.Scan(&hop, &from, &to, &sessions); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
		if err := flow.AddLink(database.JourneyFlowLink{Hop: int(hop), From: int(from), To: int(to), Sessions: int(sessions)}); err != nil {
			return err
		}
	}
	return rows.Err()
}

// JourneyFirstDayCH is the data window's Journeys floor on ClickHouse: the site's first live day
// with a session, "YYYY-MM-DD", or ok=false when it has none.
func (c *Client) JourneyFirstDayCH(ctx context.Context, siteID string) (day string, ok bool, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	qctx, cancel, q := c.queryCtx(ctx, chjourneys.FirstDaySQL)
	defer cancel()
	var first *string
	if err = c.db.QueryRowContext(qctx, q, clickhouse.Named("site_id", siteID)).Scan(&first); err != nil {
		err = fmt.Errorf("chdash: journey first day: %w", err)
		return "", false, err
	}
	if first == nil {
		return "", false, nil
	}
	return *first, true, nil
}

// JourneyFirstDayCHArm adapts JourneyFirstDayCH to database.JourneyFirstDayCHArm, each call
// bounded by timeout.
func (c *Client) JourneyFirstDayCHArm(timeout time.Duration) database.JourneyFirstDayCHArm {
	return func(ctx context.Context, siteID string) (string, bool, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.JourneyFirstDayCH(cctx, siteID)
	}
}

// compileJourneyFilters compiles the journeys dimension filters (country / device / referrer —
// api.ParseJourneyFilters has already refused any other dimension) with chfilter and rebinds the
// "?" placeholders onto named parameters, since every other parameter of these statements is
// named and the driver refuses a mix (bindFilterPlaceholders' doc comment). matchAny is the page's "Match any"
// (database.PageFilters.Any): a session's flow counts when it fits any filter (chfilter.CompileMatch).
func compileJourneyFilters(filters []database.DimensionFilter, matchAny bool) (string, []any, error) {
	if len(filters) == 0 {
		return "", nil, nil
	}
	for _, f := range filters {
		if !database.ValidJourneyDimension(f.Dimension) {
			return "", nil, fmt.Errorf("unsupported journeys filter dimension %q", f.Dimension)
		}
	}
	where, args, _, err := chfilter.CompileMatch(filters, "", matchAny)
	if err != nil {
		return "", nil, err
	}
	where, named := bindFilterPlaceholders(where, args, "jf")
	return where, named, nil
}
