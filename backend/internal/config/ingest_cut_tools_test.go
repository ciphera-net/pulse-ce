package config

import (
	"strings"
	"testing"
)

// TestRefusePostgresEventsToolAfterCut: a tool refuses under INGEST_TARGET=clickhouse and under a value
// that does not parse, names itself, and runs with the cut off (unset or postgres).
func TestRefusePostgresEventsToolAfterCut(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "INGEST_TARGET" {
				return v
			}
			return ""
		}
	}
	for _, v := range []string{"clickhouse", " clickhouse ", "ClickHouse", "bogus"} {
		err := RefusePostgresEventsToolAfterCut("some-tool", env(v))
		if err == nil || !strings.HasPrefix(err.Error(), "some-tool: refusing to run") {
			t.Errorf("INGEST_TARGET=%q: %v; want the tool's refusal", v, err)
		}
	}
	for _, v := range []string{"", "postgres"} {
		if err := RefusePostgresEventsToolAfterCut("some-tool", env(v)); err != nil {
			t.Errorf("INGEST_TARGET=%q: %v; want no refusal", v, err)
		}
	}
}

// TestRequireIngestCutForTool: the inverse — a cut-only tool runs under INGEST_TARGET=clickhouse and
// refuses, naming itself, with the cut off or a value that does not parse.
func TestRequireIngestCutForTool(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "INGEST_TARGET" {
				return v
			}
			return ""
		}
	}
	for _, v := range []string{"clickhouse", " clickhouse "} {
		if err := RequireIngestCutForTool("cut-tool", env(v)); err != nil {
			t.Errorf("INGEST_TARGET=%q: %v; want no refusal", v, err)
		}
	}
	for _, v := range []string{"", "postgres", "ClickHouse", "bogus"} {
		err := RequireIngestCutForTool("cut-tool", env(v))
		if err == nil || !strings.HasPrefix(err.Error(), "cut-tool: refusing to run") {
			t.Errorf("INGEST_TARGET=%q: %v; want the tool's refusal", v, err)
		}
	}
}
