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

// ─── The site list's visitors per day (PULSE-236 B5, plan §9.2) ────────────────────────────────
//
// GET /sites/overview shows, for every site the caller can see, visitors on each of the site's
// last seven site-local days (today included). Postgres answers it from raw events in the site's
// current timezone (database.GetDailyVisitorsBatch, counted the way a raw day is counted here; it
// read the `dashboard_daily` rollup until PUL-17 Phase 2). Here every day
// is the dashboard's own single-day visitor count, exact, in the site's CURRENT timezone:
//
//   - a day servable from per-day state (the same per-day rule as the dashboard, daystateDayPins)
//     is read from ds_total — the pinned generation's visitor set, finalized;
//   - every other day (typically today, for a site nobody has viewed in the last 30 minutes, so
//     it has no open-day state) is counted raw: distinct coalesce(min(visitor_id), session_id)
//     over the day's pageview sessions, conviction and exclusion filtered exactly as ch_marks is.
//
// 🔑 The raw count keys visitors per SESSION, the dashboard per VISIT (ch_visits'
// coalesce(min(visitor_id), any(session_id)) per vid). The two agree whenever a session's
// visitor_id is constant, which the identity design guarantees for every row since the 26-08-2026
// rollout (visitor_id is derived server-side at ingest and inherited by a tab's later requests;
// measured 05-10-2026: 0 NULL visitor_id among 1.94 M production pageviews in the last 8 days). A
// session can only mix NULL and non-NULL across that rollout instant, more than 30 days before
// any day this window can reach. TestSiteListVisitorsEqualsTheDashboardPerDay pins the equality
// against the raw dashboard build.

// SiteListSite is one site of a site-list request: its timezone and the site-local days wanted,
// [Start, End] with Start a site-local midnight and End the last day's inclusive bound.
type SiteListSite struct {
	SiteID     string
	Timezone   string
	Loc        *time.Location
	Start, End time.Time
}

// siteListRawDay is one (site, day) the state cannot serve, with its UTC bounds [Start, End).
type siteListRawDay struct {
	siteID     string
	day        string
	start, end time.Time
}

// SiteListVisitors returns visitors per site-local day for every requested site, keyed by site id
// then YYYY-MM-DD. useState false (the DASHBOARD_CH_DAYSTATE kill switch off) reads no per-day
// state at all and counts every day raw — still exact, never a silent substitute for state that
// exists but failed: with useState true, a state read error is returned and the router serves
// Postgres. A day with no pageviews is absent (the caller zero-fills it, as for Postgres).
// Raw days wait for the CDC watermark to pass the request instant, within watermarkBudget, so a
// raw count is never older than the dashboard's own bound; a stale watermark is an error, and the
// router serves Postgres.
func (c *Client) SiteListVisitors(ctx context.Context, sites []SiteListSite, useState bool, openDayMode string, watermarkBudget time.Duration) (out map[string]map[string]int, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	out = make(map[string]map[string]int, len(sites))
	if len(sites) == 0 {
		return out, nil
	}
	snapshotAt := database.ReadSnapshotAt(ctx)

	// One watermark read BEFORE every site's meta read (design §4.2), shared by all of them.
	var wCommit time.Time
	if useState {
		if _, wCommit, err = c.daystateWatermark(ctx); err != nil {
			return nil, fmt.Errorf("chdash: site list: watermark: %w", err)
		}
	}

	var stSites, stDays []string
	var stGens []uint64
	var raw []siteListRawDay
	for _, s := range sites {
		if s.Loc == nil {
			return nil, fmt.Errorf("chdash: site list: site %s has no location", s.SiteID)
		}
		days := DaystateDays(s.Start, s.End, s.Loc)
		var pin *daystatePin
		if !wCommit.IsZero() {
			pin, err = c.daystateDayPins(ctx, wCommit, s.SiteID, s.Timezone, s.Loc, s.Start, s.End, openDayMode, time.Time{})
			if err != nil && !errors.Is(err, ErrDaystateIneligible) {
				return nil, err
			}
		}
		for i, d := range days {
			ds := d.Format("2006-01-02")
			if pin != nil && i < len(pin.verdicts) && pin.verdicts[i].Eligible {
				stSites, stDays, stGens = append(stSites, s.SiteID), append(stDays, ds), append(stGens, pin.gens[i])
				continue
			}
			next := time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, s.Loc)
			raw = append(raw, siteListRawDay{siteID: s.SiteID, day: ds, start: d.UTC(), end: next.UTC()})
		}
	}

	qctx := withQuerySettings(ctx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	add := func(site, day string, n uint64) {
		if out[site] == nil {
			out[site] = make(map[string]int)
		}
		out[site][day] = int(n)
	}

	if len(stSites) > 0 {
		rows, qerr := c.db.QueryContext(qctx, siteListStateSQL(),
			clickhouse.Named("sites", stSites), clickhouse.Named("days", stDays), clickhouse.Named("gens", stGens))
		if qerr != nil {
			return nil, fmt.Errorf("chdash: site list: state: %w", qerr)
		}
		for rows.Next() {
			var site, day string
			var n uint64
			if err = rows.Scan(&site, &day, &n); err != nil {
				rows.Close()
				return nil, fmt.Errorf("chdash: site list: state scan: %w", err)
			}
			add(site, day, n)
		}
		if err = rows.Close(); err != nil {
			return nil, fmt.Errorf("chdash: site list: state rows: %w", err)
		}
	}

	if len(raw) > 0 {
		if err = c.WaitForWatermark(ctx, snapshotAt, watermarkBudget); err != nil {
			return nil, err
		}
		rs := make([]string, len(raw))
		rstart := make([]time.Time, len(raw))
		rend := make([]time.Time, len(raw))
		gmin, gmax := raw[0].start, raw[0].end
		for i, r := range raw {
			rs[i], rstart[i], rend[i] = r.siteID, r.start, r.end
			if r.start.Before(gmin) {
				gmin = r.start
			}
			if r.end.After(gmax) {
				gmax = r.end
			}
		}
		rows, qerr := c.db.QueryContext(qctx, SiteListRawSQL(),
			clickhouse.Named("rs", rs), clickhouse.Named("rstart", rstart), clickhouse.Named("rend", rend),
			clickhouse.Named("gmin", gmin), clickhouse.Named("gmax", gmax))
		if qerr != nil {
			return nil, fmt.Errorf("chdash: site list: raw: %w", qerr)
		}
		for rows.Next() {
			var idx uint32
			var n uint64
			if err = rows.Scan(&idx, &n); err != nil {
				rows.Close()
				return nil, fmt.Errorf("chdash: site list: raw scan: %w", err)
			}
			if idx == 0 || int(idx) > len(raw) {
				rows.Close()
				return nil, fmt.Errorf("chdash: site list: raw row index %d out of range", idx)
			}
			r := raw[idx-1]
			add(r.siteID, r.day, n)
		}
		if err = rows.Close(); err != nil {
			return nil, fmt.Errorf("chdash: site list: raw rows: %w", err)
		}
	}
	return out, nil
}

