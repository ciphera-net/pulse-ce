package config

import "testing"

// TestLoad_ClickHouseIngestIdentity pins CLICKHOUSE_INGEST_USERNAME/PASSWORD (the ingest hot path's
// own ClickHouse identity, design §4A.14): the same rules as the writer pair. Unset is valid; both
// set with CLICKHOUSE_ADDR is valid; one without the other, or either without CLICKHOUSE_ADDR, is a
// typo'd deployment and FATALs. Which flags REQUIRE the identity is cmd/server's boot rule
// (TestIngestIdentityBootRule), not Load()'s.
//
// MUTATION CHECK: delete the both-or-neither check in Load() → the "username only" and
// "password only" cases load without error; delete the CLICKHOUSE_ADDR check → "both without addr".
func TestLoad_ClickHouseIngestIdentity(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, tc := range []struct {
		name, user, pass, addr string
		ok                     bool
	}{
		{"unset", "", "", "", true},
		{"both with addr", "pulse_ingest", "secret", "localhost:9000", true},
		{"username only", "pulse_ingest", "", "localhost:9000", false},
		{"password only", "", "secret", "localhost:9000", false},
		{"both without addr", "pulse_ingest", "secret", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLICKHOUSE_INGEST_USERNAME", tc.user)
			t.Setenv("CLICKHOUSE_INGEST_PASSWORD", tc.pass)
			t.Setenv("CLICKHOUSE_ADDR", tc.addr)
			cfg, err := Load()
			if !tc.ok {
				if err == nil {
					t.Fatalf("want FATAL, got nil error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() = %v, want success", err)
			}
			if cfg.ClickHouseIngestUsername != tc.user || cfg.ClickHouseIngestPassword != tc.pass {
				t.Fatalf("ingest identity = %q/%q, want %q/%q", cfg.ClickHouseIngestUsername, cfg.ClickHouseIngestPassword, tc.user, tc.pass)
			}
		})
	}
}
