package database

import (
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── After the ingest cut, Postgres `events` is never an answer (Phase 4 cut gates 8 and 9) ───────
//
// Design: an internal note §4A.14, "Gates 8–10 closed". Under
// INGEST_TARGET=clickhouse Postgres `events` receives nothing: a read that still answers from it is
// served from a table frozen at the cut, and nothing in the response says so. Before the cut such a
// read was the ONLY implementation of a request shape ClickHouse could not answer yet (a range over
// DASHBOARD_CH_MAX_RANGE per-day state could not serve, a filtered range over the raw build's budget,
// a shape no arm covers), so the router ran it, counted. After the cut that same read is a silent
// stale answer, so it becomes a classified refusal instead: counted on the fallback metric with a
// `refused_` reason, logged, and returned to the caller as ErrPostgresEventsRetired.
//
// cmd/server sets this once at boot, from INGEST_TARGET. Unset (every test that does not set it, and
// every deployment before the cut) leaves every read exactly as it was.

var postgresEventsRetired atomic.Bool

// SetPostgresEventsRetired records that Postgres `events` is no longer the system of record
// (INGEST_TARGET=clickhouse). cmd/server calls it once at boot; tests set and reset it.
func SetPostgresEventsRetired(on bool) { postgresEventsRetired.Store(on) }

// PostgresEventsRetired reports whether the ingest cut is on: Postgres `events` holds nothing written
// after it, so no analytics read may answer from it.
func PostgresEventsRetired() bool { return postgresEventsRetired.Load() }

// ErrPostgresEventsRetired is a read refused because its only remaining implementation reads
// Postgres `events`, which stopped receiving rows at the ingest cut. Not temporary: the request shape
// has no ClickHouse answer, so a retry gets the same refusal (the API answers 422).
var ErrPostgresEventsRetired = errors.New("postgres events is retired (INGEST_TARGET=clickhouse): this read has no ClickHouse answer")

// ErrRangePreparing marks a read refused only because the site's per-day state does not cover the asked range YET:
// every day it could not serve is one the day-state builder builds on its own (a new site, days it has not reached),
// so the same request succeeds once it has (internal/api daystateRangePreparing decides it, from the read's per-day
// verdicts and the builder's schedule). Nothing is wrong with such a request, so the API answers 503 with a retry hint
// instead of the 422 a shape with no ClickHouse answer gets. A PostgresReadRefusedError carries it as Preparing.
var ErrRangePreparing = errors.New("per-day state does not cover this range yet: the day-state builder is preparing it")

// PostgresReadRefusedError names which read was refused and why. It unwraps to
// ErrPostgresEventsRetired.
type PostgresReadRefusedError struct {
	// Surface is the CH_READ_<SURFACE> name, or a fixed name for a read with no surface
	// (dashboard_per_card, a reader of gate 9).
	Surface string
	// Reason is the reason the read would have been served by Postgres before the cut
	// (ineligible_shape, daystate_ineligible, filtered_over_budget, ineligible, surface_off, …).
	Reason string
	// Preparing: the refusal's only cause is per-day state the builder has still to build (the cause carried
	// ErrRangePreparing). errors.Is(err, ErrRangePreparing) then holds as well as ErrPostgresEventsRetired.
	Preparing bool
}

func (e *PostgresReadRefusedError) Error() string {
	if e.Preparing {
		return fmt.Sprintf("%s: refused (%s, %v): %v", e.Surface, e.Reason, ErrRangePreparing, ErrPostgresEventsRetired)
	}
	return fmt.Sprintf("%s: refused (%s): %v", e.Surface, e.Reason, ErrPostgresEventsRetired)
}

func (e *PostgresReadRefusedError) Unwrap() error { return ErrPostgresEventsRetired }

// Is matches ErrRangePreparing on a Preparing refusal (Unwrap answers ErrPostgresEventsRetired for every refusal).
func (e *PostgresReadRefusedError) Is(target error) bool {
	return e.Preparing && target == ErrRangePreparing
}

// The fixed surface names of the Postgres-only Cerberus monitoring statements refused after the cut
// (their ClickHouse readers live in internal/api; these are the whole-statement fallbacks).
const (
	OutputWatchPostgresRead = "cerberus_output_watch_postgres"
	EscapeAuditPostgresRead = "cerberus_escape_audit_postgres"
	// UntaggedRead is a routed read whose ctx carried neither a surface nor an ineligible mark
	// (routeRead): refused after the cut like any other Postgres leaf.
	UntaggedRead = "untagged"
)

// RefusedReason is the fallback metric's reason label for a read refused after the cut.
func RefusedReason(reason string) string { return "refused_" + reason }

// RefusePostgresRead refuses a routed analytics read after the cut: counted on
// pulse_analytics_read_fallback_total{surface, reason="refused_<reason>"} (the metric that counts the
// same read served by Postgres before the cut), logged at WARN, and returned as the caller's error.
func RefusePostgresRead(surface, reason string) error {
	return RefusePostgresReadWithCause(surface, reason, nil)
}

// RefusePostgresReadWithCause is RefusePostgresRead for a read whose ClickHouse arm failed with cause: the refusal is
// Preparing when cause carries ErrRangePreparing (per-day state the builder has still to build), counted and labelled
// like any other refusal of its reason.
func RefusePostgresReadWithCause(surface, reason string, cause error) error {
	preparing := errors.Is(cause, ErrRangePreparing)
	metrics.AnalyticsReadFallbackTotal.WithLabelValues(surface, RefusedReason(reason)).Inc()
	slog.Warn("analytics read refused: its only implementation reads postgres events, retired at the ingest cut",
		"surface", surface, "reason", reason, "preparing", preparing)
	return &PostgresReadRefusedError{Surface: surface, Reason: reason, Preparing: preparing}
}

// ErrHoldsDerivationAfterCut refuses deriving holds from the marks on Postgres `events` after the
// ingest cut (cut gate 9): after it the hold IS the conviction (conviction_cut.go), a session
// convicted after the cut has no marked row, and a derivation would delete every one of its holds.
var ErrHoldsDerivationAfterCut = errors.New("holds are the conviction after the ingest cut (INGEST_TARGET=clickhouse): deriving them from the marks on Postgres events would delete every hold written since; refused")

// refuseHoldsDerivationAfterCut guards the exported holds-backfill entry points
// (ListMarkedSessions, PreviewSessionHolds, SyncSessionHolds; cmd/cerberus-holds-sync), which read
// and rebuild holds from Postgres `events`.
func refuseHoldsDerivationAfterCut(op string) error {
	if PostgresEventsRetired() {
		return fmt.Errorf("%s: %w", op, ErrHoldsDerivationAfterCut)
	}
	return nil
}