// siteListStateSQL reads each (site, day, generation)'s visitor set from both ds_total tiers and
// finalizes it per (site, day). uniqExactMerge rather than finalizeAggregation on one row: a
// ReplacingMergeTree can briefly hold an unmerged duplicate of the same generation's row, and the
// union of identical sets is the set itself.
func siteListStateSQL() string {
	pick := `site_id IN {sites:Array(UUID)} AND day IN {days:Array(Date)}
			AND (site_id, day, generation) IN (
				SELECT s, d, g FROM (SELECT {sites:Array(UUID)} AS s, {days:Array(Date)} AS d, {gens:Array(UInt64)} AS g)
				ARRAY JOIN s, d, g
			)`
	return fmt.Sprintf(`SELECT toString(site_id) AS site, toString(day) AS d, toUInt64(uniqExactMerge(visitors)) AS visitors
		FROM (
			SELECT site_id, day, visitors FROM %[1]s WHERE %[3]s
			UNION ALL
			SELECT site_id, day, visitors FROM %[2]s WHERE %[3]s
		)
		GROUP BY site_id, day`,
		daystate.TableName("ds_total", daystate.Settled), daystate.TableName("ds_total", daystate.Settling), pick)
}

// SiteListRawSQL counts visitors per requested (site, day) from raw pageviews. Each row is
// assigned to the first (site, [start, end)) pair that contains it — explicit UTC bounds, because
// each site has its own timezone and ClickHouse's timezone argument must be a constant. A
// visitor is distinct coalesce(min(visitor_id), session_id) over a session's pageviews of that
// day (see this file's header on why per session equals the dashboard's per visit here). The
// row filter is ch_marks' own: not deleted, not excluded, not convicted.
func SiteListRawSQL() string {
	return `SELECT idx, toUInt64(uniqExact(vk)) AS visitors
	FROM (
		SELECT idx, session_id, coalesce(min(visitor_id), session_id) AS vk
		FROM (
			SELECT session_id, visitor_id,
				arrayFirstIndex((s, a, b) -> s = site_id AND a <= timestamp AND timestamp < b,
					{rs:Array(UUID)}, {rstart:Array(DateTime64(6, 'UTC'))}, {rend:Array(DateTime64(6, 'UTC'))}) AS idx
			FROM pulse.events FINAL
			WHERE site_id IN {rs:Array(UUID)} AND timestamp >= {gmin:DateTime64(6, 'UTC')} AND timestamp < {gmax:DateTime64(6, 'UTC')}
				AND _deleted = 0 AND excluded = false` + database.MarkedRowsExcludedCH("") + database.HeldSessionsExcludedCH("", database.HoldsScopeRS) + ` AND event_name = 'pageview'
		)
		WHERE idx > 0
		GROUP BY idx, session_id
	)
	GROUP BY idx
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}
