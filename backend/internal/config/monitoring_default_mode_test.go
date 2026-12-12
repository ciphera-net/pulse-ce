package config

import "testing"

// TestLoad_MonitoringDefaultMode pins MONITORING_DEFAULT_MODE's strict parse at Load() itself: unset is "shadow" (the
// job ships writing nothing), exactly "shadow" or "live" are accepted, and anything else stops the boot, never a
// silent reading of either mode.
//
// MUTATION CHECK: default the empty value to "live", or accept "LIVE", and a row fails.
func TestLoad_MonitoringDefaultMode(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, tc := range []struct {
		raw  string
		ok   bool
		want MonitoringDefaultMode
		live bool
	}{
		{"", true, MonitoringDefaultShadow, false},
		{"shadow", true, MonitoringDefaultShadow, false},
		{"live", true, MonitoringDefaultLive, true},
		{"LIVE", false, "", false}, // case matters: no normalisation
		{"on", false, "", false},
		{"true", false, "", false},
		{"live ", false, "", false}, // no trimming
	} {
		t.Run("raw="+tc.raw, func(t *testing.T) {
			t.Setenv("MONITORING_DEFAULT_MODE", tc.raw)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if !tc.ok {
				return
			}
			if cfg.MonitoringDefaultMode != tc.want || cfg.MonitoringDefaultMode.Live() != tc.live {
				t.Errorf("MonitoringDefaultMode = %q (live %v), want %q (live %v)",
					cfg.MonitoringDefaultMode, cfg.MonitoringDefaultMode.Live(), tc.want, tc.live)
			}
		})
	}
}
