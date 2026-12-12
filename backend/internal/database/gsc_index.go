package database

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// Google's index, page by page (migration 295; the Search page's rebuild, an internal note
// overhaul-plan.md, "The server design"): the sync inspects the site's most visited pages once a day and keeps a row
// per page and day in gsc_index_checks.

// TopPathsCHArm reads a site's most viewed paths over [from, to] from ClickHouse's pulse.page_daily, most pageviews
// first (the page-decay watcher's candidates statement, PageDailyCHDecayCandidatesSQL). Installed at boot
// (SetTopPathsCHArm).
type TopPathsCHArm func(ctx context.Context, siteID string, from, to time.Time, limit int) ([]string, error)

var (
	topPathsCHArmMu sync.RWMutex
	topPathsCHArm   TopPathsCHArm
)

// SetTopPathsCHArm installs the index check's ClickHouse arm (cmd/server at boot). nil uninstalls.
func SetTopPathsCHArm(a TopPathsCHArm) {
	topPathsCHArmMu.Lock()
	topPathsCHArm = a
	topPathsCHArmMu.Unlock()
}

// ErrTopPathsUnconfigured: no ClickHouse arm is installed, so the site's pages cannot be read (pulse.page_daily is a
// ClickHouse table only).
var ErrTopPathsUnconfigured = errors.New("top paths: no ClickHouse arm installed")

// TopPathsByPageviews is a site's most viewed paths over [from, to], most pageviews first.
func (c *Client) TopPathsByPageviews(ctx context.Context, siteID string, from, to time.Time, limit int) ([]string, error) {
	topPathsCHArmMu.RLock()
	arm := topPathsCHArm
	topPathsCHArmMu.RUnlock()
	if arm == nil {
		return nil, ErrTopPathsUnconfigured
	}
	return arm(ctx, siteID, from, to, limit)
}

// GSCIndexCheck is one page's check on one day.
type GSCIndexCheck struct {
	Path            string
	URL             string
	Rank            int
	State           string
	Coverage        string
	Verdict         string
	LastCrawl       *time.Time
	GoogleCanonical string
	Error           string
}

// UpsertGSCIndexChecks writes a day's checks of a site. A second check of the same day rewrites the first.
func (c *Client) UpsertGSCIndexChecks(ctx context.Context, siteID string, day time.Time, checks []GSCIndexCheck) error {
	if len(checks) == 0 {
		return nil
	}
	paths := make([]string, len(checks))
	urls := make([]string, len(checks))
	ranks := make([]int64, len(checks))
	states := make([]string, len(checks))
	coverages := make([]string, len(checks))
	verdicts := make([]string, len(checks))
	crawls := make([]*string, len(checks))
	canonicals := make([]string, len(checks))
	errs := make([]string, len(checks))
	for i, ch := range checks {
		paths[i], urls[i], states[i], ranks[i] = ch.Path, ch.URL, ch.State, int64(ch.Rank)
		coverages[i], verdicts[i], canonicals[i], errs[i] = ch.Coverage, ch.Verdict, ch.GoogleCanonical, ch.Error
		if ch.LastCrawl != nil {
			s := ch.LastCrawl.UTC().Format(time.RFC3339)
			crawls[i] = &s
		}
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO gsc_index_checks (site_id, path, day, url, rank, state, coverage, verdict, last_crawl, google_canonical, error, checked_at)
		SELECT $1, t.pa, $2::date, t.u, t.rk, t.st, t.co, t.ve, t.lc, t.gc, t.er, NOW()
		  FROM unnest($3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::timestamptz[], $9::text[], $10::text[],
		              $11::smallint[]) AS t(pa, u, st, co, ve, lc, gc, er, rk)
		ON CONFLICT (site_id, path, day) DO UPDATE SET
			url = EXCLUDED.url, rank = EXCLUDED.rank, state = EXCLUDED.state, coverage = EXCLUDED.coverage, verdict = EXCLUDED.verdict,
			last_crawl = EXCLUDED.last_crawl, google_canonical = EXCLUDED.google_canonical, error = EXCLUDED.error,
			checked_at = EXCLUDED.checked_at`,
		siteID, day.Format("2006-01-02"), pq.Array(paths), pq.Array(urls), pq.Array(states), pq.Array(coverages),
		pq.Array(verdicts), pq.Array(crawls), pq.Array(canonicals), pq.Array(errs), pq.Array(ranks),
	)
	if err != nil {
		return fmt.Errorf("upsert gsc index checks: %w", err)
	}
	return nil
}

// SetGSCIndexCheckedOn records the UTC day of a connection's completed check, so the day runs once.
func (c *Client) SetGSCIndexCheckedOn(ctx context.Context, siteID string, day time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `UPDATE gsc_connections SET gsc_index_checked_on = $2::date WHERE site_id = $1`,
		siteID, day.Format("2006-01-02")); err != nil {
		return fmt.Errorf("set gsc index checked on: %w", err)
	}
	return nil
}

// ListGSCIndexCheckDays lists the days a site's checks were kept over [from, to], oldest first (the demo site's
// generator writes the days it does not hold yet).
func (c *Client) ListGSCIndexCheckDays(ctx context.Context, siteID string, from, to time.Time) ([]string, error) {
	if _, err := uuid.Parse(siteID); err != nil {
		return nil, fmt.Errorf("list gsc index check days: site id %q is not a uuid", siteID)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT DISTINCT day::text FROM gsc_index_checks
		 WHERE site_id = $1 AND day >= $2::date AND day <= $3::date
		 ORDER BY 1`,
		siteID, from.Format("2006-01-02"), to.Format("2006-01-02"))
	if err != nil {
		return nil, fmt.Errorf("list gsc index check days: %w", err)
	}
	defer rows.Close()
	var days []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, fmt.Errorf("list gsc index check days: %w", err)
		}
		days = append(days, d)
	}
	return days, rows.Err()
}

// DeleteGSCIndexChecksBefore keeps a site's checks from day on (the page shows 30 days; the sync keeps 120).
func (c *Client) DeleteGSCIndexChecksBefore(ctx context.Context, siteID string, day time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `DELETE FROM gsc_index_checks WHERE site_id = $1 AND day < $2::date`,
		siteID, day.Format("2006-01-02")); err != nil {
		return fmt.Errorf("delete gsc index checks before: %w", err)
	}
	return nil
}

// GSCPageURLsForPaths maps each path to the address Google shows it under in web search over [from, to]: of the
// addresses with that path (a site can answer on more than one host), the one Google showed most. A path Google did
// not show in the window has no entry.
func (c *Client) GSCPageURLsForPaths(ctx context.Context, siteID string, paths []string, from, to time.Time) (map[string]string, error) {
	out := map[string]string{}
	if len(paths) == 0 {
		return out, nil
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT DISTINCT ON (path) path, page
		  FROM (SELECT path, page, sum(impressions) AS shown
		          FROM gsc_rows
		         WHERE site_id = $1 AND search_type = 'web' AND date >= $3::date AND date <= $4::date
		           AND path = ANY($2::text[])
		         GROUP BY path, page) p
		 ORDER BY path, shown DESC, page`,
		siteID, pq.Array(paths), from.Format("2006-01-02"), to.Format("2006-01-02"),
	)
	if err != nil {
		return nil, fmt.Errorf("gsc page urls for paths: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var path, page string
		if err := rows.Scan(&path, &page); err != nil {
			return nil, fmt.Errorf("gsc page urls for paths: scan: %w", err)
		}
		out[path] = page
	}
	return out, rows.Err()
}
