package cdc

import (
	"regexp"
	"testing"
	"time"
)

func TestParseBool(t *testing.T) {
	cases := []struct {
		in      string
		want    bool
		wantErr bool
	}{
		{"t", true, false},
		{"f", false, false},
		{"true", false, true},
		{"", false, true},
	}
	for _, c := range cases {
		got, err := parseBool(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseBool(%q): expected error, got %v", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseBool(%q): unexpected error: %v", c.in, err)
			continue
		}
		if got.(bool) != c.want {
			t.Errorf("parseBool(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestParseFloat(t *testing.T) {
	cases := []struct {
		in   string
		want float64
	}{
		{"12.5", 12.5},
		{"0", 0},
		{"-3.25", -3.25},
	}
	for _, c := range cases {
		got, err := parseFloat(c.in)
		if err != nil {
			t.Fatalf("parseFloat(%q): %v", c.in, err)
		}
		if got.(float64) != c.want {
			t.Errorf("parseFloat(%q) = %v, want %v", c.in, got, c.want)
		}
	}
	if _, err := parseFloat("not-a-number"); err == nil {
		t.Error("parseFloat(\"not-a-number\"): expected error")
	}
}

func TestParseInt16(t *testing.T) {
	got, err := parseInt16("42")
	if err != nil {
		t.Fatalf("parseInt16: %v", err)
	}
	if got.(int16) != 42 {
		t.Errorf("parseInt16(\"42\") = %v, want 42", got)
	}
	if _, err := parseInt16("99999"); err == nil {
		t.Error("parseInt16(\"99999\"): expected overflow error for int16")
	}
}

func TestParseTimestamptz(t *testing.T) {
	cases := []struct {
		in   string
		want time.Time
	}{
		// Postgres trims trailing zero fractional digits — both widths occur in real traffic.
		{"2026-10-03 09:48:00.123456+00", time.Date(2026, 10, 3, 9, 48, 0, 123456000, time.UTC)},
		{"2026-10-03 09:48:00+00", time.Date(2026, 10, 3, 9, 48, 0, 0, time.UTC)},
		{"2026-10-03 09:48:00.5+00", time.Date(2026, 10, 3, 9, 48, 0, 500000000, time.UTC)},
		// Non-UTC offsets, with and without a minutes component — must normalise to UTC.
		{"2026-10-03 11:48:00+02", time.Date(2026, 10, 3, 9, 48, 0, 0, time.UTC)},
		{"2026-10-03 11:48:00+02:00", time.Date(2026, 10, 3, 9, 48, 0, 0, time.UTC)},
		{"2026-10-03 15:18:00+05:30", time.Date(2026, 10, 3, 9, 48, 0, 0, time.UTC)},
		{"2026-10-03 07:48:00-02", time.Date(2026, 10, 3, 9, 48, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		got, err := parseTimestamptz(c.in)
		if err != nil {
			t.Fatalf("parseTimestamptz(%q): %v", c.in, err)
		}
		gt := got.(time.Time)
		if !gt.Equal(c.want) {
			t.Errorf("parseTimestamptz(%q) = %v, want %v", c.in, gt, c.want)
		}
		if gt.Location() != time.UTC {
			t.Errorf("parseTimestamptz(%q) location = %v, want UTC", c.in, gt.Location())
		}
	}
	if _, err := parseTimestamptz("not a timestamp"); err == nil {
		t.Error(`parseTimestamptz("not a timestamp"): expected error`)
	}
}

// TestSchemaColumnsMatchRegistry parses schema.sql's `events` table definition
// and checks its column list is EXACTLY Columns' names, in the same order
// (the two bookkeeping columns _version/_deleted aside) — the same drift this
// codebase has been bitten by before (internal/database/eventcols.go's own
// header), applied to the Postgres<->ClickHouse mirror instead of an
// INSERT's column list.
func TestSchemaColumnsMatchRegistry(t *testing.T) {
	tableRe := regexp.MustCompile(`(?s)CREATE TABLE IF NOT EXISTS events\s*\((.*?)\n\)\s*\nENGINE`)
	m := tableRe.FindStringSubmatch(schemaSQL)
	if m == nil {
		t.Fatal("could not find the `events` table definition in schema.sql")
	}
	lineRe := regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s+\S`)

	var got []string
	for _, line := range splitLines(m[1]) {
		lm := lineRe.FindStringSubmatch(line)
		if lm == nil {
			continue
		}
		got = append(got, lm[1])
	}
	// The two bookkeeping columns are last, by design (see schema.sql) — strip
	// them before comparing against the registry, which never carries them.
	if n := len(got); n < 2 || got[n-2] != "_version" || got[n-1] != "_deleted" {
		t.Fatalf("expected schema.sql's events table to end with _version, _deleted; got tail %v", tail(got, 2))
	}
	got = got[:len(got)-2]

	want := ColumnNames()
	if len(got) != len(want) {
		t.Fatalf("schema.sql declares %d columns, registry has %d\nschema: %v\nregistry: %v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("column %d: schema.sql has %q, registry has %q", i, got[i], want[i])
		}
	}
}

func tail(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}

// TestEveryColumnHasAKind guards columns_kind.go against the same drift class:
// every Columns entry must have a kinds[...] entry, and kinds must not carry
// an entry for a column the registry does not have.
func TestEveryColumnHasAKind(t *testing.T) {
	for _, c := range Columns {
		if _, ok := kinds[c.Name]; !ok {
			t.Errorf("column %q has no entry in kinds (columns_kind.go)", c.Name)
		}
	}
	for name := range kinds {
		if _, ok := LookupColumn(name); !ok {
			t.Errorf("kinds has an entry for %q, which is not in the Columns registry", name)
		}
	}
}

func TestColumnNamesAppendsExtra(t *testing.T) {
	got := ColumnNames("_version", "_deleted")
	if len(got) != len(Columns)+2 {
		t.Fatalf("ColumnNames with 2 extras: got %d names, want %d", len(got), len(Columns)+2)
	}
	if got[len(got)-2] != "_version" || got[len(got)-1] != "_deleted" {
		t.Errorf("ColumnNames did not append extras in order: tail = %v", got[len(got)-2:])
	}
}

func TestLookupColumnUnknown(t *testing.T) {
	if _, ok := LookupColumn("not_a_real_column"); ok {
		t.Error("LookupColumn(\"not_a_real_column\") should report false")
	}
}
