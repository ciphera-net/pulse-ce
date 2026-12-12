package botfiltersettle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/botfilter"
)

// ConsoleSite is one site as the operator page lists it.
type ConsoleSite struct {
	ID         string `json:"site_id"`
	Domain     string `json:"domain"`
	OrgID      string `json:"organization_id,omitempty"`
	FilterBots bool   `json:"filter_bots"`
	Demo       bool   `json:"demo"`
}

// ConsoleDB is the Postgres half of the operator page: the sites, what the request rules filtered at
// ingest (counted, never stored), and the releases. It takes the pool's accessor (db.GetDB), never a
// pool: the pool is replaced at every credential rotation.
type ConsoleDB struct{ db func() *sql.DB }

// NewConsoleDB returns the Postgres half on db.
func NewConsoleDB(db func() *sql.DB) *ConsoleDB { return &ConsoleDB{db: db} }

const consoleDBTimeout = 20 * time.Second

// Sites lists every site that is not deleted, by domain.
func (c *ConsoleDB) Sites(ctx context.Context) ([]ConsoleSite, error) {
	ctx, cancel := context.WithTimeout(ctx, consoleDBTimeout)
	defer cancel()
	rows, err := c.db().QueryContext(ctx, `
		SELECT id::text, domain, COALESCE(organization_id::text, ''), filter_bots, is_demo
		FROM sites WHERE deleted_at IS NULL ORDER BY domain`)
	if err != nil {
		return nil, fmt.Errorf("botfiltersettle: console sites: %w", err)
	}
	defer rows.Close()
	out := []ConsoleSite{}
	for rows.Next() {
		var s ConsoleSite
		if err := rows.Scan(&s.ID, &s.Domain, &s.OrgID, &s.FilterBots, &s.Demo); err != nil {
			return nil, fmt.Errorf("botfiltersettle: scan console site: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Site reads one site that is not deleted; nil when there is none.
func (c *ConsoleDB) Site(ctx context.Context, id string) (*ConsoleSite, error) {
	ctx, cancel := context.WithTimeout(ctx, consoleDBTimeout)
	defer cancel()
	var s ConsoleSite
	err := c.db().QueryRowContext(ctx, `
		SELECT id::text, domain, COALESCE(organization_id::text, ''), filter_bots, is_demo
		FROM sites WHERE id = $1 AND deleted_at IS NULL`, id).Scan(&s.ID, &s.Domain, &s.OrgID, &s.FilterBots, &s.Demo)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("botfiltersettle: console site: %w", err)
	}
	return &s, nil
}

// IngestFiltered counts the page views the request rules refused at ingest, per site and rule, over the
// counter's hourly UTC buckets in [from, to) (site_ingest_drops, reasons bot_<rule>: page views only, see
// internal/api/events.go). They are page views, not visits: a refused visit is never stored, so it cannot be
// grouped into one.
func (c *ConsoleDB) IngestFiltered(ctx context.Context, from, to time.Time) (map[string]map[botfilter.Rule]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, consoleDBTimeout)
	defer cancel()
	rows, err := c.db().QueryContext(ctx, `
		SELECT site_id::text, reason, SUM(drops)::bigint
		FROM site_ingest_drops
		WHERE reason LIKE 'bot\_%' AND bucket_hour >= $1 AND bucket_hour < $2
		GROUP BY 1, 2`, from.UTC(), to.UTC())
	if err != nil {
		return nil, fmt.Errorf("botfiltersettle: ingest filtered: %w", err)
	}
	defer rows.Close()
	out := map[string]map[botfilter.Rule]int64{}
	for rows.Next() {
		var site, reason string
		var n int64
		if err := rows.Scan(&site, &reason, &n); err != nil {
			return nil, fmt.Errorf("botfiltersettle: scan ingest filtered: %w", err)
		}
		rule := botfilter.Rule(strings.TrimPrefix(reason, "bot_"))
		if !rule.Valid() {
			continue // a reason this binary does not know: a newer deploy's rule
		}
		if out[site] == nil {
			out[site] = map[botfilter.Rule]int64{}
		}
		out[site][rule] += n
	}
	return out, rows.Err()
}

// RecordRelease remembers that operatorID gave the session back, so the loop never holds it again
// (botfilter_releases). It reports false when the session was already released: the first release
// stands, with its operator and reason.
func (c *ConsoleDB) RecordRelease(ctx context.Context, siteID, sessionID, operatorID, reason string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, consoleDBTimeout)
	defer cancel()
	res, err := c.db().ExecContext(ctx, `
		INSERT INTO botfilter_releases (site_id, session_id, operator_id, reason)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (site_id, session_id) DO NOTHING`, siteID, sessionID, operatorID, reason)
	if err != nil {
		return false, fmt.Errorf("botfiltersettle: record release: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("botfiltersettle: record release: %w", err)
	}
	return n == 1, nil
}
