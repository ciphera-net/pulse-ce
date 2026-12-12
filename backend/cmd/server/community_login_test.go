//go:build community

package main

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
)

// TestCommunityIngestMayUseTheWritersLogin: the Community Edition runs on one ClickHouse login, which
// config.oneClickHouseLogin puts in both the writer and the ingest pair, so the ingest rule that refuses the writer's
// login in Cloud lets it through here. An ingest pair that is not set at all is still refused.
func TestCommunityIngestMayUseTheWritersLogin(t *testing.T) {
	cfg := &config.Config{
		IngestTarget: config.IngestTargetClickHouse, ClickHouseAddr: "clickhouse:9000",
		ClickHouseWriterUsername: "pulse", ClickHouseWriterPassword: "pw",
		ClickHouseIngestUsername: "pulse", ClickHouseIngestPassword: "pw",
	}
	if err := config.ApplyIngestCut(cfg, "", ""); err != nil {
		t.Fatalf("ApplyIngestCut: %v", err)
	}
	if err := ingestIdentityBootError(cfg); err != nil {
		t.Fatalf("one login for the writer and the ingest lanes was refused: %v", err)
	}
	cfg.ClickHouseIngestUsername, cfg.ClickHouseIngestPassword = "", ""
	if err := ingestIdentityBootError(cfg); err == nil {
		t.Fatal("no ingest login at all was accepted")
	}
}
