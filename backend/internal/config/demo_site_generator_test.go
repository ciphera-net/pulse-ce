package config

import (
	"os"
	"strings"
	"testing"
)

// DEMO_SITE_GENERATOR is strict, exactly as INGEST_SHADOW is (PUL-34 PR 3b): surrounding whitespace is
// trimmed, unset/empty and "off" are off, "on" is on, and anything else (a different case, "true", "1",
// a typo) stops the process, naming the variable and the value. A flag that decides whether synthetic
// rows are written into the stores the dashboards read must never quietly mean the loosest reading of a
// value nobody meant.
//
// Mutation checks: accept "true" or "On" (case-fold, or add a case), drop the TrimSpace, return true for
// "", or flip the two answers in ParseDemoSiteGenerator, and this fails.
func TestDemoSiteGeneratorIsStrict(t *testing.T) {
	for raw, want := range map[string]bool{
		"":        false,
		"off":     false,
		" off ":   false,
		"on":      true,
		" on ":    true,
		"\ton\n":  true,
		"  on":    true,
		"off\r\n": false,
	} {
		got, err := ParseDemoSiteGenerator(raw)
		if err != nil || got != want {
			t.Errorf("ParseDemoSiteGenerator(%q) = %v, %v; want %v, nil", raw, got, err, want)
		}
	}
	for _, raw := range []string{"true", "false", "1", "0", "On", "ON", "Off", "OFF", "yes", "no", "enabled", "shadow", "o n", "on,off", "on off", "onn", "of"} {
		got, err := ParseDemoSiteGenerator(raw)
		if err == nil {
			t.Errorf("ParseDemoSiteGenerator(%q) accepted a value that is not off/on", raw)
			continue
		}
		if got {
			t.Errorf("ParseDemoSiteGenerator(%q) = true with an error: a refused value must not read as on", raw)
		}
		for _, want := range []string{"DEMO_SITE_GENERATOR", `"off"`, `"on"`, raw} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("ParseDemoSiteGenerator(%q): %q does not name %s", raw, err, want)
			}
		}
	}
}

// Load reads DEMO_SITE_GENERATOR into Config.DemoSiteGenerator and refuses a bad value; it does NOT
// itself refuse "on" without ClickHouse: that boot rule is cmd/server's (demoSiteBootError), the one
// place that knows the cut, so `cmd/migrate`, which also calls Load, never stops over a flag meant for
// the server.
//
// Mutation checks: read another variable name, drop the assignment, or refuse "on" here without
// ClickHouse, and this fails.
func TestDemoSiteGeneratorLoad(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, k := range []string{"CLICKHOUSE_ADDR", "CLICKHOUSE_WRITER_USERNAME", "CLICKHOUSE_WRITER_PASSWORD", "INGEST_TARGET"} {
		t.Setenv(k, "")
	}

	// Unset, not merely empty: the default every pod has until someone sets it.
	t.Setenv("DEMO_SITE_GENERATOR", "")
	if err := os.Unsetenv("DEMO_SITE_GENERATOR"); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load with DEMO_SITE_GENERATOR unset: %v", err)
	}
	if cfg.DemoSiteGenerator {
		t.Fatal("DEMO_SITE_GENERATOR unset reads as on: the generator would start by default")
	}

	for raw, want := range map[string]bool{"off": false, "on": true, " on ": true} {
		t.Setenv("DEMO_SITE_GENERATOR", raw)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load with DEMO_SITE_GENERATOR=%q and no ClickHouse: %v (parsing the flag is all Load does)", raw, err)
		}
		if cfg.DemoSiteGenerator != want {
			t.Errorf("DEMO_SITE_GENERATOR=%q: Config.DemoSiteGenerator = %v; want %v", raw, cfg.DemoSiteGenerator, want)
		}
	}

	for _, raw := range []string{"true", "1", "On"} {
		t.Setenv("DEMO_SITE_GENERATOR", raw)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "DEMO_SITE_GENERATOR") {
			t.Errorf("Load with DEMO_SITE_GENERATOR=%q: %v; want a refusal naming DEMO_SITE_GENERATOR", raw, err)
		}
	}
}
