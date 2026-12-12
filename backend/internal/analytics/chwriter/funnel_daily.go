package chwriter

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── pulse.funnel_daily (PUL-17 Phase 2) ───────────────────────────────────────────────────────
//
// The funnels rollup write to funnel_daily's only store (database.FunnelDailyCHWriter, installed
// by cmd/server), the reset's deletion and the orphan sweep's primitives. The model is
// database/funnel_daily_ch.go's header: a ReplacingMergeTree(version, deleted) on (site_id,
// funnel_id, date, step_no), every writer of a day holding that day's rollup advisory lock.

// Client implements database.FunnelDailyCHWriter.
var _ database.FunnelDailyCHWriter = (*Client)(nil)

// FunnelDailyInsert is one row to insert: a step's numbers at a version, or (Deleted) a tombstone.
type FunnelDailyInsert struct {
	database.FunnelDailyCHStep
	Version uint64
	Deleted bool
}

// FunnelDailyLiveDay returns (siteID, day)'s live rows, every funnel (FunnelDailyCHCurrentDaySQL),
// and the highest version any physical row of the day carries (FunnelDailyCHMaxVersionSQL).
func (c *Client) FunnelDailyLiveDay(ctx context.Context, siteID string, day time.Time) ([]database.FunnelDailyCHStep, uint64, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := c.ensureFunnelDailySchema(ctx); err != nil {
		return nil, 0, err
	}
	date := civilDate(day).Format("2006-01-02")
	rows, err := c.conn.Query(ctx, database.FunnelDailyCHCurrentDaySQL,
		clickhouse.Named("site_id", siteID), clickhouse.Named("date", date))
	if err != nil {
		return nil, 0, fmt.Errorf("chwriter: funnel_daily day read: %w", err)
	}
	var out []database.FunnelDailyCHStep
	for rows.Next() {
		var (
			r      database.FunnelDailyCHStep
			stepNo int64
		)
		if err := rows.Scan(&r.FunnelID, &stepNo, &r.Reached, &r.FromPrev, &r.FromEntry); err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("chwriter: funnel_daily day read: scan: %w", err)
		}
		r.StepNo = int(stepNo)
		out = append(out, r)
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		return nil, 0, fmt.Errorf("chwriter: funnel_daily day read: %w", rerr)
	}
	var maxVersion uint64
	if err := c.conn.QueryRow(ctx, database.FunnelDailyCHMaxVersionSQL,
		clickhouse.Named("site_id", siteID), clickhouse.Named("date", date)).Scan(&maxVersion); err != nil {
		return nil, 0, fmt.Errorf("chwriter: funnel_daily day version: %w", err)
	}
	return out, maxVersion, nil
}

