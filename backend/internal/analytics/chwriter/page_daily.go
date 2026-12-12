package chwriter

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── pulse.page_daily (PUL-17 Phase 2) ─────────────────────────────────────────────────────────
//
// The legacy aggregator's page_daily write (database.PageDailyCHWriter, installed by cmd/server):
// since the Postgres table was retired this is the ONLY copy of page_daily. The model is
// database/page_daily_ch.go's header: a ReplacingMergeTree(version, deleted) on (site_id, date,
// path), changed paths re-inserted at a higher version, vanished paths tombstoned.

// Client implements database.PageDailyCHWriter.
var _ database.PageDailyCHWriter = (*Client)(nil)

// PageDailyLiveRow is one live (site, day, path) row with the version that wrote it.
type PageDailyLiveRow struct {
	database.PageDailyRow
	Version uint64
}

// PageDailyInsert is one row to insert: numbers at a version, or (Deleted) a tombstone.
type PageDailyInsert struct {
	Path      string
	Pageviews int64
	Visitors  int64
	Version   uint64
	Deleted   bool
}

// civilDate is day's calendar date in day's own location as a UTC midnight — the value a Date
// column stores for it. The aggregator hands the site-local midnight; the date is the site's.
func civilDate(day time.Time) time.Time {
	y, m, d := day.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// LiveDay returns (siteID, day)'s live rows (database.PageDailyCHCurrentDaySQL).
func (c *Client) LiveDay(ctx context.Context, siteID string, day time.Time) ([]PageDailyLiveRow, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := c.ensureSchema(ctx); err != nil {
		return nil, err
	}
	// * The date goes as YYYY-MM-DD text: the native driver renders a time.Time parameter as epoch
	// * seconds, which a {date:Date} parameter refuses (code 457, measured on 25.8.33.6).
	rows, err := c.conn.Query(ctx, database.PageDailyCHCurrentDaySQL,
		clickhouse.Named("site_id", siteID), clickhouse.Named("date", civilDate(day).Format("2006-01-02")))
	if err != nil {
		return nil, fmt.Errorf("chwriter: page_daily day read: %w", err)
	}
	defer rows.Close()
	var out []PageDailyLiveRow
	for rows.Next() {
		var r PageDailyLiveRow
		if err := rows.Scan(&r.Path, &r.Pageviews, &r.Visitors, &r.Version); err != nil {
			return nil, fmt.Errorf("chwriter: page_daily day read: scan: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chwriter: page_daily day read: %w", err)
	}
	return out, nil
}

// Insert writes rows for (siteID, day) as ONE batch (one part on the server). An empty slice is a
// no-op with no round trip.
func (c *Client) Insert(ctx context.Context, siteID string, day time.Time, rows []PageDailyInsert) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if len(rows) == 0 {
		return nil
	}
	if err := c.ensureSchema(ctx); err != nil {
		return err
	}
	batch, err := c.conn.PrepareBatch(ctx, database.PageDailyCHInsertSQL)
	if err != nil {
		return fmt.Errorf("chwriter: page_daily insert: prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()
	date := civilDate(day)
	for _, r := range rows {
		var pv, vis uint64
		if r.Pageviews > 0 {
			pv = uint64(r.Pageviews)
		}
		if r.Visitors > 0 {
			vis = uint64(r.Visitors)
		}
		var deleted uint8
		if r.Deleted {
			deleted, pv, vis = 1, 0, 0
		}
		if err := batch.Append(siteID, date, r.Path, pv, vis, r.Version, deleted); err != nil {
			return fmt.Errorf("chwriter: page_daily insert: append: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("chwriter: page_daily insert: send: %w", err)
	}
	return nil
}

// WriteDay makes (siteID, day)'s live rows equal rows at version: it reads the live rows, and
// inserts database.PageDailyCHDiff's changed paths and tombstones — nothing when nothing changed.
//
// The read and the insert are not one transaction (ClickHouse has none to offer here); what makes
// that safe is the version. Any write this one did not see, made from a NEWER read, carries a
// higher version and wins its keys regardless of which insert lands last; see
// database/page_daily_ch.go's header for the one race that remains and why the Postgres writer
// has it too.
func (c *Client) WriteDay(ctx context.Context, siteID string, day time.Time, version uint64, rows []database.PageDailyRow) (database.PageDailyCHWrite, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	live, err := c.LiveDay(ctx, siteID, day)
	if err != nil {
		return database.PageDailyCHWrite{}, err
	}
	current := make([]database.PageDailyRow, len(live))
	for i, r := range live {
		current[i] = r.PageDailyRow
	}
	upserts, tombstones := database.PageDailyCHDiff(current, rows)
	ins := make([]PageDailyInsert, 0, len(upserts)+len(tombstones))
	for _, r := range upserts {
		ins = append(ins, PageDailyInsert{Path: r.Path, Pageviews: r.Pageviews, Visitors: r.Visitors, Version: version})
	}
	for _, p := range tombstones {
		ins = append(ins, PageDailyInsert{Path: p, Version: version, Deleted: true})
	}
	if err := c.Insert(ctx, siteID, day, ins); err != nil {
		return database.PageDailyCHWrite{}, err
	}
	return database.PageDailyCHWrite{Upserted: len(upserts), Tombstoned: len(tombstones)}, nil
}

// DeleteSite removes every row of siteID — live rows, superseded versions and tombstones —
// with database.PageDailyCHDeleteSiteSQL (a synchronous mutation; see its doc comment for why not a
// tombstone or a lightweight delete) and returns how many rows were live before it. A site with no
// physical row at all is not mutated: an analytics reset of a site the writer never reached costs
// one count, not a table-wide mutation.
func (c *Client) DeleteSite(ctx context.Context, siteID string) (int64, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := c.ensureSchema(ctx); err != nil {
		return 0, err
	}
	var physical uint64
	if err := c.conn.QueryRow(ctx, `SELECT count() FROM pulse.page_daily WHERE site_id = {site_id:UUID}`,
		clickhouse.Named("site_id", siteID)).Scan(&physical); err != nil {
		return 0, fmt.Errorf("chwriter: page_daily site rows: %w", err)
	}
	if physical == 0 {
		return 0, nil
	}
	var live uint64
	if err := c.conn.QueryRow(ctx, database.PageDailyCHCountSiteSQL, clickhouse.Named("site_id", siteID)).Scan(&live); err != nil {
		return 0, fmt.Errorf("chwriter: page_daily site count: %w", err)
	}
	if err := c.conn.Exec(ctx, database.PageDailyCHDeleteSiteSQL, clickhouse.Named("site_id", siteID)); err != nil {
		return 0, fmt.Errorf("chwriter: page_daily site delete: %w", err)
	}
	return int64(live), nil
}

// Sites returns every site holding any physical row (database.PageDailyCHAnySiteSQL): the orphan
// sweep's input.
func (c *Client) Sites(ctx context.Context) ([]string, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := c.ensureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := c.conn.Query(ctx, database.PageDailyCHAnySiteSQL)
	if err != nil {
		return nil, fmt.Errorf("chwriter: page_daily sites: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("chwriter: page_daily sites: scan: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
