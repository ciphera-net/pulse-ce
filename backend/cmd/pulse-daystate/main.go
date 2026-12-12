// Command pulse-daystate is the per-day dashboard-state builder (PULSE-260 ↔
// pulse-backend#966). It decides which (site, site-local day)s are stale, rebuilds them
// via internal/analytics/daystate.Builder, keeps a recently-viewed site's open day fresh
// (DAYSTATE_OPEN_DAY=on), and runs retention (design doc §4.5). It never serves a
// dashboard request itself — that stays internal/api/dashboard_engine*.go's job, reading
// what this binary writes.
//
//	DATABASE_URL=... CLICKHOUSE_URL=... ./pulse-daystate
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))

	cfg, err := daystatebuilder.Load()
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}
	// Phase 4 §4A.15: pulse-cdc is retired, and the ingest writer's watermark is the only one that moves.
	// Without INGEST_TARGET=clickhouse there is nothing to build at (daystatebuilder.Loop.watermark
	// refuses), so the builder refuses to start rather than leave every day stale.
	if !cfg.IngestCut {
		slog.Error("FATAL: pulse-daystate needs INGEST_TARGET=clickhouse: pulse-cdc is retired, so the ingest writer's watermark is the only one that moves")
		os.Exit(1)
	}
	// Phase 4 step 4: where the builder's readers take the engagement measures from
	// (CH_ENGAGEMENT_READ, internal/analytics/chevents). Join needs SELECT on pulse.event_engagement
	// for this binary's ClickHouse user. Set once, before anything reads.
	readMode, err := chevents.LoadFromEnv()
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}
	// Phase 4 step 7 (the cut): after it a new row's engagement columns are NULL, so the builder
	// must read the measures from pulse.event_engagement. An explicit CH_ENGAGEMENT_READ=columns is a
	// contradiction and refuses to start; unset is join.
	if cfg.IngestCut && readMode != chevents.Join {
		if strings.TrimSpace(os.Getenv(chevents.EnvVar)) != "" {
			slog.Error("FATAL: INGEST_TARGET=clickhouse with CH_ENGAGEMENT_READ=columns: rows written after the cut carry their measures in pulse.event_engagement only")
			os.Exit(1)
		}
		readMode = chevents.Join
		chevents.SetCurrent(readMode)
	}
	slog.Info("ClickHouse engagement read mode", "mode", readMode.String(), "ingest_cut", cfg.IngestCut)
	// Set once, never again — a static reflection of a flag fixed for this process's whole
	// lifetime. See OpenDayEnabled's own doc comment (metrics.go) for why
	// PulseDaystateOpenDayStaleWhileEnabled needs this as a real series.
	if cfg.OpenDayEnabled {
		daystatebuilder.OpenDayEnabled.Set(1)
	} else {
		daystatebuilder.OpenDayEnabled.Set(0)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pgCfg, err := config.LoadDatabase()
	if err != nil {
		slog.Error("failed to load database config", "error", err)
		os.Exit(1)
	}
	// This binary's own DATABASE_URL takes precedence over whatever config.LoadDatabase
	// read from the shared DATABASE_URL env var — they are the SAME var in production,
	// but a test or a local run may set only one.
	if cfg.DatabaseURL != "" {
		pgCfg.DatabaseURL = cfg.DatabaseURL
	}
	// Phase 4 §4A.15: after the cut a conviction marks no row (the hold is the conviction), so
	// CERBERUS_HOLDS_VISIBILITY=off — the per-row mark alone — would build every day with the sessions
	// convicted since the cut counted. pulse-backend refuses it with the cut too (ingestCutProblems).
	if cfg.IngestCut && pgCfg.CerberusHoldsVisibilityOff {
		slog.Error("FATAL: INGEST_TARGET=clickhouse with CERBERUS_HOLDS_VISIBILITY=off: after the cut the hold is the only conviction record")
		os.Exit(1)
	}
	pg, err := database.NewClient(pgCfg)
	if err != nil {
		slog.Error("failed to connect to postgres", "error", err)
		os.Exit(1)
	}
	defer pg.GetDB().Close()

	ch, err := daystatebuilder.Connect(ctx, cfg)
	if err != nil {
		slog.Error("failed to connect to clickhouse", "error", err)
		os.Exit(1)
	}
	defer ch.Close()

	if err := daystate.ApplySchema(ctx, ch); err != nil {
		slog.Error("failed to apply daystate schema", "error", err)
		os.Exit(1)
	}

	ready := daystatebuilder.NewReadinessState()
	go serveHealth(cfg, ready)

	loop := &daystatebuilder.Loop{
		Cfg:     cfg,
		CH:      ch,
		PG:      pg.GetDB(),
		Builder: daystate.NewBuilder(ch),
		Ready:   ready,
	}
	if err := loop.Run(ctx); err != nil {
		slog.Error("daystate builder loop exited", "error", err)
		os.Exit(1)
	}
	slog.Info("daystate: shut down cleanly")
}

func serveHealth(cfg *daystatebuilder.Config, ready *daystatebuilder.ReadinessState) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		// 3x the tick interval: one missed tick is noise (a slow build), three in a row
		// is a stuck or crashed loop — the same "age, not a single sample" discipline
		// cmd/pulse-cdc's own /readyz applies to replication lag.
		ok, age := ready.Ready(3 * cfg.TickInterval)
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, "not ready (last tick %s ago)\n", age)
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "ready (last tick %s ago)\n", age)
	})
	mux.Handle("/metrics", promhttp.Handler())

	slog.Info("daystate: health server listening", "addr", cfg.HealthAddr)
	srv := &http.Server{Addr: cfg.HealthAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("daystate: health server stopped", "error", err)
	}
}
