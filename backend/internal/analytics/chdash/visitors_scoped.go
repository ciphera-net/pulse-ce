package chdash

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── The Visitors page in beta: its ClickHouse arms (20-11-2026) ────────────────────────────────
//
// internal/database/visitors_scoped_ch_sql.go has the statements and the design note; internal/database/
// visitors_scoped.go decides which read answers and calls Guard before every raw read. This file binds and scans them.
// Design and rulings: an internal note ("The build", R98 to R116).
//
// The guard is the dashboard's for a filtered range over DASHBOARD_CH_MAX_RANGE (internal/api's
// chFilteredOverRangeScanGuard): the row versions of the site in range, counted from the primary key (RangeRowCount,
// no FINAL, an upper bound), times the full reads the statement makes, against DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS.
// Past it the read is refused with ErrTooManyRows, which the API answers with the dashboard's 422 ("This range is too
// large to break down. Choose a shorter range."). The count runs beside the CDC watermark wait, as checkRowGuard runs
// its estimate, so a read that fits pays no extra latency for finding that out.

// visitorScanGuard is VisitorScopedArms.Guard. A budget of zero or less skips the count: the Visitors reads have no
// other shape to fall back on, so "off" means unbounded, never refused (production's budget is 10,000,000).
func (c *Client) visitorScanGuard(ctx context.Context, siteID string, start, end time.Time, reads int, watermarkBudget time.Duration, scanBudget int64) error {
	// A range that ended before the request began needs the watermark only up to its own end (checkRowGuard's rule).
	waitAt := database.ReadSnapshotAt(ctx)
	if end.Before(waitAt) {
		waitAt = end
	}
	var (
		wmErr    error
		countErr error
		rows     int64
		wg       sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		wmErr = c.WaitForWatermark(ctx, waitAt, watermarkBudget)
	}()
	if scanBudget > 0 {
		rows, countErr = c.RangeRowCount(ctx, siteID, start, end)
	}
	wg.Wait()
	if wmErr != nil {
		return wmErr
	}
	if countErr != nil {
		// Never an unguarded read: a skipped guard on a large site is a long statement holding a slot.
		return countErr
	}
	return visitorScanBudgetCheck(rows, reads, scanBudget)
}

// visitorScanBudgetCheck is the guard's decision: rows row versions, read reads times (at least once), against
// budget; zero or less is no limit. Past it, an error wrapping ErrTooManyRows.
func visitorScanBudgetCheck(rows int64, reads int, budget int64) error {
	if reads < 1 {
		reads = 1
	}
	if budget > 0 && rows*int64(reads) > budget {
		return fmt.Errorf("chdash: visitors: %d row versions in range read %d times exceeds the scan budget %d (DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS): %w",
			rows, reads, budget, ErrTooManyRows)
	}
	return nil
}

// visitorScopeWhere compiles a scoped read's filter into the statements' scopeWhere and its named arguments: the
// dimension filter's session scope (chfilter.CompileMatch's sessionScope, Match any included, its "?" placeholders
// rebound as {vf<i>:String}) and the event conditions (database.EventConditionsCH, {ec<i>_*}).
func visitorScopeWhere(q database.VisitorScopedQuery) (string, []any, error) {
	var (
		where string
		args  []any
	)
	if len(q.Filters.Dimensions) > 0 {
		_, filterArgs, sessionScope, err := chfilter.CompileMatch(q.Filters.Dimensions, q.Timezone, q.Filters.Any)
		if err != nil {
			return "", nil, err
		}
		bound, named := bindFilterPlaceholders(sessionScope, filterArgs, "vf")
		where += database.VisitorFilterSessionScopeCH(bound)
		args = append(args, named...)
	}
	if len(q.Filters.Events) > 0 {
		params := map[string]any{}
		where += database.EventConditionsCH(q.Filters.Events, q.SiteID, q.Start, q.End, params)
		for k, v := range params {
			args = append(args, clickhouse.Named(k, v))
		}
	}
	return where, args, nil
}

