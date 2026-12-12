package config

import "testing"

// TestLoad_ClickHouseWriterIdentity pins CLICKHOUSE_WRITER_USERNAME/PASSWORD (PUL-17 Phase 2,
// the page_daily dual write): unset is valid and off; both set with CLICKHOUSE_ADDR is valid; one
// without the other, or either without CLICKHOUSE_ADDR, is a typo'd deployment and FATALs.
//
// MUTATION CHECK: delete the both-or-neither check in Load() → the "username only" and
// "password only" cases load without error.
func TestLoad_ClickHouseWriterIdentity(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, tc := range []struct {
		name, user, pass, addr string
		ok                     bool
	}{
		{"unset", "", "", "", true},
		{"both with addr", "pulse_backend_writer", "secret", "localhost:9000", true},
		{"username only", "pulse_backend_writer", "", "localhost:9000", false},
		{"password only", "", "secret", "localhost:9000", false},
		{"both without addr", "pulse_backend_writer", "secret", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLICKHOUSE_WRITER_USERNAME", tc.user)
			t.Setenv("CLICKHOUSE_WRITER_PASSWORD", tc.pass)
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
			if cfg.ClickHouseWriterUsername != tc.user || cfg.ClickHouseWriterPassword != tc.pass {
				t.Fatalf("writer identity = %q/%q, want %q/%q", cfg.ClickHouseWriterUsername, cfg.ClickHouseWriterPassword, tc.user, tc.pass)
			}
		})
	}
}
