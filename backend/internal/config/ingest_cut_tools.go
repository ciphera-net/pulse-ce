package config

import "fmt"

// RefusePostgresEventsToolAfterCut is the refusal every cmd/ operator tool that reads or writes
// Postgres `events` makes at the top of its run (Phase 4 §4A.15): with INGEST_TARGET=clickhouse in its
// environment (an operator's shell on a cut deployment inherits it), Postgres `events` holds only rows
// from before the ingest cut, receives nothing since, and is to be dropped. Such a tool would answer
// about pre-cut history only, and its writes (a backfill's conviction, a restore, a path rewrite)
// would change a table no reader reads; after the drop it would fail on a missing relation. So it
// stops before connecting and says why. An INGEST_TARGET that does not parse refuses too: an unknown
// value is not proof the cut is off. The server's own paths are not tools: they take ClickHouse (or
// refuse) under the cut, and cmd/server proves none of them touches the table
// (TestCutTouchesNoPostgresEvents).
func RefusePostgresEventsToolAfterCut(tool string, getenv func(string) string) error {
	target, err := ParseIngestTarget(getenv("INGEST_TARGET"))
	if err != nil {
		return fmt.Errorf("%s: refusing to run: %w", tool, err)
	}
	if target == IngestTargetClickHouse {
		return fmt.Errorf("%s: refusing to run with INGEST_TARGET=clickhouse: this tool reads or writes Postgres `events`, "+
			"which since the ingest cut holds only rows from before it, receives nothing, and is to be dropped; ClickHouse "+
			"pulse.events is the system of record (a quarantine restore or a conviction release is the console's, which writes it)", tool)
	}
	return nil
}

// RequireIngestCutForTool is the inverse refusal, for a cmd/ operator tool written for the cut: it
// runs only with INGEST_TARGET=clickhouse, and refuses with it off or unparseable. Such a tool
// declares the cut itself before it connects (database.SetPostgresEventsRetired(true), with the
// ClickHouse sources the server installs), so every *database.Client method it calls takes its
// ClickHouse / holds branch and none reaches Postgres `events`; with the cut off those same methods
// would act on Postgres `events`, which is why it refuses there. The operator-tool guard
// (TestEveryOperatorToolReachingPostgresEventsRefusesUnderTheCut) accepts this call only together
// with that declaration.
func RequireIngestCutForTool(tool string, getenv func(string) string) error {
	target, err := ParseIngestTarget(getenv("INGEST_TARGET"))
	if err != nil {
		return fmt.Errorf("%s: refusing to run: %w", tool, err)
	}
	if target != IngestTargetClickHouse {
		return fmt.Errorf("%s: refusing to run without INGEST_TARGET=clickhouse: this tool is written for the ingest cut "+
			"(ClickHouse pulse.events the system of record, the session hold the conviction)", tool)
	}
	return nil
}
