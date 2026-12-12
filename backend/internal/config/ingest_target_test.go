package config

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/edition"
)

// INGEST_TARGET decides which store every operation that changes stored events acts on (page-rule
// rewrites, deletions; §4A.11 of the Phase 4 design). A typo must stop the process rather than leave
// it on the other engine, and "clickhouse" needs the writer identity it writes and deletes as. Unset
// is Postgres in Cloud and ClickHouse in the Community Edition (community.go).
func TestIngestTargetIsStrictAndUnsetIsTheEditionsStore(t *testing.T) {
	unset := IngestTargetPostgres
	if edition.IsCommunity() {
		unset = IngestTargetClickHouse
	}
	for raw, want := range map[string]string{"": unset, "postgres": IngestTargetPostgres, " postgres ": IngestTargetPostgres, "clickhouse": IngestTargetClickHouse} {
		got, err := ParseIngestTarget(raw)
		if err != nil || got != want {
			t.Errorf("ParseIngestTarget(%q) = %q, %v; want %q, nil", raw, got, err, want)
		}
	}
	for _, raw := range []string{"ClickHouse", "ch", "pg", "on", "true", "clickhouse,postgres"} {
		if _, err := ParseIngestTarget(raw); err == nil {
			t.Errorf("ParseIngestTarget(%q) accepted a value that is not postgres/clickhouse", raw)
		}
	}
}