// visitorScopedArgs binds a scoped statement: the site, the zone, the range, the site's named events (never nil: an
// empty array binds as one) and the scope's own arguments, then extra.
func visitorScopedArgs(q database.VisitorScopedQuery, scopeArgs []any, extra ...any) []any {
	named := q.Named
	if named == nil {
		named = []string{}
	}
	args := []any{
		clickhouse.Named("site_id", q.SiteID),
		clickhouse.Named("tz", q.Timezone),
		clickhouse.Named("start", q.Start.UTC()),
		clickhouse.Named("end", q.End.UTC()),
		clickhouse.Named("named", named),
	}
	args = append(args, scopeArgs...)
	return append(args, extra...)
}

// visitorScopedSortOK re-checks the ORDER BY a scoped page splices: a VALUE of database.VisitorScopedSortColumns and
// ASC or DESC, so this package never splices an unvetted string.
func visitorScopedSortOK(sortCol, order string) bool {
	if order != "ASC" && order != "DESC" {
		return false
	}
	for _, col := range database.VisitorScopedSortColumns {
		if col == sortCol {
			return true
		}
	}
	return false
}

// VisitorScopedPage is one page of a scoped list (database.VisitorScopedPageCHSQL). The Guard has run.
func (c *Client) VisitorScopedPage(ctx context.Context, q database.VisitorScopedQuery, sortCol, order string, limit, offset int) (out []database.VisitorListRow, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if !visitorScopedSortOK(sortCol, order) {
		// Unreachable: database.ListVisitors maps the request through its own allowlist first.
		err = fmt.Errorf("chdash: visitor scoped page: unsupported order %q %q", sortCol, order)
		return nil, err
	}
	if limit < 0 {
		limit = 0
	}
	if offset < 0 {
		offset = 0
	}
	where, scopeArgs, cerr := visitorScopeWhere(q)
	if cerr != nil {
		err = fmt.Errorf("chdash: visitor scoped page: %w", cerr)
		return nil, err
	}
	rows, cancel, qerr := c.visitorStateQuery(ctx, database.VisitorScopedPageCHSQL(chevents.Current(), where, q.Only, sortCol, order), 0, 0,
		visitorScopedArgs(q, scopeArgs, clickhouse.Named("limit_n", uint64(limit)), clickhouse.Named("offset_n", uint64(offset))))
	if qerr != nil {
		err = fmt.Errorf("chdash: visitor scoped page: %w", qerr)
		return nil, err
	}
	defer cancel()
	defer rows.Close()
	out = []database.VisitorListRow{}
	for rows.Next() {
		var (
			r                    database.VisitorListRow
			visits, pv, evs, own int64
		)
		if serr := rows.Scan(&r.VisitorKey, &r.Month, &r.FirstSeen, &r.LastSeen, &visits, &pv, &evs, &own); serr != nil {
			err = fmt.Errorf("chdash: visitor scoped page: scan: %w", serr)
			return nil, err
		}
		r.Visits, r.Pageviews, r.Events = int(visits), int(pv), int(evs)
		o := int(own)
		r.OwnEvents = &o
		out = append(out, r)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: visitor scoped page: %w", rerr)
		return nil, err
	}
	return out, nil
}

// VisitorScopedTotal is a scoped list's total (database.VisitorScopedTotalCHSQL). The Guard has run.
func (c *Client) VisitorScopedTotal(ctx context.Context, q database.VisitorScopedQuery) (total int, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	where, scopeArgs, cerr := visitorScopeWhere(q)
	if cerr != nil {
		err = fmt.Errorf("chdash: visitor scoped total: %w", cerr)
		return 0, err
	}
	rows, cancel, qerr := c.visitorStateQuery(ctx, database.VisitorScopedTotalCHSQL(chevents.Current(), where, q.Only), 0, 0, visitorScopedArgs(q, scopeArgs))
	if qerr != nil {
		err = fmt.Errorf("chdash: visitor scoped total: %w", qerr)
		return 0, err
	}
	defer cancel()
	defer rows.Close()
	var n uint64
	for rows.Next() {
		if serr := rows.Scan(&n); serr != nil {
			err = fmt.Errorf("chdash: visitor scoped total: scan: %w", serr)
			return 0, err
		}
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: visitor scoped total: %w", rerr)
		return 0, err
	}
	return int(n), nil
}

