package config

import "testing"

// TestLoad_CHReads pins CH_READS' strict parse at Load() itself (PULSE-236 Track F1's global
// kill switch) — same discipline TestLoad_RollupWriterEnabled already pins for
// ROLLUP_WRITER_ENABLED: exactly "on"/"off" (never "true"/"1"/case-insensitive), unset defaults
// to "on" (CHReadsEnabled true — NON-NEGOTIABLE: this default changes nothing by itself, since
// every per-surface CH_READ_<SURFACE> flag still defaults to off on its own), and anything else
// FATALs Load() outright.
func TestLoad_CHReads(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, tc := range []struct {
		flag string
		ok   bool
		on   bool
	}{
		{"", true, true}, // unset -> default "on"
		{"on", true, true},
		{"off", true, false},
		{"true", false, false}, // NOT accepted — strict, unlike a loose *_ENABLED flag
		{"ON", false, false},   // case matters — no normalisation
		{"1", false, false},
		{"off ", false, false}, // no trimming
	} {
		t.Run("flag="+tc.flag, func(t *testing.T) {
			t.Setenv("CH_READS", tc.flag)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if tc.ok && cfg.CHReadsEnabled != tc.on {
				t.Errorf("CHReadsEnabled = %v, want %v", cfg.CHReadsEnabled, tc.on)
			}
		})
	}
}
