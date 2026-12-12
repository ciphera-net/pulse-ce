package chdash

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"golang.org/x/sync/errgroup"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── The Visitors surface on per-day state (CH_READ_VISITORS) ──────────────────────────────────
//
// internal/database/visitors_state.go owns the split and the merges; this file owns the
// statements. Served closed days read ds_visit / ds_visitor_set at the generation VisitorStatePin
// pinned (daystate.VisitStateUnion); the raw part of a request reads pulse.events with the live
// arms' own statements over N ranges (database.VisitorRaw*CHSQL). A statement that touches the raw
// part waits for the CDC watermark first, exactly as the live arms do; a statement that reads only
// state does not need to — a served day is a closed, built day.
// Design: an internal note

// VisitorStatePin reads ds_meta for closed site-local days (midnights in the site's zone) and
// decides which ds_visit can serve: a current generation built under the site's CURRENT timezone,
// the running DefHash, and AFTER the day ended (daystate.BuildChunk writes a day's visits only once
// it has closed, deciding with the same built_at it stores). Markers are deliberately not read: a
// dirty day is served from its current generation until the builder rebuilds it, the contract the
// Postgres confirmed-day gate gave visit_rollup until that table was retired.
func (c *Client) VisitorStatePin(ctx context.Context, siteID, tz string, days []time.Time) (out []database.VisitorStateDay, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if len(days) == 0 {
		return nil, nil
	}
	loc, lerr := time.LoadLocation(tz)
	if lerr != nil {
		loc = time.UTC
	}
	metas, merr := c.DayStateMeta(ctx, siteID, days, tz)
	if merr != nil {
		err = fmt.Errorf("chdash: visitor state pin: %w", merr)
		return nil, err
	}
	byDay := make(map[string]DayMeta, len(metas))
	for _, m := range metas {
		byDay[m.Day.Format("2006-01-02")] = m
	}
	defHash := daystate.DefHash()
	out = make([]database.VisitorStateDay, len(days))
	for i, d := range days {
		dayEnd := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1)
		m, ok := byDay[d.Format("2006-01-02")]
		out[i] = database.VisitorStateDay{Day: d, Generation: m.Generation,
			Servable: ok && m.TZ == tz && m.DefHash == defHash && !m.BuiltAt.Before(dayEnd)}
	}
	return out, nil
}

