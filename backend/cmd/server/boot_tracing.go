package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/tracing"
)

// * INFRA-96: tracing's boot, its bounded stop and the captcha client's trace headers, out of main()
// * so they can be tested (boot_tracing_test.go). How main wires them — booted before anything
// * starts, refused on an error, the stop deferred at once so it runs last — is pinned by
// * TestMainBootsTracingFirstAndStopsItLast.

// tracerStopBudget bounds the tracer's final flush at shutdown. Against an unreachable collector
// each batch export waits out its own 30 s timeout, which would outlast the pod's grace period on
// its own (production, 27-10-2026: 45 s, of which the 20 s preStop sleep leaves 25 s after SIGTERM
// for the HTTP drain's 10 s, the event and engagement buffers' final flushes, and then this).
const tracerStopBudget = 3 * time.Second

// bootTracing installs tracing (tracing.Init) labelled with cfg.Env, which every span carries as
// deployment.environment.name: "production", "staging" (pulse-backend-staging's own ENV secret
// says so) or "development". An error means tracing is wanted and cannot work — no
// OTEL_EXPORTER_OTLP_ENDPOINT, or one that is not an http(s) URL with a host — and the server
// must refuse to start rather than run untraced: the old "localhost:4318" fallback parsed as
// scheme "localhost" and exported nowhere while Init reported success. OTEL_SDK_DISABLED=true is
// the explicit way to run without a collector (local development, tests).
//
// stop flushes and stops the tracer within tracerStopBudget. main defers it right after this
// call, as its first defer, so it runs LAST: after every final flush deferred later in main has
// recorded its spans.
func bootTracing(cfg *config.Config) (stop func(), err error) {
	shutdown, err := tracing.Init(context.Background(), "pulse-backend", cfg.Env)
	if err != nil {
		return nil, err
	}
	return func() { stopWithin(shutdown, tracerStopBudget) }, nil
}

// stopWithin runs shutdown under a deadline budget away, logging an incomplete stop.
func stopWithin(shutdown func(context.Context) error, budget time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		slog.Warn("tracer shutdown did not complete cleanly", "error", err)
	}
}
