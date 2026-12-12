package ingestch

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/cdc"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func sp(s string) *string   { return &s }
func ip(i int) *int         { return &i }
func fp(f float64) *float64 { return &f }
func bp(b bool) *bool       { return &b }

// roundTripColumns names every column of events_shadow with the expression that renders it as text
// (NULL kept) on each engine, so the comparison is value for value, NULL for NULL, ” for ”.
var roundTripColumns = []struct{ name, pg, ch string }{
	{"id", "id::text", "toString(id)"},
	{"session_id", "session_id", "session_id"},
	{"event_name", "event_name", "toString(event_name)"},
	{"path", "path", "path"},
	{"referrer", "referrer", "toString(referrer)"},
	{"country", "country", "toString(country)"},
	{"city", "city", "city"},
	{"region", "region", "toString(region)"},
	{"device_type", "device_type", "toString(device_type)"},
	{"screen_resolution", "screen_resolution", "screen_resolution"},
	{"browser", "browser", "toString(browser)"},
	{"os", "os", "toString(os)"},
	{"timestamp", "((EXTRACT(EPOCH FROM timestamp) * 1000000)::bigint)::text", "toString(toUnixTimestamp64Micro(timestamp))"},
	{"created_at", "((EXTRACT(EPOCH FROM created_at) * 1000000)::bigint)::text", "toString(toUnixTimestamp64Micro(created_at))"},
	{"utm_source", "utm_source", "toString(utm_source)"},
	{"utm_medium", "utm_medium", "toString(utm_medium)"},
	{"utm_campaign", "utm_campaign", "toString(utm_campaign)"},
	{"utm_term", "utm_term", "toString(utm_term)"},
	{"utm_content", "utm_content", "toString(utm_content)"},
	{"properties", "properties::text", "properties"},
	{"duration", "duration::text", "toString(duration)"},
	{"language", "language", "toString(language)"},
	{"timezone", "timezone", "toString(timezone)"},
	{"scroll_depth", "scroll_depth::text", "toString(scroll_depth)"},
	{"visible_duration", "visible_duration::text", "toString(visible_duration)"},
	{"raw_referrer", "raw_referrer", "raw_referrer"},
	{"raw_path", "raw_path", "raw_path"},
	{"excluded", "CASE WHEN excluded THEN 'true' WHEN NOT excluded THEN 'false' END", "toString(excluded)"},
	{"revenue", "revenue::text", "toString(revenue)"},
	{"is_datacenter", "CASE WHEN is_datacenter THEN 'true' WHEN NOT is_datacenter THEN 'false' END", "toString(is_datacenter)"},
	{"cerberus_verdict_id", "cerberus_verdict_id::text", "toString(cerberus_verdict_id)"},
	{"human_signals", "human_signals::text", "toString(human_signals)"},
	{"visitor_id", "visitor_id", "visitor_id"},
	{"engaged_duration", "engaged_duration::text", "toString(engaged_duration)"},
}