// visitorStateTotalSQL is the exact pager total over a plan with n raw ranges: the served days'
// stored identity sets merged with the raw part's per-session identities, then counted once.
func visitorStateTotalSQL(n int) string {
	return `
	SELECT toUInt64(uniqExactMerge(st)) FROM (
		SELECT identities AS st FROM ` + daystate.VisitStateUnion("ds_visitor_set", "identities", "") + `
		UNION ALL
		SELECT uniqExactState(vkey, vmonth) AS st FROM (` + database.VisitorRawSessionKeysCHSQL(n) + `)
	)
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// visitorStatePageSQL is the count-sorted page over a plan with n raw ranges — ListVisitors'
// Postgres statement (visitorClosedAggCTE + visitorAggPageTail) on ClickHouse: per (vkey, vmonth)
// from the served days' visits, the same from the raw part (database.VisitorRawAggCHSQL), merged,
// ordered by the allowlisted column then vkey, one page. sortCol and order come from
// database.VisitorSortColumns and the handler's asc/desc allowlist, never from request text.
// vmonth is a final tie-break Postgres does not carry: two rows of one key (a key seen in two
// months) tied on the sort column are in plan order there, and in month order here.
func visitorStatePageSQL(n int, sortCol, order string) string {
	return `
	WITH closed AS (
		SELECT vkey, vmonth, min(started_at) AS f, max(ended_at) AS l,
			toInt64(sum(pageviews)) AS pv, toInt64(sum(events)) AS ev, toInt64(count()) AS vis
		FROM ` + daystate.VisitStateUnion("ds_visit", "vkey, vmonth, started_at, ended_at, pageviews, events", "") + `
		GROUP BY vkey, vmonth
	),
	live AS (` + database.VisitorRawAggCHSQL(n) + `
	),
	merged AS (
		SELECT vkey, vmonth, f, l, pv, ev, vis FROM closed
		UNION ALL
		SELECT vkey, vmonth, f, l, pv, ev, vis FROM live
	),
	agg AS (
		SELECT vkey, vmonth, min(f) AS first_seen, max(l) AS last_seen,
			sum(pv) AS pageviews, sum(ev) AS events, sum(vis) AS visits
		FROM merged
		GROUP BY vkey, vmonth
	)
	SELECT vkey, vmonth, first_seen, last_seen, visits, pageviews, events
	FROM agg
	ORDER BY ` + sortCol + ` ` + order + `, vkey ASC, vmonth ASC
	LIMIT {limit_n:UInt64} OFFSET {offset_n:UInt64}
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// visitorStateRecencySQL is one walk segment over served days: per vkey, its last visit's end
// newest first (desc) or its first visit's start oldest first, ties vkey ASC — closedDaySegment's
// statement over ds_visit, for one or several consecutive days.
func visitorStateRecencySQL(desc bool) string {
	extremum, dir := "min(started_at)", "ASC"
	if desc {
		extremum, dir = "max(ended_at)", "DESC"
	}
	return `
	SELECT vkey, ` + extremum + ` AS extremum
	FROM ` + daystate.VisitStateUnion("ds_visit", "vkey, started_at, ended_at", "") + `
	GROUP BY vkey
	ORDER BY extremum ` + dir + `, vkey ASC
	LIMIT {limit_n:UInt64}`
}

// visitorStateVisitsSQL is the served days' visits whose vkey is in {keys} — the per-visit rows
// visit_rollup held for the keys until it was retired.
var visitorStateVisitsSQL = `
	SELECT vkey, vmonth, session_id, visit_no, started_at, ended_at, pageviews, events,
		entry_path, referrer, exit_path, duration, has_duration_signal,
		country, region, city, device_type, browser, os, language, screen_resolution, timezone
	FROM ` + daystate.VisitStateUnion("ds_visit", `vkey, vmonth, session_id, visit_no, started_at, ended_at, pageviews, events,
		entry_path, referrer, exit_path, duration, has_duration_signal,
		country, region, city, device_type, browser, os, language, screen_resolution, timezone`, "vkey IN {keys:Array(String)}")

// visitorStateArgs binds a plan: the pinned days and generations, and each raw range as
// {from<i>}/{to<i>}.
func visitorStateArgs(siteID string, plan database.VisitorStatePlan, extra ...any) []any {
	args := []any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("days", plan.Days),
		clickhouse.Named("generations", plan.Generations),
	}
	for i, r := range plan.Raw {
		args = append(args,
			clickhouse.Named(fmt.Sprintf("from%d", i), r.From.UTC()),
			clickhouse.Named(fmt.Sprintf("to%d", i), r.To.UTC()))
	}
	return append(args, extra...)
}