// VisitorScopedSummary is the strip over a filtered range (database.VisitorScopedSummaryCHSQL). The Guard has run.
func (c *Client) VisitorScopedSummary(ctx context.Context, q database.VisitorScopedQuery) (out database.VisitorSummary, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	where, scopeArgs, cerr := visitorScopeWhere(q)
	if cerr != nil {
		err = fmt.Errorf("chdash: visitor scoped summary: %w", cerr)
		return out, err
	}
	rows, cancel, qerr := c.visitorStateQuery(ctx, database.VisitorScopedSummaryCHSQL(chevents.Current(), where), 0, 0, visitorScopedArgs(q, scopeArgs))
	if qerr != nil {
		err = fmt.Errorf("chdash: visitor scoped summary: %w", qerr)
		return out, err
	}
	defer cancel()
	defer rows.Close()
	for rows.Next() {
		var (
			visitors, pv, visits, converted uint64
			seconds                         *float64
		)
		if serr := rows.Scan(&visitors, &pv, &visits, &seconds, &converted); serr != nil {
			err = fmt.Errorf("chdash: visitor scoped summary: scan: %w", serr)
			return out, err
		}
		conv := int(converted)
		out = database.VisitorSummary{Visitors: int(visitors), Pageviews: int(pv), Visits: int(visits), Seconds: seconds, Converted: &conv}
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: visitor scoped summary: %w", rerr)
		return out, err
	}
	return out, nil
}

// visitorStateSummarySQL is database.VisitorStateSummaryCHSQL over the plan's served days: their ds_visit rows and
// their ds_goal sets for the named events, at the pinned (day, generation) pairs.
func visitorStateSummarySQL(n int) string {
	return database.VisitorStateSummaryCHSQL(chevents.Current(), n,
		daystate.VisitStateUnion("ds_visit", "pageviews, duration", ""),
		daystate.VisitStateUnion("ds_goal", "visitors", "event_name IN {named:Array(String)}"))
}

// VisitorStateSummary is the strip's pages, visits, seconds and Converted over an unscoped plan (visitorStateSummarySQL),
// waiting for the watermark first when the plan has a raw part. Visitors is left 0: the caller takes it from
// VisitorStateTotal, the roster's exact total.
func (c *Client) VisitorStateSummary(ctx context.Context, siteID, tz string, plan database.VisitorStatePlan, named []string, watermarkBudget time.Duration) (out database.VisitorSummary, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if named == nil {
		named = []string{}
	}
	rows, cancel, qerr := c.visitorStateQuery(ctx, visitorStateSummarySQL(len(plan.Raw)), len(plan.Raw), watermarkBudget,
		visitorStateArgs(siteID, plan, clickhouse.Named("tz", tz), clickhouse.Named("named", named)))
	if qerr != nil {
		err = fmt.Errorf("chdash: visitor state summary: %w", qerr)
		return out, err
	}
	defer cancel()
	defer rows.Close()
	for rows.Next() {
		var (
			pv, visits, converted uint64
			closedSecs, rawSecs   *float64
		)
		if serr := rows.Scan(&pv, &visits, &closedSecs, &rawSecs, &converted); serr != nil {
			err = fmt.Errorf("chdash: visitor state summary: scan: %w", serr)
			return out, err
		}
		conv := int(converted)
		out = database.VisitorSummary{Pageviews: int(pv), Visits: int(visits), Seconds: addSeconds(closedSecs, rawSecs), Converted: &conv}
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: visitor state summary: %w", rerr)
		return out, err
	}
	return out, nil
}

// addSeconds adds two optional sums: nil only when neither was measured.
func addSeconds(a, b *float64) *float64 {
	switch {
	case a == nil && b == nil:
		return nil
	case a == nil:
		v := *b
		return &v
	case b == nil:
		v := *a
		return &v
	}
	v := *a + *b
	return &v
}

