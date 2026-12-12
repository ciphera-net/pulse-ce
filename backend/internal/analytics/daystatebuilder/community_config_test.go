//go:build community

package daystatebuilder

import (
	"testing"
	"time"
)

// The builder the Community Edition's server runs (ForServer) starts from the settings Cloud's own builder runs with
// in production (pulse-daystate-config, read 08-12-2026), takes the server's connection, and still lets an operator
// set any DAYSTATE_* value.
func TestCommunityBuilderStartsFromProductionsSettings(t *testing.T) {
	for _, k := range []string{"DAYSTATE_OPEN_DAY", "DAYSTATE_OPEN_DAY_WINDOW", "DAYSTATE_BACKFILL_DAYS",
		"DAYSTATE_REHOME_AGE", "DAYSTATE_RETENTION_ENABLED", "DAYSTATE_ROW_BUDGET", "INGEST_TARGET"} {
		t.Setenv(k, "")
	}
	cfg, err := ForServer("postgres://pulse@db/pulse", "clickhouse:9000", "pulse", "secret", "")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.OpenDayEnabled || cfg.OpenDayWindow != 24*time.Hour || cfg.BackfillDays != 400 ||
		cfg.RehomeAge != time.Hour || !cfg.RetentionEnabled || cfg.RowBudget != 600_000 {
		t.Fatalf("not production's settings: %+v", cfg)
	}
	if !cfg.IngestCut || cfg.ClickHouseDatabase != "pulse" || cfg.ClickHouseUser != "pulse" || cfg.HealthAddr != "" {
		t.Fatalf("the server's connection, the cut and no listener of its own: %+v", cfg)
	}

	t.Setenv("DAYSTATE_BACKFILL_DAYS", "30")
	t.Setenv("DAYSTATE_OPEN_DAY", "off")
	if cfg, err = ForServer("postgres://pulse@db/pulse", "clickhouse:9000", "pulse", "secret", "pulse"); err != nil {
		t.Fatal(err)
	}
	if cfg.BackfillDays != 30 || cfg.OpenDayEnabled {
		t.Errorf("an operator's DAYSTATE_* values must win: backfill %d, open day %v", cfg.BackfillDays, cfg.OpenDayEnabled)
	}

	if _, err := ForServer("", "clickhouse:9000", "pulse", "secret", "pulse"); err == nil {
		t.Error("ForServer without the server's database address must refuse")
	}
}
