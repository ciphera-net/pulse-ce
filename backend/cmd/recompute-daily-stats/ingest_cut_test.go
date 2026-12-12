package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestDriftCheckCountsClickHouseAfterTheIngestCut (cut gate 9c): with INGEST_TARGET=clickhouse the
// command's drift check counts ClickHouse pulse.events, never Postgres `events` (which holds nothing
// written since the cut): the read-only identity is required, the run is marked as after the cut
// (every Postgres read of `events` refuses), and the live count reaches the installed ClickHouse read
// (a connection error from it here, nothing listening), not Postgres. Closing undoes both. An
// unparseable INGEST_TARGET is refused; unset leaves the count on Postgres.
//
// MUTATION CHECK: not installing the ClickHouse count under the cut makes the count report
// ErrPostgresEventsRetired (no read installed) instead of reaching ClickHouse.
func TestDriftCheckCountsClickHouseAfterTheIngestCut(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if _, err := installPageDailyClickHouse(env(map[string]string{"INGEST_TARGET": "clickhouse"})); err == nil || !strings.Contains(err.Error(), "CLICKHOUSE_USERNAME") {
		t.Fatalf("the cut without a ClickHouse read identity: %v; want a refusal naming it", err)
	}
	if _, err := installPageDailyClickHouse(env(map[string]string{"INGEST_TARGET": "yes"})); err == nil {
		t.Fatal("an unparseable INGEST_TARGET was accepted")
	}

	wired, err := installPageDailyClickHouse(env(map[string]string{
		"INGEST_TARGET": "clickhouse", "CLICKHOUSE_ADDR": "127.0.0.1:1", "CLICKHOUSE_USERNAME": "pulse_dashboard",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !database.PostgresEventsRetired() {
		wired.Close()
		t.Fatal("the cut's run is not marked: Postgres reads of `events` would still answer")
	}
	var db *database.Client // the cut's count reads only the installed ClickHouse arm
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = db.CountVisiblePageviews(ctx, "00000000-0000-0000-0000-000000000000", time.Now().Add(-time.Hour), time.Now())
	if err == nil || errors.Is(err, database.ErrPostgresEventsRetired) {
		wired.Close()
		t.Fatalf("the live count under the cut: %v; want a connection error from the installed ClickHouse read", err)
	}
	wired.Close()
	if database.PostgresEventsRetired() {
		t.Fatal("closing left the process marked as after the cut")
	}

	plain, err := installPageDailyClickHouse(env(map[string]string{"CLICKHOUSE_ADDR": "127.0.0.1:1", "CLICKHOUSE_USERNAME": "pulse_dashboard"}))
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if database.PostgresEventsRetired() {
		t.Fatal("INGEST_TARGET unset marked the run as after the cut")
	}
}
