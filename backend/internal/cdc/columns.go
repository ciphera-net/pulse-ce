// Package cdc replicates public.events from Postgres into ClickHouse by logical
// replication (PULSE-236), so the dashboard read path has a copy it can query fast
// without touching the write-path database. Postgres remains the source of truth
// for every write; this package only ever reads it.
package cdc

import (
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// Column describes one column shared by public.events and its ClickHouse mirror
// (internal/cdc/schema.sql). It is the SINGLE place that knows a column's name,
// whether it is nullable, and how to turn the text pgoutput sends for it into a
// value the ClickHouse driver accepts for that column's declared type.
//
// schema_test.go parses schema.sql's column list and asserts it matches this
// slice's names and order exactly, so the wire-format mirror and the DDL cannot
// drift apart the way events.raw_referrer and events.revenue drifted from their
// own INSERT lists before the registry pattern in internal/database/eventcols.go
// — the same lesson, applied here because pgoutput hands us text by column name,
// not a struct.
type Column struct {
	Name     string
	Nullable bool
	// Parse converts one column's pgoutput text value (DataType 't') into a
	// value the ClickHouse driver's Batch.Append accepts for this column. It is
	// never called for a NULL ('n') or unchanged-TOAST ('u') column — those are
	// resolved generically, independent of type, in decode.go.
	Parse func(text string) (any, error)
}

// Columns is the full 35-column registry, in table order. It excludes _version
// and _deleted, which are CDC bookkeeping columns computed by the pipeline, never
// values a Postgres row carries.
var Columns = []Column{
	{"id", false, parseUUID},
	{"site_id", false, parseUUID},
	{"session_id", false, parseString},
	{"event_name", false, parseString},
	{"path", false, parseString},
	{"referrer", true, parseString},
	{"country", true, parseString},
	{"city", true, parseString},
	{"region", true, parseString},
	{"device_type", false, parseString},
	{"screen_resolution", true, parseString},
	{"browser", true, parseString},
	{"os", true, parseString},
	{"timestamp", false, parseTimestamptz},
	{"created_at", true, parseTimestamptz},
	{"utm_source", true, parseString},
	{"utm_medium", true, parseString},
	{"utm_campaign", true, parseString},
	{"utm_term", true, parseString},
	{"utm_content", true, parseString},
	// properties: the jsonb column's text representation, held verbatim. Postgres's jsonb
	// output function re-serialises (whitespace collapsed, keys in storage order) rather than
	// echoing the client's original bytes, which is already what every other reader of this
	// column in this codebase sees — CDC does not need to special-case it.
	{"properties", true, parseString},
	{"duration", true, parseFloat},
	{"language", true, parseString},
	{"timezone", true, parseString},
	{"scroll_depth", true, parseInt16},
	{"visible_duration", true, parseFloat},
	{"raw_referrer", true, parseString},
	{"raw_path", true, parseString},
	{"excluded", true, parseBool},
	// revenue: kept as the exact NUMERIC(12,4) text Postgres sent, not a parsed float64 — the
	// ClickHouse driver's Decimal column parses the string itself, which avoids a float64
	// round-trip on a money column for no reason.
	{"revenue", true, parseString},
	{"is_datacenter", true, parseBool},
	{"cerberus_verdict_id", true, parseUUID},
	{"human_signals", true, parseInt16},
	{"visitor_id", true, parseString},
	{"engaged_duration", true, parseFloat},
}

// ColumnNames returns the registry's column names in order, optionally with
// trailing names appended (used to build the ClickHouse INSERT column list with
// _version/_deleted on the end).
func ColumnNames(extra ...string) []string {
	names := make([]string, 0, len(Columns)+len(extra))
	for _, c := range Columns {
		names = append(names, c.Name)
	}
	return append(names, extra...)
}

// columnIndex maps a column name to its position in Columns, built once.
var columnIndex = func() map[string]int {
	m := make(map[string]int, len(Columns))
	for i, c := range Columns {
		m[c.Name] = i
	}
	return m
}()

func parseString(text string) (any, error) { return text, nil }

func parseUUID(text string) (any, error) { return text, nil }

func parseBool(text string) (any, error) {
	switch text {
	case "t":
		return true, nil
	case "f":
		return false, nil
	default:
		return nil, fmt.Errorf("unrecognised postgres boolean text %q", text)
	}
}

func parseFloat(text string) (any, error) {
	// Postgres's float8 output function writes "Infinity"/"-Infinity"/"NaN" for the
	// non-finite values float8 can hold; strconv.ParseFloat already accepts exactly
	// those spellings (case-insensitively), so no special-casing is needed here.
	v, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return nil, fmt.Errorf("parse float %q: %w", text, err)
	}
	return v, nil
}

func parseInt16(text string) (any, error) {
	v, err := strconv.ParseInt(text, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("parse int16 %q: %w", text, err)
	}
	return int16(v), nil
}

// pgTimestamptz matches Postgres's ISO-style timestamptz text output:
// "2026-10-03 09:48:00.123456+00" or "...+05:30" or with no fractional part at
// all. Parsed by hand (not time.Parse with a reference layout) because the
// fractional-second field's width varies — Postgres trims trailing zeros — and
// the offset may or may not carry a minutes component; a hand-rolled parser
// makes both of those unambiguous rather than relying on time.Parse's own
// leniency rules for a format it was not told about.
var pgTimestamptzRe = regexp.MustCompile(
	`^(\d{4})-(\d{2})-(\d{2}) (\d{2}):(\d{2}):(\d{2})(\.\d+)?([+-]\d{2})(:?(\d{2}))?$`)

func parseTimestamptz(text string) (any, error) {
	m := pgTimestamptzRe.FindStringSubmatch(text)
	if m == nil {
		return nil, fmt.Errorf("unrecognised postgres timestamptz text %q", text)
	}
	year, _ := strconv.Atoi(m[1])
	month, _ := strconv.Atoi(m[2])
	day, _ := strconv.Atoi(m[3])
	hour, _ := strconv.Atoi(m[4])
	minute, _ := strconv.Atoi(m[5])
	sec, _ := strconv.Atoi(m[6])

	nsec := 0
	if frac := m[7]; frac != "" {
		digits := frac[1:] // drop the leading '.'
		for len(digits) < 9 {
			digits += "0"
		}
		nsec, _ = strconv.Atoi(digits[:9])
	}

	offHour, _ := strconv.Atoi(m[8])
	offMin := 0
	if m[10] != "" {
		offMin, _ = strconv.Atoi(m[10])
		if offHour < 0 {
			offMin = -offMin
		}
	}
	offsetSeconds := offHour*3600 + offMin*60

	loc := time.FixedZone("", offsetSeconds)
	t := time.Date(year, time.Month(month), day, hour, minute, sec, nsec, loc)
	return t.UTC(), nil
}

// LookupColumn returns the registry entry for name, or false if name is not a
// known events column (_version/_deleted and any future Postgres column this
// registry has not been taught about yet).
func LookupColumn(name string) (Column, bool) {
	i, ok := columnIndex[name]
	if !ok {
		return Column{}, false
	}
	return Columns[i], true
}