// FunnelDailyInsertRows writes rows for (siteID, day) as ONE batch (one part on the server). An
// empty slice is a no-op with no round trip.
func (c *Client) FunnelDailyInsertRows(ctx context.Context, siteID string, day time.Time, rows []FunnelDailyInsert) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if len(rows) == 0 {
		return nil
	}
	if err := c.ensureFunnelDailySchema(ctx); err != nil {
		return err
	}
	batch, err := c.conn.PrepareBatch(ctx, database.FunnelDailyCHInsertSQL)
	if err != nil {
		return fmt.Errorf("chwriter: funnel_daily insert: prepare: %w", err)
	}
	defer func() { _ = batch.Close() }()
	date := civilDate(day)
	for _, r := range rows {
		if r.StepNo < 1 || r.StepNo > 255 {
			return fmt.Errorf("chwriter: funnel_daily insert: step_no %d out of range", r.StepNo)
		}
		var reached uint64
		if r.Reached > 0 {
			reached = uint64(r.Reached)
		}
		prev, entry := orEmpty(r.FromPrev), orEmpty(r.FromEntry)
		var deleted uint8
		if r.Deleted {
			deleted, reached, prev, entry = 1, 0, []float64{}, []float64{}
		}
		if err := batch.Append(siteID, r.FunnelID, date, uint8(r.StepNo), reached, prev, entry, r.Version, deleted); err != nil {
			return fmt.Errorf("chwriter: funnel_daily insert: append: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("chwriter: funnel_daily insert: send: %w", err)
	}
	return nil
}

func orEmpty(v []float64) []float64 {
	if v == nil {
		return []float64{}
	}
	return v
}

// WriteFunnelDailyDay makes (siteID, day)'s live rows equal funnels for the funnels it names: it
// reads the day's live rows and highest version, and inserts database.FunnelDailyCHDiff's upserts
// and tombstones at database.FunnelDailyCHVersion(readStart, highest) — nothing when nothing
// changed. The caller (the funnels rollup writer) holds the day's advisory lock, so no other writer
// of this day runs between the read and the insert.
func (c *Client) WriteFunnelDailyDay(ctx context.Context, siteID string, day, readStart time.Time, funnels []database.FunnelDailyCHFunnelDay) (database.FunnelDailyCHWrite, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	live, maxVersion, err := c.FunnelDailyLiveDay(ctx, siteID, day)
	if err != nil {
		return database.FunnelDailyCHWrite{}, err
	}
	upserts, tombstones := database.FunnelDailyCHDiff(live, funnels)
	if len(upserts)+len(tombstones) == 0 {
		return database.FunnelDailyCHWrite{}, nil
	}
	version := database.FunnelDailyCHVersion(readStart, maxVersion)
	ins := make([]FunnelDailyInsert, 0, len(upserts)+len(tombstones))
	for _, r := range upserts {
		ins = append(ins, FunnelDailyInsert{FunnelDailyCHStep: r, Version: version})
	}
	for _, k := range tombstones {
		ins = append(ins, FunnelDailyInsert{FunnelDailyCHStep: database.FunnelDailyCHStep{FunnelID: k.FunnelID, StepNo: k.StepNo}, Version: version, Deleted: true})
	}
	if err := c.FunnelDailyInsertRows(ctx, siteID, day, ins); err != nil {
		return database.FunnelDailyCHWrite{}, err
	}
	return database.FunnelDailyCHWrite{Upserted: len(upserts), Tombstoned: len(tombstones)}, nil
}

// DeleteFunnelDailySite removes every row of siteID with database.FunnelDailyCHDeleteSiteSQL (a
// synchronous mutation) and returns how many were live before it. A site with no physical row is
// not mutated.
func (c *Client) DeleteFunnelDailySite(ctx context.Context, siteID string) (int64, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := c.ensureFunnelDailySchema(ctx); err != nil {
		return 0, err
	}
	var physical uint64
	if err := c.conn.QueryRow(ctx, database.FunnelDailyCHSitePhysicalCountSQL, clickhouse.Named("site_id", siteID)).Scan(&physical); err != nil {
		return 0, fmt.Errorf("chwriter: funnel_daily site rows: %w", err)
	}
	if physical == 0 {
		return 0, nil
	}
	var live uint64
	if err := c.conn.QueryRow(ctx, database.FunnelDailyCHCountSiteSQL, clickhouse.Named("site_id", siteID)).Scan(&live); err != nil {
		return 0, fmt.Errorf("chwriter: funnel_daily site count: %w", err)
	}
	if err := c.conn.Exec(ctx, database.FunnelDailyCHDeleteSiteSQL, clickhouse.Named("site_id", siteID)); err != nil {
		return 0, fmt.Errorf("chwriter: funnel_daily site delete: %w", err)
	}
	return int64(live), nil
}

// DeleteFunnelDailyFunnel removes every row of one funnel (database.FunnelDailyCHDeleteFunnelSQL).
func (c *Client) DeleteFunnelDailyFunnel(ctx context.Context, siteID, funnelID string) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := c.ensureFunnelDailySchema(ctx); err != nil {
		return err
	}
	if err := c.conn.Exec(ctx, database.FunnelDailyCHDeleteFunnelSQL,
		clickhouse.Named("site_id", siteID), clickhouse.Named("funnel_id", funnelID)); err != nil {
		return fmt.Errorf("chwriter: funnel_daily funnel delete: %w", err)
	}
	return nil
}

// FunnelDailyFunnels returns every (site, funnel) holding any physical row
// (database.FunnelDailyCHAnyFunnelSQL): the orphan sweep's input.
func (c *Client) FunnelDailyFunnels(ctx context.Context) ([]database.FunnelDailyCHRef, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := c.ensureFunnelDailySchema(ctx); err != nil {
		return nil, err
	}
	rows, err := c.conn.Query(ctx, database.FunnelDailyCHAnyFunnelSQL)
	if err != nil {
		return nil, fmt.Errorf("chwriter: funnel_daily funnels: %w", err)
	}
	defer rows.Close()
	var out []database.FunnelDailyCHRef
	for rows.Next() {
		var r database.FunnelDailyCHRef
		if err := rows.Scan(&r.SiteID, &r.FunnelID); err != nil {
			return nil, fmt.Errorf("chwriter: funnel_daily funnels: scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