// VisitorDaysByKeys is the listed identities' days (database.VisitorDaysByKeysCHSQL). The Guard has run.
func (c *Client) VisitorDaysByKeys(ctx context.Context, siteID string, keys []string, start, end time.Time, perKey int) (out []database.VisitorDayRow, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if len(keys) == 0 {
		return nil, nil
	}
	if perKey < 1 {
		perKey = 1
	}
	rows, cancel, qerr := c.visitorStateQuery(ctx, database.VisitorDaysByKeysCHSQL(chevents.Current()), 0, 0, []any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()),
		clickhouse.Named("keys", keys),
		clickhouse.Named("per_key", uint32(perKey)),
	})
	if qerr != nil {
		err = fmt.Errorf("chdash: visitor days: %w", qerr)
		return nil, err
	}
	defer cancel()
	defer rows.Close()
	for rows.Next() {
		var (
			r             database.VisitorDayRow
			visitNo, ownN uint64
		)
		if serr := rows.Scan(&r.Key, &r.SessionID, &visitNo, &r.Step.Timestamp, &r.Step.EventName, &r.Step.Path,
			&r.Step.Properties, &r.Step.Duration, &r.Step.ScrollDepth, &ownN); serr != nil {
			err = fmt.Errorf("chdash: visitor days: scan: %w", serr)
			return nil, err
		}
		r.VisitNo, r.OwnEvents = int(visitNo), int(ownN)
		out = append(out, r)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: visitor days: %w", rerr)
		return nil, err
	}
	return out, nil
}

// VisitCampaigns is one identity's visits' campaign tags by visit key (database.VisitCampaignsCHSQL). The Guard has
// run.
func (c *Client) VisitCampaigns(ctx context.Context, siteID, key string, start, end time.Time) (out map[string]database.VisitCampaign, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	rows, cancel, qerr := c.visitorStateQuery(ctx, database.VisitCampaignsCHSQL(), 0, 0, []any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()),
		clickhouse.Named("key", key),
	})
	if qerr != nil {
		err = fmt.Errorf("chdash: visit campaigns: %w", qerr)
		return nil, err
	}
	defer cancel()
	defer rows.Close()
	out = map[string]database.VisitCampaign{}
	for rows.Next() {
		var (
			sessionID string
			visitNo   uint64
			v         database.VisitCampaign
		)
		if serr := rows.Scan(&sessionID, &visitNo, &v.Source, &v.Medium, &v.Campaign); serr != nil {
			err = fmt.Errorf("chdash: visit campaigns: scan: %w", serr)
			return nil, err
		}
		out[fmt.Sprintf("%s:%d", sessionID, visitNo)] = v
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: visit campaigns: %w", rerr)
		return nil, err
	}
	return out, nil
}

// VisitorScopedArms installs this file's reads as the Visitors page's arms, each call bounded by timeout (the
// dashboard engine's per-attempt budget, as VisitorStateArms), the guard over scanBudget
// (DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS).
func (c *Client) VisitorScopedArms(timeout, watermarkBudget time.Duration, scanBudget int64) *database.VisitorScopedArms {
	bound := func(ctx context.Context) (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, timeout)
	}
	return &database.VisitorScopedArms{
		Guard: func(ctx context.Context, siteID string, start, end time.Time, reads int) error {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.visitorScanGuard(cctx, siteID, start, end, reads, watermarkBudget, scanBudget)
		},
		Page: func(ctx context.Context, q database.VisitorScopedQuery, sortCol, order string, limit, offset int) ([]database.VisitorListRow, error) {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.VisitorScopedPage(cctx, q, sortCol, order, limit, offset)
		},
		Total: func(ctx context.Context, q database.VisitorScopedQuery) (int, error) {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.VisitorScopedTotal(cctx, q)
		},
		ScopedSummary: func(ctx context.Context, q database.VisitorScopedQuery) (database.VisitorSummary, error) {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.VisitorScopedSummary(cctx, q)
		},
		StateSummary: func(ctx context.Context, siteID, timezone string, plan database.VisitorStatePlan, named []string) (database.VisitorSummary, error) {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.VisitorStateSummary(cctx, siteID, timezone, plan, named, watermarkBudget)
		},
		Days: func(ctx context.Context, siteID string, keys []string, start, end time.Time, perKey int) ([]database.VisitorDayRow, error) {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.VisitorDaysByKeys(cctx, siteID, keys, start, end, perKey)
		},
		Campaigns: func(ctx context.Context, siteID, key string, start, end time.Time) (map[string]database.VisitCampaign, error) {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.VisitCampaigns(cctx, siteID, key, start, end)
		},
	}
}
