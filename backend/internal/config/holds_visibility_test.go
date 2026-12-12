package config

import "testing"

// CERBERUS_HOLDS_VISIBILITY is the Phase 3 read switch's rollback lever: unset/empty and "on" hide
// held sessions (the default), "off" is the rollback state, anything else stops the process. It
// reaches LoadDatabase, so pulse-daystate and the drift CronJob's tools read the same variable as
// the server — a process left in the other mode is a DefHash mismatch or a drift report.
func TestCerberusHoldsVisibilityIsStrictDefaultsOnAndReachesTools(t *testing.T) {
	for raw, wantOff := range map[string]bool{"": false, "on": false, " on ": false, "off": true, " off": true} {
		got, err := ParseCerberusHoldsVisibilityOff(raw)
		if err != nil || got != wantOff {
			t.Errorf("ParseCerberusHoldsVisibilityOff(%q) = %v, %v; want %v, nil", raw, got, err, wantOff)
		}
	}
	for _, raw := range []string{"false", "0", "Off", "OFF", "no", "of"} {
		if _, err := ParseCerberusHoldsVisibilityOff(raw); err == nil {
			t.Errorf("ParseCerberusHoldsVisibilityOff(%q) accepted a value that is not on/off", raw)
		}
	}

	t.Setenv("DATABASE_URL", "postgres://u:p@localhost:1/db")
	t.Setenv("CERBERUS_HOLDS_VISIBILITY", "")
	cfg, err := LoadDatabase()
	if err != nil {
		t.Fatalf("LoadDatabase: %v", err)
	}
	if cfg.CerberusHoldsVisibilityOff {
		t.Fatal("LoadDatabase with CERBERUS_HOLDS_VISIBILITY unset is in the rollback state; the default must hide held sessions")
	}
	t.Setenv("CERBERUS_HOLDS_VISIBILITY", "off")
	if cfg, err = LoadDatabase(); err != nil || !cfg.CerberusHoldsVisibilityOff {
		t.Fatalf("LoadDatabase did not read CERBERUS_HOLDS_VISIBILITY=off (cfg off=%v, err=%v): a tool would render the other mode", cfg != nil && cfg.CerberusHoldsVisibilityOff, err)
	}
	t.Setenv("CERBERUS_HOLDS_VISIBILITY", "false")
	if _, err := LoadDatabase(); err == nil {
		t.Fatal("LoadDatabase accepted CERBERUS_HOLDS_VISIBILITY=false")
	}
}