// TestIngestLeanColumnsRoundTripWhatPostgresStores: events carrying every awkward value the ingest
// path can produce — NULLs, empty strings, 4 KB paths, 255-character utm values, invalid UTF-8,
// control characters, quotes and U+2028 in properties, keys that sort differently in Go and in jsonb,
// two keys json.Marshal coerces to one, revenue with more than four decimals, nanosecond timestamp ties
// and a carry into the next second, smallint extremes — go through the REAL eventbuffer into Postgres
// and through the lane into events_shadow. The same Postgres rows are then written the way pulse-cdc
// writes them (each column's text, as pgoutput sends it, through internal/cdc's Parse functions and
// its Writer, into a CDC-shaped events table of a scratch database). Every column of every row must
// read back identical from both: the shadow row IS the CDC row, and the lean types (LowCardinality,
// Nullable inside) lose nothing.
//
// Mutations: truncate instead of rint in pgMicros, sort properties keys bytewise only, drop the
// per-byte U+FFFD coercion, or format revenue differently, and this fails.
func TestIngestLeanColumnsRoundTripWhatPostgresStores(t *testing.T) {
	env := requireCH(t)
	c, site := pgSetup(t)
	w := openWriter(t, env, env.addr)

	sec := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Second)
	at := func(ns int) time.Time { return sec.Add(time.Duration(ns)) }
	long := "/" + strings.Repeat("päth-", 820)
	bad := "/caf\xe9/\xe5\x87/ok"
	mk := func(mod func(e *database.Event)) *database.Event {
		e := &database.Event{ID: uuid.New().String(), SiteID: site, SessionID: uuid.New().String(),
			EventName: "pageview", Path: "/", DeviceType: "desktop", Timestamp: sec, CreatedAt: sec}
		mod(e)
		return e
	}
	events := []*database.Event{
		mk(func(e *database.Event) {}), // every optional column NULL, properties nil → {}
		mk(func(e *database.Event) { // empty strings, distinct from NULL
			e.SessionID, e.EventName, e.Path, e.DeviceType = "", "", "", ""
			for _, p := range []**string{&e.Referrer, &e.Country, &e.City, &e.Region, &e.ScreenResolution, &e.Browser, &e.OS,
				&e.UTMSource, &e.UTMMedium, &e.UTMCampaign, &e.UTMTerm, &e.UTMContent, &e.Language, &e.Timezone,
				&e.RawReferrer, &e.RawPath, &e.VisitorID} {
				*p = sp("")
			}
			e.Properties = database.JSONBMap{}
		}),
		mk(func(e *database.Event) { // long values
			e.Path, e.RawPath = long, sp(long)
			e.Referrer, e.RawReferrer = sp("https://ref.example/"+strings.Repeat("q", 2048)), sp(strings.Repeat("r", 3000))
			e.UTMCampaign = sp(strings.Repeat("ü", 255)) // utm_* are varchar(255) in Postgres
		}),
		mk(func(e *database.Event) { // invalid UTF-8 and awkward characters
			e.Path, e.SessionID, e.Referrer, e.City = bad, "s\xff\xfe", sp(bad), sp("Zürich \xc3")
			e.Properties = database.JSONBMap{
				"plan":       "pro \"quoted\" back\\slash",
				"ctl":        "tab\tnl\nbell\x01 del\x7f",
				"html":       "<b>&amp;</b>",
				"sep ":       "line sep",
				"emoji":      "🎉 ünïcödé 中文",
				"bad\xffkey": "bad\xfe\xfdvalue",
				"":           "empty key",
			}
		}),
		mk(func(e *database.Event) { // key order: jsonb sorts by length, then bytes; colliding keys
			e.Properties = database.JSONBMap{"bb": "1", "a": "2", "ccc": "3", "b": "4", "A": "5", "a\xff": "x", "a\xfe": "y"}
		}),
		mk(func(e *database.Event) { e.EventName, e.Revenue = "purchase", fp(1.23455) }),
		mk(func(e *database.Event) { e.EventName, e.Revenue = "purchase", fp(-2.00005) }),
		mk(func(e *database.Event) { e.EventName, e.Revenue = "purchase", fp(0.00004) }),
		mk(func(e *database.Event) { e.EventName, e.Revenue = "purchase", fp(99999999.9999) }),
		mk(func(e *database.Event) { e.EventName, e.Revenue = "purchase", fp(0.1+0.2) }),
		mk(func(e *database.Event) { e.Timestamp, e.CreatedAt = at(123_456_500), at(1) }),           // µs tie, 1 ns
		mk(func(e *database.Event) { e.Timestamp, e.CreatedAt = at(999_999_999), at(500) }),         // carries into the next second
		mk(func(e *database.Event) { e.Timestamp, e.CreatedAt = at(250_000_500), at(250_001_500) }), // ties both ways
		mk(func(e *database.Event) {
			e.Excluded, e.IsDatacenter = true, bp(false)
			e.HumanSignals = ip(-32768)
		}),
		mk(func(e *database.Event) { e.HumanSignals = ip(32767) }), // the other end of SMALLINT
		mk(func(e *database.Event) {
			e.Country, e.Region, e.City, e.Browser, e.OS = sp("BE"), sp("Flanders"), sp("Gent"), sp("Chrome"), sp("macOS")
			e.Language, e.Timezone, e.ScreenResolution = sp("nl-BE"), sp("Europe/Brussels"), sp("1440x900")
			e.UTMSource, e.UTMMedium, e.UTMTerm, e.UTMContent = sp("news"), sp("email"), sp("t"), sp("c")
			e.VisitorID, e.IsDatacenter, e.HumanSignals = sp("visitor-1"), bp(true), ip(17)
		}),
	}

	eb, lane := startPipeline(t, c, w, LaneConfig{})
	enqueueAll(t, eb, events)
	eb.Stop()
	waitFor(t, 60*time.Second, "every fixture row in events_shadow", func() bool { return len(chFinalIDs(t, env, site)) == len(events) })
	lane.Stop()
	if got := len(pgIDs(t, c, site)); got != len(events) {
		t.Fatalf("Postgres stored %d of %d fixture events — a fixture Postgres refuses proves nothing here", got, len(events))
	}

	// The CDC write of the same Postgres rows: every column's text form (what pgoutput sends), parsed
	// by the registry's own Parse function, flushed by the CDC Writer.
	ctx := context.Background()
	cdcDB := "ingestch_cdc_test"
	cdcCH, err := cdc.ConnectClickHouse(ctx, &cdc.Config{ClickHouseAddr: env.addr,
		ClickHouseUser: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), ClickHousePassword: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD"),
		ClickHouseDatabase: cdcDB})
	if err != nil {
		t.Fatalf("connect the CDC writer: %v", err)
	}
	defer cdcCH.Close()
	if err := cdcCH.ApplySchema(ctx); err != nil {
		t.Fatalf("CDC schema: %v", err)
	}
	textCols := make([]string, len(cdc.Columns))
	for i, col := range cdc.Columns {
		// The type's output function, as pgoutput sends it: `::text` is that for every type here
		// except boolean, whose cast says true/false where boolout says t/f.
		textCols[i] = col.Name + "::text"
		if col.Name == "excluded" || col.Name == "is_datacenter" {
			textCols[i] = fmt.Sprintf("CASE WHEN %[1]s THEN 't' WHEN NOT %[1]s THEN 'f' END", col.Name)
		}
	}
	pgRows, err := c.DB().Query(`SELECT `+strings.Join(textCols, ", ")+` FROM events WHERE site_id = $1`, site)
	if err != nil {
		t.Fatalf("read Postgres: %v", err)
	}
	var cdcRows []cdc.Row
	for pgRows.Next() {
		texts := make([]sql.NullString, len(cdc.Columns))
		dest := make([]any, len(texts))
		for i := range texts {
			dest[i] = &texts[i]
		}
		if err := pgRows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		vals := make([]any, len(texts))
		for i, col := range cdc.Columns {
			if !texts[i].Valid {
				continue
			}
			v, err := col.Parse(texts[i].String)
			if err != nil {
				t.Fatalf("CDC parse of %s %q: %v", col.Name, texts[i].String, err)
			}
			vals[i] = v
		}
		cdcRows = append(cdcRows, cdc.Row{Values: vals, Version: 1, Op: "insert"})
	}
	pgRows.Close()
	if err := cdc.NewWriter(cdcCH).Flush(ctx, cdcRows); err != nil {
		t.Fatalf("CDC flush: %v", err)
	}

	exprs := make([]string, len(roundTripColumns))
	for i, col := range roundTripColumns {
		exprs[i] = col.ch
	}
	read := func(table string) map[string][]*string {
		rows, err := env.admin.Query(ctx, `SELECT `+strings.Join(exprs, ", ")+` FROM `+table+` FINAL WHERE site_id = ?`, site)
		if err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		defer rows.Close()
		out := map[string][]*string{}
		for rows.Next() {
			vals := make([]*string, len(roundTripColumns))
			dest := make([]any, len(vals))
			for i := range vals {
				dest[i] = &vals[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatalf("scan %s: %v", table, err)
			}
			out[*vals[0]] = vals
		}
		return out
	}
	viaCDC, shadow := read(cdcDB+".events"), read("pulse.events_shadow")
	if len(viaCDC) != len(events) || len(shadow) != len(events) {
		t.Fatalf("rows: CDC %d, shadow %d, events %d", len(viaCDC), len(shadow), len(events))
	}
	for id, want := range viaCDC {
		got, ok := shadow[id]
		if !ok {
			t.Fatalf("id %s is in the CDC copy and not in the shadow", id)
		}
		for i, col := range roundTripColumns {
			if !sameValue(want[i], got[i]) {
				t.Errorf("id %s column %s: CDC %s, shadow %s", id, col.name, show(want[i]), show(got[i]))
			}
		}
	}
	// And the properties text is Postgres' own, byte for byte (what every reader has read).
	var pgProps string
	if err := c.DB().QueryRow(`SELECT properties::text FROM events WHERE id = $1`, events[3].ID).Scan(&pgProps); err != nil {
		t.Fatal(err)
	}
	if got := shadow[events[3].ID]; got[19] == nil || *got[19] != pgProps {
		t.Fatalf("properties: Postgres %q, shadow %s", pgProps, show(got[19]))
	}
}