// visitorStateQuery runs q with the client's per-query settings and execution cap, after waiting
// for the watermark when the statement reads the raw part (raw > 0).
func (c *Client) visitorStateQuery(ctx context.Context, q string, raw int, watermarkBudget time.Duration, args []any) (*sql.Rows, context.CancelFunc, error) {
	if raw > 0 {
		if err := c.WaitForWatermark(ctx, database.ReadSnapshotAt(ctx), watermarkBudget); err != nil {
			return nil, func() {}, err
		}
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	rows, err := c.db.QueryContext(settingsCtx, q, args...)
	if err != nil {
		cancel()
		return nil, func() {}, err
	}
	return rows, cancel, nil
}

// VisitorStateTotal is the exact number of distinct (vkey, vmonth) over the plan.
func (c *Client) VisitorStateTotal(ctx context.Context, siteID, tz string, plan database.VisitorStatePlan, watermarkBudget time.Duration) (total int, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	rows, cancel, qerr := c.visitorStateQuery(ctx, visitorStateTotalSQL(len(plan.Raw)), len(plan.Raw), watermarkBudget,
		visitorStateArgs(siteID, plan, clickhouse.Named("tz", tz)))
	if qerr != nil {
		err = fmt.Errorf("chdash: visitor state total: %w", qerr)
		return 0, err
	}
	defer cancel()
	defer rows.Close()
	var n uint64
	for rows.Next() {
		if serr := rows.Scan(&n); serr != nil {
			err = fmt.Errorf("chdash: visitor state total: scan: %w", serr)
			return 0, err
		}
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: visitor state total: %w", rerr)
		return 0, err
	}
	return int(n), nil
}

// VisitorStatePage is the count-sorted page over the plan (visitorStatePageSQL).
func (c *Client) VisitorStatePage(ctx context.Context, siteID, tz string, plan database.VisitorStatePlan, sortCol, order string, limit, offset int, watermarkBudget time.Duration) (out []database.VisitorListRow, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if _, ok := visitorStateSortColumns[sortCol]; !ok || (order != "ASC" && order != "DESC") {
		// Unreachable: database.ListVisitors maps the request through its own allowlist first.
		err = fmt.Errorf("chdash: visitor state page: unsupported order %q %q", sortCol, order)
		return nil, err
	}
	if limit < 0 {
		limit = 0
	}
	if offset < 0 {
		offset = 0
	}
	rows, cancel, qerr := c.visitorStateQuery(ctx, visitorStatePageSQL(len(plan.Raw), sortCol, order), len(plan.Raw), watermarkBudget,
		visitorStateArgs(siteID, plan, clickhouse.Named("tz", tz),
			clickhouse.Named("limit_n", uint64(limit)), clickhouse.Named("offset_n", uint64(offset))))
	if qerr != nil {
		err = fmt.Errorf("chdash: visitor state page: %w", qerr)
		return nil, err
	}
	defer cancel()
	defer rows.Close()
	out = []database.VisitorListRow{}
	for rows.Next() {
		var (
			r               database.VisitorListRow
			visits, pv, evs int64
		)
		if serr := rows.Scan(&r.VisitorKey, &r.Month, &r.FirstSeen, &r.LastSeen, &visits, &pv, &evs); serr != nil {
			err = fmt.Errorf("chdash: visitor state page: scan: %w", serr)
			return nil, err
		}
		r.Visits, r.Pageviews, r.Events = int(visits), int(pv), int(evs)
		out = append(out, r)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: visitor state page: %w", rerr)
		return nil, err
	}
	return out, nil
}

// visitorStateSortColumns is the set of ORDER BY columns visitorStatePageSQL accepts: the VALUES of
// database.VisitorSortColumns, re-checked here so this package never splices an unvetted string.
var visitorStateSortColumns = func() map[string]bool {
	out := map[string]bool{}
	for _, col := range database.VisitorSortColumns {
		out[col] = true
	}
	return out
}()

// VisitorStateRecency is one walk segment over served days (visitorStateRecencySQL).
func (c *Client) VisitorStateRecency(ctx context.Context, siteID string, days []string, gens []uint64, desc bool, limit int) (out []database.VisitorRecencyCandidate, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if limit < 0 {
		limit = 0
	}
	plan := database.VisitorStatePlan{Days: days, Generations: gens}
	rows, cancel, qerr := c.visitorStateQuery(ctx, visitorStateRecencySQL(desc), 0, 0,
		visitorStateArgs(siteID, plan, clickhouse.Named("limit_n", uint64(limit))))
	if qerr != nil {
		err = fmt.Errorf("chdash: visitor state recency: %w", qerr)
		return nil, err
	}
	defer cancel()
	defer rows.Close()
	for rows.Next() {
		var k database.VisitorRecencyCandidate
		if serr := rows.Scan(&k.Key, &k.Extremum); serr != nil {
			err = fmt.Errorf("chdash: visitor state recency: scan: %w", serr)
			return nil, err
		}
		out = append(out, k)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: visitor state recency: %w", rerr)
		return nil, err
	}
	return out, nil
}

// VisitorStateVisitsByKeys is every visit of the keys over the plan: the served days' ds_visit rows
// whose vkey is in keys, then the raw part's visits of the sessions matching them
// (database.VisitorRawVisitsByKeysCHSQL, scanned by scanVisitorLiveVisits).
func (c *Client) VisitorStateVisitsByKeys(ctx context.Context, siteID, tz string, plan database.VisitorStatePlan, keys []string, watermarkBudget time.Duration) (out []database.VisitorLiveVisit, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if len(keys) == 0 {
		return nil, nil
	}
	// The served days and the raw part are two independent statements: run them side by side
	// (two in flight, as every state read), the state rows first in the result.
	var stateRows, rawRows []database.VisitorLiveVisit
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		var err error
		stateRows, err = c.visitorStateVisits(gctx, siteID, plan, keys)
		return err
	})
	g.Go(func() error {
		var err error
		rawRows, err = c.visitorRawVisits(gctx, siteID, tz, plan, keys, watermarkBudget)
		return err
	})
	if err = g.Wait(); err != nil {
		return nil, err
	}
	return append(stateRows, rawRows...), nil
}

