package config

import "testing"

// TestLoad_PerformanceReportMode pins PERFORMANCE_REPORT_MODE's strict parse at Load() itself: unset is "shadow" (the
// job ships sending nothing), exactly "shadow" or "live" are accepted, and anything else stops the boot, never a silent
// reading of either mode. PERFORMANCE_REPORT_NOT_BEFORE is read as written: the job's boot wiring (cmd/server's
// jobFloor) is what refuses a missing or unparsable one.
//
// MUTATION CHECK: default the empty value to "live", or accept "LIVE", and a row fails.
func TestLoad_PerformanceReportMode(t *testing.T) {
	t.Setenv("ENV", "development")
	t.Setenv("PERFORMANCE_REPORT_NOT_BEFORE", "2026-12-03T00:00:00Z")
	for _, tc := range []struct {
		raw  string
		ok   bool
		want PerformanceReportMode
		live bool
	}{
		{"", true, PerformanceReportShadow, false},
		{"shadow", true, PerformanceReportShadow, false},
		{"live", true, PerformanceReportLive, true},
		{"LIVE", false, "", false}, // case matters: no normalisation
		{"on", false, "", false},
		{"true", false, "", false},
		{"live ", false, "", false}, // no trimming
	} {
		t.Run("raw="+tc.raw, func(t *testing.T) {
			t.Setenv("PERFORMANCE_REPORT_MODE", tc.raw)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if !tc.ok {
				return
			}
			if cfg.PerformanceReportMode != tc.want || cfg.PerformanceReportMode.Live() != tc.live {
				t.Errorf("PerformanceReportMode = %q (live %v), want %q (live %v)",
					cfg.PerformanceReportMode, cfg.PerformanceReportMode.Live(), tc.want, tc.live)
			}
			if cfg.PerformanceReportNotBefore != "2026-12-03T00:00:00Z" {
				t.Errorf("PerformanceReportNotBefore = %q, want the env value as written", cfg.PerformanceReportNotBefore)
			}
		})
	}
}