func sameValue(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func show(p *string) string {
	if p == nil {
		return "NULL"
	}
	if len(*p) > 80 {
		return fmt.Sprintf("%q…(%d bytes)", (*p)[:80], len(*p))
	}
	return fmt.Sprintf("%q", *p)
}

// TestIngestPgMicrosMatchesPostgres sweeps nanosecond values — random ones and every kind of
// microsecond tie — through lib/pq into Postgres and compares the stored microsecond with pgMicros.
// A truncating conversion (what the ClickHouse driver does to a time.Time) differs on about half.
func TestIngestPgMicrosMatchesPostgres(t *testing.T) {
	c := dbtesting.OpenDB(t)
	r := rand.New(rand.NewSource(20261010))
	base := time.Date(2026, 10, 10, 20, 0, 0, 0, time.UTC)
	var ts []time.Time
	for i := 0; i < 2000; i++ {
		ts = append(ts, base.Add(time.Duration(r.Int63n(int64(48*time.Hour)))))
	}
	for _, ns := range []int{0, 1, 499, 500, 501, 1500, 2500, 999_999_500, 999_999_999, 123_456_500, 100_000_500, 7_500, 250_000_500} {
		ts = append(ts, base.Add(time.Duration(ns)))
	}
	ts = append(ts, time.Date(2026, 10, 10, 22, 0, 0, 123_456_500, time.FixedZone("CEST", 2*3600)))
	mismatches := 0
	for start := 0; start < len(ts); start += 400 {
		chunk := ts[start:min(start+400, len(ts))]
		parts := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, v := range chunk {
			parts[i] = fmt.Sprintf("((EXTRACT(EPOCH FROM $%d::timestamptz) * 1000000)::bigint)", i+1)
			args[i] = v
		}
		dest := make([]int64, len(chunk))
		ptrs := make([]any, len(chunk))
		for i := range dest {
			ptrs[i] = &dest[i]
		}
		if err := c.DB().QueryRow(`SELECT `+strings.Join(parts, ", "), args...).Scan(ptrs...); err != nil {
			t.Fatalf("postgres: %v", err)
		}
		for i, v := range chunk {
			if got := pgMicros(v); got != dest[i] {
				mismatches++
				if mismatches <= 10 {
					t.Errorf("%s: Postgres stored %d µs, pgMicros %d", v.Format(time.RFC3339Nano), dest[i], got)
				}
			}
		}
	}
	if mismatches > 0 {
		t.Fatalf("%d of %d timestamps differ", mismatches, len(ts))
	}
}
