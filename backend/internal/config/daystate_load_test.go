package config

import "testing"

// TestLoad_DashboardCHDaystate pins DASHBOARD_CH_DAYSTATE's strict parse at Load() (PULSE-260)
// — same discipline TestLoad_CHReads pins for CH_READS: exactly "off"/"shadow"/"on", unset
// defaults to "off" (every byte of the day-state read path stays dead until this is flipped,
// mirroring DASHBOARD_ENGINE's own "never configured behaves exactly like today" guarantee), and
// anything else FATALs Load() outright.
func TestLoad_DashboardCHDaystate(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, tc := range []struct {
		flag string
		ok   bool
		want string
	}{
		{"", true, "off"}, // unset -> default off
		{"off", true, "off"},
		{"shadow", true, "shadow"}, // requires CLICKHOUSE_ADDR, set below
		{"on", true, "on"},         // requires CLICKHOUSE_ADDR, set below
		{"true", false, ""},
		{"ON", false, ""},
		{"1", false, ""},
		{"off ", false, ""},
	} {
		t.Run("flag="+tc.flag, func(t *testing.T) {
			t.Setenv("DASHBOARD_CH_DAYSTATE", tc.flag)
			if tc.flag == "shadow" || tc.flag == "on" {
				t.Setenv("CLICKHOUSE_ADDR", "localhost:9000")
			}
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if tc.ok && cfg.DashboardCHDaystate != tc.want {
				t.Errorf("DashboardCHDaystate = %q, want %q", cfg.DashboardCHDaystate, tc.want)
			}
		})
	}
}

// TestLoad_DashboardCHDaystateRequiresClickHouseAddr: "shadow"/"on" with no CLICKHOUSE_ADDR set
// is a kill switch with nothing to switch to — Load() must FATAL, never silently serve nothing
// from an engine it thinks is configured.
func TestLoad_DashboardCHDaystateRequiresClickHouseAddr(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, mode := range []string{"shadow", "on"} {
		t.Run("mode="+mode, func(t *testing.T) {
			t.Setenv("DASHBOARD_CH_DAYSTATE", mode)
			t.Setenv("CLICKHOUSE_ADDR", "")
			if _, err := Load(); err == nil {
				t.Fatalf("DASHBOARD_CH_DAYSTATE=%s with no CLICKHOUSE_ADDR: want FATAL, got nil error", mode)
			}
		})
	}
}

// TestLoad_DashboardCHDaystateIndependentOfDashboardEngine: a site may run
// DASHBOARD_ENGINE=postgres (Today stays per-card) with DASHBOARD_CH_DAYSTATE=on (multi-day
// reads the day-state merge) at once — the two flags' own CLICKHOUSE_ADDR requirements must each
// be checked independently, never inferring one from the other's value.
func TestLoad_DashboardCHDaystateIndependentOfDashboardEngine(t *testing.T) {
	t.Setenv("ENV", "development")
	t.Setenv("DASHBOARD_ENGINE", "postgres")
	t.Setenv("DASHBOARD_CH_DAYSTATE", "on")
	t.Setenv("CLICKHOUSE_ADDR", "localhost:9000")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want success", err)
	}
	if cfg.DashboardEngine != "postgres" || cfg.DashboardCHDaystate != "on" {
		t.Fatalf("got DashboardEngine=%q DashboardCHDaystate=%q, want postgres/on independently",
			cfg.DashboardEngine, cfg.DashboardCHDaystate)
	}
}

// TestLoad_DaystateOpenDay pins DAYSTATE_OPEN_DAY's strict boolean parse — "on"/"off" only,
// unset defaults to off (there is no background builder daemon in this estate yet, so off is
// also the only value that can ever be correct until one exists).
func TestLoad_DaystateOpenDay(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, tc := range []struct {
		flag string
		ok   bool
		want bool
	}{
		{"", true, false},
		{"off", true, false},
		{"on", true, true},
		{"true", false, false},
		{"1", false, false},
		{"ON", false, false},
	} {
		t.Run("flag="+tc.flag, func(t *testing.T) {
			t.Setenv("DAYSTATE_OPEN_DAY", tc.flag)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if tc.ok && cfg.DaystateOpenDay != tc.want {
				t.Errorf("DaystateOpenDay = %v, want %v", cfg.DaystateOpenDay, tc.want)
			}
		})
	}
}
