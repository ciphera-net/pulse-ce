package botfiltersettle

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/lib/pq"
)

// Config is the writer identity's connection (CLICKHOUSE_ADDR, CLICKHOUSE_DATABASE,
// CLICKHOUSE_WRITER_USERNAME, CLICKHOUSE_WRITER_PASSWORD).
type Config struct {
	Addr                         []string
	Database, Username, Password string
}

// OpenClickHouse opens the loop's own small pool, so nothing ties it to another worker's connection.
func OpenClickHouse(cfg Config) (chdriver.Conn, error) {
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr:         cfg.Addr,
		Auth:         clickhouse.Auth{Database: cfg.Database, Username: cfg.Username, Password: cfg.Password},
		DialTimeout:  5 * time.Second,
		MaxOpenConns: 2,
		MaxIdleConns: 1,
		// * Every pass binds a different window: the query condition cache can only miss and grow.
		Settings: clickhouse.Settings{"use_query_condition_cache": 0},
	})
	if err != nil {
		return nil, fmt.Errorf("botfiltersettle: open clickhouse: %w", err)
	}
	return conn, nil
}

// SitesToSkip returns the Skip function for New: the demo site (synthetic visits), every site whose
// owner switched bot filtering off, and deleted sites. It takes the pool's accessor, never a pool:
// the pool is replaced at every credential rotation.
func SitesToSkip(db func() *sql.DB) func(context.Context) (map[string]bool, error) {
	return func(ctx context.Context) (map[string]bool, error) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		rows, err := db().QueryContext(ctx, `SELECT id::text FROM sites WHERE is_demo OR NOT filter_bots OR deleted_at IS NOT NULL`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			out[id] = true
		}
		return out, rows.Err()
	}
}

// Released returns the sessions an operator released from the bot filter (botfilter_releases,
// migration 277) on the given sites, keyed "site|session". The loop never holds them again.
func Released(db func() *sql.DB) func(context.Context, []string) (map[string]bool, error) {
	return func(ctx context.Context, sites []string) (map[string]bool, error) {
		out := map[string]bool{}
		if len(sites) == 0 {
			return out, nil
		}
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		rows, err := db().QueryContext(ctx, `SELECT site_id::text, session_id FROM botfilter_releases WHERE site_id = ANY($1::uuid[])`, pq.Array(sites))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var site, session string
			if err := rows.Scan(&site, &session); err != nil {
				return nil, err
			}
			out[site+"|"+session] = true
		}
		return out, rows.Err()
	}
}

// CitiesKept returns the Cities function for a Settler: which of the given sites keep cities (collect_geo_data
// "full"; "country" and "none" keep none), so a visit with no city counts as one only where a city could have been
// stored.
func CitiesKept(db func() *sql.DB) func(context.Context, []string) (map[string]bool, error) {
	return func(ctx context.Context, sites []string) (map[string]bool, error) {
		out := map[string]bool{}
		if len(sites) == 0 {
			return out, nil
		}
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		rows, err := db().QueryContext(ctx, `SELECT id::text FROM sites WHERE id = ANY($1::uuid[]) AND collect_geo_data = 'full'`, pq.Array(sites))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			out[id] = true
		}
		return out, rows.Err()
	}
}
