package daystatebuilder

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// Connect opens the native-protocol pool the builder reads pulse.events and writes ds_* through. Its login needs
// SELECT on pulse.events, INSERT/SELECT on pulse.ds_* and CREATE TEMPORARY TABLE (SHARED CONTRACTS; Cloud's is
// pulse_daystate). use_query_condition_cache=0 for the reason internal/cdc/clickhouse.go sets it on its own
// connection: a builder's per-(site, day) WHERE conditions never repeat, so the cache can only miss on lookup and
// burn memory on write.
func Connect(ctx context.Context, cfg *Config) (*sql.DB, error) {
	db := clickhouse.OpenDB(&clickhouse.Options{
		Addr: strings.Split(cfg.ClickHouseAddr, ","),
		Auth: clickhouse.Auth{
			Database: cfg.ClickHouseDatabase,
			Username: cfg.ClickHouseUser,
			Password: cfg.ClickHousePassword,
		},
		Settings: clickhouse.Settings{
			"use_query_condition_cache": 0,
		},
	})
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping clickhouse: %w", err)
	}
	return db, nil
}

// Start runs the builder inside another process: the Community Edition's server (cmd/server/community.go), where
// Cloud runs cmd/pulse-daystate as a Deployment of its own. It applies the per-day schema, then runs the loop until
// ctx ends. The loop takes the same Postgres lock as the binary's, so several servers never build one site-day
// twice. A loop that stops with an error calls stopped: the caller ends the process, since a server whose builder
// died would go on answering long ranges from state that no longer moves. pg is the server's pool getter (its
// GetDB method value), read at each use: the server swaps its pool when its credentials rotate.
func Start(ctx context.Context, cfg *Config, pg func() *sql.DB, stopped func(error)) error {
	if !cfg.IngestCut {
		return fmt.Errorf("the day-state builder needs INGEST_TARGET=clickhouse")
	}
	if cfg.OpenDayEnabled {
		OpenDayEnabled.Set(1)
	} else {
		OpenDayEnabled.Set(0)
	}
	ch, err := Connect(ctx, cfg)
	if err != nil {
		return err
	}
	if err := daystate.ApplySchema(ctx, ch); err != nil {
		ch.Close()
		return fmt.Errorf("apply the day-state schema: %w", err)
	}
	loop := &Loop{
		Cfg:     cfg,
		CH:      ch,
		PGFunc:  pg,
		Builder: daystate.NewBuilder(ch),
		Ready:   NewReadinessState(),
	}
	go func() {
		defer ch.Close()
		if err := loop.Run(ctx); err != nil && ctx.Err() == nil {
			stopped(err)
		}
	}()
	return nil
}
