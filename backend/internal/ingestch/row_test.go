package ingestch

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/cdc"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestSchemaColumnsMatchInsertColumns: events_shadow has exactly today's pulse.events columns, in
// order (the CDC registry, internal/cdc/columns.go), and the writer's INSERT names them all.
func TestSchemaColumnsMatchInsertColumns(t *testing.T) {
	stmts := splitSQLStatements(schemaSQL)
	if len(stmts) != 1 {
		t.Fatalf("schema.sql has %d statements, want 1", len(stmts))
	}
	body := stmts[0][strings.Index(stmts[0], "(")+1 : strings.Index(stmts[0], "ENGINE")]
	var cols []string
	for _, line := range strings.Split(body, "\n") {
		if f := strings.Fields(line); len(f) >= 2 {
			cols = append(cols, f[0])
		}
	}
	want := cdc.ColumnNames("_version", "_deleted")
	if !reflect.DeepEqual(cols, want) {
		t.Fatalf("events_shadow columns\n%v\nwant pulse.events'\n%v", cols, want)
	}
	if !reflect.DeepEqual(insertColumns, want) {
		t.Fatalf("insert columns\n%v\nwant\n%v", insertColumns, want)
	}
	if n := len(appendArgs(FromEvent(&database.Event{Timestamp: time.Now(), CreatedAt: time.Now()}), 1)); n != len(insertColumns) {
		t.Fatalf("appendArgs returns %d values for %d columns", n, len(insertColumns))
	}
}

// TestSchemaLowCardinalitySet pins which columns are LowCardinality (the measured decision in
// schema.sql's header and the design's §4A.8); changing it is a layout decision, not a refactor.
func TestSchemaLowCardinalitySet(t *testing.T) {
	re := regexp.MustCompile(`(?m)^\s+(\w+)\s+LowCardinality\(`)
	var got []string
	for _, m := range re.FindAllStringSubmatch(schemaSQL, -1) {
		got = append(got, m[1])
	}
	want := []string{"event_name", "referrer", "country", "region", "device_type", "browser", "os",
		"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content", "language", "timezone"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LowCardinality columns %v, want %v", got, want)
	}
}

func TestPgJSONBTextKnownOutputs(t *testing.T) {
	for _, tc := range []struct {
		in   database.JSONBMap
		want string
	}{
		{nil, "{}"},
		{database.JSONBMap{}, "{}"},
		{database.JSONBMap{"bb": "1", "a": "2", "ccc": "3", "b": "4"}, `{"a": "2", "b": "4", "bb": "1", "ccc": "3"}`},
		{database.JSONBMap{"k": "a\"b\\c\n\t\x01<&>"}, `{"k": "a\"b\\c\n\t\u0001<&>"}`},
		{database.JSONBMap{"a\xff": "x", "a\xfe": "y"}, "{\"a�\": \"x\"}"}, // json.Marshal writes a\xfe first; jsonb keeps the last
	} {
		if got := pgJSONBText(tc.in); got != tc.want {
			t.Errorf("pgJSONBText(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestPayloadRoundTripsEveryValue(t *testing.T) {
	now := time.Date(2026, 10, 10, 1, 2, 3, 123_456_500, time.UTC)
	rows := []Row{
		FromEvent(&database.Event{ID: "a", SiteID: "s", Timestamp: now, CreatedAt: now}),
		FromEvent(&database.Event{ID: "b", SiteID: "s", Path: "/\xff", Referrer: sp(""), Revenue: fp(1.5),
			HumanSignals: ip(-3), IsDatacenter: bp(false), Excluded: true, Timestamp: now,
			Properties: database.JSONBMap{"k": "v "}}),
	}
	payload, format, err := encodePayload(&Batch{Rows: rows})
	if err != nil || format != spoolFormat {
		t.Fatalf("format %d, %v", format, err)
	}
	var decoded Batch
	if err := decodePayload(spoolFormat, payload, &decoded); err != nil {
		t.Fatal(err)
	}
	back := decoded.Rows
	if !reflect.DeepEqual(back, rows) {
		t.Fatalf("payload round trip changed the rows:\n%+v\n%+v", back, rows)
	}
	if back[1].Referrer == nil || *back[1].Referrer != "" || back[0].Referrer != nil {
		t.Fatal("'' and NULL did not survive the payload")
	}
	if err := decodePayload(spoolFormatEngagement+1, payload, &Batch{}); err == nil {
		t.Fatal("an unknown payload format was decoded")
	}
}

func TestBatchVersionAndTokenAreFixedAtFormation(t *testing.T) {
	rows := rowsOf(newEvents("site", 3))
	at := time.Unix(1_760_000_000, 123)
	a, b := NewBatch(rows, at), NewBatch(rows, at)
	if a.Version != uint64(at.UnixNano()) || a.Token != b.Token {
		t.Fatalf("version %d / tokens %s %s", a.Version, a.Token, b.Token)
	}
	if c := NewBatch(rows, at.Add(1)); c.Token == a.Token {
		t.Fatal("a different version produced the same token")
	}
	if NewBatch(nil, at) != nil {
		t.Fatal("an empty batch is not nil")
	}
}
