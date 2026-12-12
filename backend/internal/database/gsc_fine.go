package database

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// The finer Search Console tables (migration 294; the Search page's rebuild, an internal note
// overhaul-plan.md, "The server design"). gsc_totals holds exact totals by day, country and device; gsc_rows holds the
// named keywords by day, page, country and device. Both carry the kind of result (web, image, video, news, discover).

// GSCTotalRow is one row of gsc_totals.
type GSCTotalRow struct {
	Date        time.Time
	Country     string
	Device      string
	Clicks      int
	Impressions int
	Position    float64
}

// GSCFineRow is one row of gsc_rows. Path is the page's path and query string (the page filter's value); Page, the full
// address, is part of the key.
type GSCFineRow struct {
	Date        time.Time
	Query       string
	Page        string
	Path        string
	Country     string
	Device      string
	Clicks      int
	Impressions int
	Position    float64
}

// gscFineBatch is how many rows one statement writes: a few thousand values a statement, far under Postgres's limits,
// and a full backfill of the biggest site (a few thousand rows a day) in some hundred statements.
const gscFineBatch = 1000

// UpsertGSCTotals writes a site's totals of one kind of result, in batches. Every write is an upsert, so a pass over
// days already stored rewrites them with what Google says now.
func (c *Client) UpsertGSCTotals(ctx context.Context, siteID, searchType string, rows []GSCTotalRow) error {
	for start := 0; start < len(rows); start += gscFineBatch {
		end := min(start+gscFineBatch, len(rows))
		batch := rows[start:end]
		dates := make([]string, len(batch))
		countries := make([]string, len(batch))
		devices := make([]string, len(batch))
		clicks := make([]int64, len(batch))
		impressions := make([]int64, len(batch))
		positions := make([]float64, len(batch))
		for i, r := range batch {
			dates[i] = r.Date.Format("2006-01-02")
			countries[i], devices[i] = r.Country, r.Device
			clicks[i], impressions[i], positions[i] = int64(r.Clicks), int64(r.Impressions), r.Position
		}
		qctx, cancel := withTimeout(ctx, MediumQueryTimeout)
		_, err := c.getDB().ExecContext(qctx, `
			INSERT INTO gsc_totals (site_id, search_type, date, country, device, clicks, impressions, position)
			SELECT $1, $2, t.d, t.c, t.v, t.cl, t.im, t.po
			  FROM unnest($3::date[], $4::text[], $5::text[], $6::int[], $7::int[], $8::double precision[])
			       AS t(d, c, v, cl, im, po)
			ON CONFLICT (site_id, search_type, date, country, device)
			DO UPDATE SET clicks = EXCLUDED.clicks, impressions = EXCLUDED.impressions, position = EXCLUDED.position`,
			siteID, searchType, pq.Array(dates), pq.Array(countries), pq.Array(devices),
			pq.Array(clicks), pq.Array(impressions), pq.Array(positions),
		)
		cancel()
		if err != nil {
			return fmt.Errorf("upsert gsc totals (%s, rows %d to %d): %w", searchType, start, end, err)
		}
	}
	return nil
}

