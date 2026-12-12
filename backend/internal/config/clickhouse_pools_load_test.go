package config

import "testing"

// TestLoad_ClickHousePools (PUL-96): the dashboard user's three pools default to 4 for customer requests,
// 2 for the in-process jobs and 1 for Cerberus, a pod's 7, so two pods hold 14 of the pulse_dashboard
// profile's 16 queries at once. Any at 0 or below is refused: database/sql reads it as no limit at all.
//
// MUTATION CHECK: drop the "at least 1" check in Load() and the three refused cases load; change a
// default and the defaults case fails.
func TestLoad_ClickHousePools(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, tc := range []struct {
		name, open, jobs, cerberus       string
		wantOpen, wantJobs, wantCerberus int
		ok                               bool
	}{
		{name: "defaults", wantOpen: 4, wantJobs: 2, wantCerberus: 1, ok: true},
		{name: "override", open: "5", jobs: "3", cerberus: "2", wantOpen: 5, wantJobs: 3, wantCerberus: 2, ok: true},
		{name: "customer pool 0", open: "0"},
		{name: "jobs pool 0", jobs: "0"},
		{name: "jobs pool negative", jobs: "-1"},
		{name: "cerberus pool 0", cerberus: "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLICKHOUSE_MAX_OPEN_CONNS", tc.open)
			t.Setenv("CLICKHOUSE_JOBS_MAX_OPEN_CONNS", tc.jobs)
			t.Setenv("CLICKHOUSE_CERBERUS_MAX_OPEN_CONNS", tc.cerberus)
			cfg, err := Load()
			if !tc.ok {
				if err == nil {
					t.Fatalf("pools %q/%q/%q loaded; want an error (0 is no limit)", tc.open, tc.jobs, tc.cerberus)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() = %v, want success", err)
			}
			if cfg.ClickHouseMaxOpenConns != tc.wantOpen || cfg.ClickHouseJobsMaxOpenConns != tc.wantJobs || cfg.ClickHouseCerberusMaxOpenConns != tc.wantCerberus {
				t.Fatalf("pools = %d + %d + %d, want %d + %d + %d", cfg.ClickHouseMaxOpenConns, cfg.ClickHouseJobsMaxOpenConns, cfg.ClickHouseCerberusMaxOpenConns, tc.wantOpen, tc.wantJobs, tc.wantCerberus)
			}
		})
	}
}