// visitorStateVisits is the served days' ds_visit rows whose vkey is in keys.
func (c *Client) visitorStateVisits(ctx context.Context, siteID string, plan database.VisitorStatePlan, keys []string) (out []database.VisitorLiveVisit, err error) {
	if len(plan.Days) > 0 {
		rows, cancel, qerr := c.visitorStateQuery(ctx, visitorStateVisitsSQL, 0, 0,
			visitorStateArgs(siteID, database.VisitorStatePlan{Days: plan.Days, Generations: plan.Generations},
				clickhouse.Named("keys", keys)))
		if qerr != nil {
			err = fmt.Errorf("chdash: visitor state visits: %w", qerr)
			return nil, err
		}
		for rows.Next() {
			var (
				v                database.VisitorLiveVisit
				visitNo, pv, evs uint32
				deviceType       string
			)
			if serr := rows.Scan(&v.Key, &v.Month, &v.SessionID, &visitNo, &v.StartedAt, &v.EndedAt, &pv, &evs,
				&v.EntryPath, &v.Referrer, &v.ExitPath, &v.Duration, &v.HasDurationSignal,
				&v.Country, &v.Region, &v.City, &deviceType, &v.Browser, &v.OS, &v.Language,
				&v.ScreenResolution, &v.Timezone); serr != nil {
				rows.Close()
				cancel()
				err = fmt.Errorf("chdash: visitor state visits: scan: %w", serr)
				return nil, err
			}
			v.VisitNo, v.Pageviews, v.Events = int(visitNo), int(pv), int(evs)
			dt := deviceType
			v.DeviceType = &dt // NOT NULL, as events.device_type is
			out = append(out, v)
		}
		rerr := rows.Err()
		rows.Close()
		cancel()
		if rerr != nil {
			err = fmt.Errorf("chdash: visitor state visits: %w", rerr)
			return nil, err
		}
	}
	return out, nil
}

// visitorRawVisits is the raw part's visits of the sessions matching keys.
func (c *Client) visitorRawVisits(ctx context.Context, siteID, tz string, plan database.VisitorStatePlan, keys []string, watermarkBudget time.Duration) (out []database.VisitorLiveVisit, err error) {
	if len(plan.Raw) == 0 {
		return nil, nil
	}
	rows, cancel, qerr := c.visitorStateQuery(ctx, database.VisitorRawVisitsByKeysCHSQL(chevents.Current(), len(plan.Raw)), len(plan.Raw), watermarkBudget,
		visitorStateArgs(siteID, database.VisitorStatePlan{Raw: plan.Raw}, clickhouse.Named("tz", tz), clickhouse.Named("keys", keys)))
	if qerr != nil {
		err = fmt.Errorf("chdash: visitor state raw visits: %w", qerr)
		return nil, err
	}
	defer cancel()
	defer rows.Close()
	if out, err = scanVisitorLiveVisits(rows); err != nil {
		return nil, fmt.Errorf("chdash: visitor state raw visits: %w", err)
	}
	return out, nil
}

// VisitorStateArms installs the statements as the per-day-state seam's arms, each call bounded by
// timeout (the dashboard engine's per-attempt budget, as VisitorCHArms).
func (c *Client) VisitorStateArms(timeout, watermarkBudget time.Duration) *database.VisitorStateArms {
	bound := func(ctx context.Context) (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, timeout)
	}
	return &database.VisitorStateArms{
		PinDays: func(ctx context.Context, siteID, timezone string, days []time.Time) ([]database.VisitorStateDay, error) {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.VisitorStatePin(cctx, siteID, timezone, days)
		},
		Total: func(ctx context.Context, siteID, timezone string, plan database.VisitorStatePlan) (int, error) {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.VisitorStateTotal(cctx, siteID, timezone, plan, watermarkBudget)
		},
		Page: func(ctx context.Context, siteID, timezone string, plan database.VisitorStatePlan, sortCol, order string, limit, offset int) ([]database.VisitorListRow, error) {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.VisitorStatePage(cctx, siteID, timezone, plan, sortCol, order, limit, offset, watermarkBudget)
		},
		StateRecency: func(ctx context.Context, siteID string, days []string, gens []uint64, desc bool, limit int) ([]database.VisitorRecencyCandidate, error) {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.VisitorStateRecency(cctx, siteID, days, gens, desc, limit)
		},
		RawRecency: func(ctx context.Context, siteID string, r database.VisitorLiveRange, desc bool, limit int) ([]database.VisitorRecencyCandidate, error) {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.VisitorLiveRecencyCH(cctx, siteID, r, desc, limit, database.ReadSnapshotAt(cctx), watermarkBudget)
		},
		VisitsByKeys: func(ctx context.Context, siteID, timezone string, plan database.VisitorStatePlan, keys []string) ([]database.VisitorLiveVisit, error) {
			cctx, cancel := bound(ctx)
			defer cancel()
			return c.VisitorStateVisitsByKeys(cctx, siteID, timezone, plan, keys, watermarkBudget)
		},
	}
}
