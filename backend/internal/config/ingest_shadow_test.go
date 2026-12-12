package config

import "testing"

// INGEST_SHADOW is strict (Phase 4 step 2): unset/empty and "off" are off, "on" is on, anything
// else stops the process. "on" does NOT need the writer identity any more: the shadow lane writes as
// the ingest identity (CLICKHOUSE_INGEST_*), which cmd/server's ingestIdentityBootError requires.
//
// Mutation checks: accept "true" in ParseIngestShadow, or restore the writer-identity check in
// Load(), and this fails.
func TestIngestShadowIsStrictAndNeedsNoWriter(t *testing.T) {
	for raw, want := range map[string]bool{"": false, "off": false, "on": true, " on ": true} {
		got, err := ParseIngestShadow(raw)
		if err != nil || got != want {
			t.Errorf("ParseIngestShadow(%q) = %v, %v; want %v, nil", raw, got, err, want)
		}
	}
	for _, raw := range []string{"true", "1", "On", "yes", "shadow"} {
		if _, err := ParseIngestShadow(raw); err == nil {
			t.Errorf("ParseIngestShadow(%q) accepted a value that is not off/on", raw)
		}
	}

	t.Setenv("ENV", "development")
	t.Setenv("CLICKHOUSE_ADDR", "localhost:9000")
	t.Setenv("INGEST_SHADOW", "on")
	t.Setenv("CLICKHOUSE_WRITER_USERNAME", "")
	t.Setenv("CLICKHOUSE_WRITER_PASSWORD", "")
	t.Setenv("CLICKHOUSE_INGEST_USERNAME", "pulse_ingest")
	t.Setenv("CLICKHOUSE_INGEST_PASSWORD", "secret")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load with INGEST_SHADOW=on, the ingest identity and no writer identity: %v", err)
	}
	if !cfg.IngestShadow {
		t.Fatal("Load did not read INGEST_SHADOW=on")
	}
	t.Setenv("INGEST_SHADOW", "true")
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted INGEST_SHADOW=true")
	}
}

// INGEST_DRIFT_SINCE (Phase 4 step 3) is a date or nothing. Left set while the shadow is rolled back
// (INGEST_SHADOW off) it must not stop the process: cmd/server ignores it then.
//
// Mutation checks: accept a non-date, or refuse a date with the shadow off, and this fails.
func TestIngestDriftSinceIsStrictAndSurvivesTheShadowRollback(t *testing.T) {
	if got, err := ParseIngestDriftSince(""); err != nil || !got.IsZero() {
		t.Errorf("empty: %v, %v; want zero, nil", got, err)
	}
	got, err := ParseIngestDriftSince(" 2026-10-12 ")
	if err != nil || got.Format("2006-01-02") != "2026-10-12" || got.Location().String() != "UTC" {
		t.Errorf("a date: %v, %v", got, err)
	}
	for _, raw := range []string{"12-10-2026", "2026-10-12T00:00:00Z", "yesterday", "on"} {
		if _, err := ParseIngestDriftSince(raw); err == nil {
			t.Errorf("ParseIngestDriftSince(%q) accepted a value that is not a date", raw)
		}
	}

	t.Setenv("ENV", "development")
	t.Setenv("CLICKHOUSE_ADDR", "localhost:9000")
	t.Setenv("CLICKHOUSE_WRITER_USERNAME", "pulse_backend_writer")
	t.Setenv("CLICKHOUSE_WRITER_PASSWORD", "secret")
	t.Setenv("INGEST_DRIFT_SINCE", "2026-10-12")
	for _, shadow := range []string{"off", "on"} {
		t.Setenv("INGEST_SHADOW", shadow)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load with INGEST_SHADOW=%s and INGEST_DRIFT_SINCE set: %v", shadow, err)
		}
		if cfg.IngestDriftSince.Format("2006-01-02") != "2026-10-12" {
			t.Fatalf("Load read INGEST_DRIFT_SINCE as %v", cfg.IngestDriftSince)
		}
	}
	t.Setenv("INGEST_DRIFT_SINCE", "12-10-2026")
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted INGEST_DRIFT_SINCE=12-10-2026")
	}
}