// UpsertGSCRows writes a site's named rows of one kind of result, in batches, as UpsertGSCTotals does.
func (c *Client) UpsertGSCRows(ctx context.Context, siteID, searchType string, rows []GSCFineRow) error {
	for start := 0; start < len(rows); start += gscFineBatch {
		end := min(start+gscFineBatch, len(rows))
		batch := rows[start:end]
		dates := make([]string, len(batch))
		queries := make([]string, len(batch))
		pages := make([]string, len(batch))
		paths := make([]string, len(batch))
		countries := make([]string, len(batch))
		devices := make([]string, len(batch))
		clicks := make([]int64, len(batch))
		impressions := make([]int64, len(batch))
		positions := make([]float64, len(batch))
		for i, r := range batch {
			dates[i] = r.Date.Format("2006-01-02")
			queries[i], pages[i], paths[i] = r.Query, r.Page, r.Path
			countries[i], devices[i] = r.Country, r.Device
			clicks[i], impressions[i], positions[i] = int64(r.Clicks), int64(r.Impressions), r.Position
		}
		qctx, cancel := withTimeout(ctx, MediumQueryTimeout)
		_, err := c.getDB().ExecContext(qctx, `
			INSERT INTO gsc_rows (site_id, search_type, date, query, page, path, country, device, clicks, impressions, position)
			SELECT $1, $2, t.d, t.q, t.pg, t.pa, t.c, t.v, t.cl, t.im, t.po
			  FROM unnest($3::date[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::int[], $10::int[],
			              $11::double precision[]) AS t(d, q, pg, pa, c, v, cl, im, po)
			ON CONFLICT (site_id, search_type, date, query, page, country, device)
			DO UPDATE SET path = EXCLUDED.path, clicks = EXCLUDED.clicks, impressions = EXCLUDED.impressions,
			              position = EXCLUDED.position`,
			siteID, searchType, pq.Array(dates), pq.Array(queries), pq.Array(pages), pq.Array(paths),
			pq.Array(countries), pq.Array(devices), pq.Array(clicks), pq.Array(impressions), pq.Array(positions),
		)
		cancel()
		if err != nil {
			return fmt.Errorf("upsert gsc rows (%s, rows %d to %d): %w", searchType, start, end, err)
		}
	}
	return nil
}

// ListGSCTotalsDates lists the days gsc_totals holds for a site and a kind of result over [from, to], oldest first
// (the demo site's generator writes the days it does not hold yet). A day of the finer tables is complete once its
// totals are there: the rows are written first.
func (c *Client) ListGSCTotalsDates(ctx context.Context, siteID, searchType string, from, to time.Time) ([]string, error) {
	if _, err := uuid.Parse(siteID); err != nil {
		return nil, fmt.Errorf("list gsc totals dates: site id %q is not a uuid", siteID)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT DISTINCT date::text FROM gsc_totals
		 WHERE site_id = $1 AND search_type = $2 AND date >= $3::date AND date <= $4::date
		 ORDER BY 1`,
		siteID, searchType, from.Format("2006-01-02"), to.Format("2006-01-02"))
	if err != nil {
		return nil, fmt.Errorf("list gsc totals dates: %w", err)
	}
	defer rows.Close()
	var dates []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, fmt.Errorf("list gsc totals dates: %w", err)
		}
		dates = append(dates, d)
	}
	return dates, rows.Err()
}

// SetGSCFineFilled records how far back the finer tables are complete after a pass: the oldest day from which every
// row is saved (moved back only, never forward: a pass that filled only the recent days leaves an older day as it is),
// and whether that day reaches the start of the plan's window (complete; a longer window after an upgrade makes it
// false again, and the connection due at every pass until the tables reach it). Only while the full-sync request is
// the one the pass read, as SetGSCDailyBackfilled: a reset that lands mid-pass empties the tables and clears the day,
// and must not be written over. Says whether it wrote.
func (c *Client) SetGSCFineFilled(ctx context.Context, siteID string, from time.Time, complete bool, servedFullSyncAt *time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	res, err := c.getDB().ExecContext(ctx, `
		UPDATE gsc_connections
		   SET gsc_fine_filled_from = LEAST(COALESCE(gsc_fine_filled_from, $2::date), $2::date),
		       gsc_fine_complete = $3
		 WHERE site_id = $1
		   AND full_sync_requested_at IS NOT DISTINCT FROM $4`,
		siteID, from.Format("2006-01-02"), complete, servedFullSyncAt,
	)
	if err != nil {
		return false, fmt.Errorf("set gsc fine filled: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("set gsc fine filled: rows affected: %w", err)
	}
	return n > 0, nil
}
