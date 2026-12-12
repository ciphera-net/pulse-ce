package main

import (
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventstore"
)

// declareIngestCut records, before anything else in the process runs, that the ingest cut is on
// (INGEST_TARGET=clickhouse, Phase 4 design §4A.14): Postgres `events` is no longer the system of
// record.
//
//   - database.SetPostgresEventsRetired: no analytics read answers from Postgres `events` (cut gates
//     8 and 9), the hold is the conviction (database.HoldsAreTheConviction), and a conviction or a
//     quarantine restore whose ClickHouse source/sink is not installed yet refuses
//     (database.ErrIngestCutNotWired) instead of reading or writing the frozen table.
//   - eventstore.Require: a page-rule rewrite, a retention purge, a site deletion or a site reset that
//     runs before the event store is installed refuses (eventstore.ErrNotInstalled) instead of acting
//     on Postgres `events`.
//
// The sinks themselves are installed later in main, but before any worker starts
// (TestBootInstallsTheCutSinksBeforeAnyWorkerStarts); this declaration is what keeps a future
// reordering from silently falling back to Postgres in the gap.
func declareIngestCut() {
	database.SetPostgresEventsRetired(true)
	eventstore.Require(true)
}
