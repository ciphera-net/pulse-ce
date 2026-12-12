package database

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// The event-column registry: ONE place that knows what an event column is called and where its
// value comes from.
//
// WHY THIS EXISTS. The same fact used to be written down in several places at once — the struct's
// db: tags, and each INSERT's column list PLUS its positional argument list, which have to agree
// by hand. A missing entry produces no error, no log line and no failing test. It has cost this
// codebase twice already, and both are still visible in production data:
//
//   - events.raw_referrer existed as a column, a struct field and a handler assignment from
//     2026-04-04, and was absent from the async buffer's INSERT until 2026-08-08. Four months of
//     NULLs. Every referrer-based detection rule was silently reasoning about an empty column.
//   - events.revenue is in that state right now: 708 custom events, zero non-NULL revenue.
//
// And the two ingest paths disagreed with each other: the buffer's INSERT omitted `revenue`, while
// CreateEvent's omitted `created_at`. Which columns a visitor's event carried depended on whether
// the async buffer happened to be enabled.
//
// With the registry, the column name and its value come from the SAME literal, so positional
// desynchronisation is unrepresentable rather than merely discouraged.
//
// WHY IT IS NOT A SUBPACKAGE. Bind has to reach into *Event, and the INSERT builders are used by
// methods on *Client — so internal/database/eventcols would have to import database while database
// imports it back. The registry lives in package database for that reason; the guards below give
// the same protection a subpackage would.
type ColumnOwner int

const (
	// OwnerIngest — written by the ingest INSERT, from the Event struct. Both the async buffer
	// and the synchronous fallback write exactly this set, which is the point.
	OwnerIngest ColumnOwner = iota
	// OwnerMetrics — written later by the metrics endpoint (time on page, scroll depth), never
	// at ingest. A column here is NULL on a freshly-inserted row by design, not by accident.
	OwnerMetrics
	// OwnerPipeline — set by the database or a background job; never bound from an Event.
	OwnerPipeline
)

// EventColumn is one column of the events table.
type EventColumn struct {
	Name  string
	Owner ColumnOwner
	// Bind extracts the value. Nil means the column has no representation on the Event struct
	// and therefore cannot be written from one — visible_duration and scroll_depth are the only
	// such columns, and they are owned by the metrics endpoint.
	Bind func(*Event) any
	// Fill sets a deterministic, non-zero value, used by the round-trip guard so that no column
	// name has to be written out in that test.
	Fill func(*Event, int)
}

func s(v string) *string   { return &v }
func f(v float64) *float64 { return &v }
func i(v int) *int         { return &v }
func b(v bool) *bool       { return &v }

// EventColumns is the registry. Adding a column to the events table without adding it here fails
// TestEventColumns_CoverSchema.
var EventColumns = []EventColumn{
	{"id", OwnerIngest, func(e *Event) any { return e.ID }, nil}, // Fill nil: set by the test itself
	{"site_id", OwnerIngest, func(e *Event) any { return e.SiteID }, nil},
	{"session_id", OwnerIngest, func(e *Event) any { return e.SessionID }, nil},
	// * visitor_id (migration 163) — the monthly-rotating unique-visitor hash. Ingest-owned:
	// * derived in HandleEvent in the one window where the resolved client IP still exists,
	// * exactly like session_id. NULL = pre-rollout row (no backfill is possible, ever).
	{"visitor_id", OwnerIngest, func(e *Event) any { return e.VisitorID },
		func(e *Event, n int) { e.VisitorID = s(fmt.Sprintf("visitor%025d", n)) }},
	{"event_name", OwnerIngest, func(e *Event) any { return e.EventName },
		func(e *Event, n int) { e.EventName = fmt.Sprintf("ev_%d", n) }},
	{"path", OwnerIngest, func(e *Event) any { return e.Path },
		func(e *Event, n int) { e.Path = fmt.Sprintf("/p/%d", n) }},
	{"raw_path", OwnerIngest, func(e *Event) any { return e.RawPath },
		func(e *Event, n int) { e.RawPath = s(fmt.Sprintf("/raw/%d", n)) }},
	{"excluded", OwnerIngest, func(e *Event) any { return e.Excluded },
		func(e *Event, n int) { e.Excluded = true }},
	{"referrer", OwnerIngest, func(e *Event) any { return e.Referrer },
		func(e *Event, n int) { e.Referrer = s(fmt.Sprintf("Ref%d", n)) }},
	{"raw_referrer", OwnerIngest, func(e *Event) any { return e.RawReferrer },
		func(e *Event, n int) { e.RawReferrer = s(fmt.Sprintf("https://ref%d.example/x", n)) }},
	{"country", OwnerIngest, func(e *Event) any { return e.Country },
		func(e *Event, n int) { e.Country = s("BE") }},
	{"city", OwnerIngest, func(e *Event) any { return e.City },
		func(e *Event, n int) { e.City = s(fmt.Sprintf("City%d", n)) }},
	{"region", OwnerIngest, func(e *Event) any { return e.Region },
		func(e *Event, n int) { e.Region = s(fmt.Sprintf("Region%d", n)) }},
	{"language", OwnerIngest, func(e *Event) any { return e.Language },
		func(e *Event, n int) { e.Language = s("en-GB") }},
	{"timezone", OwnerIngest, func(e *Event) any { return e.Timezone },
		func(e *Event, n int) { e.Timezone = s("Europe/Brussels") }},
	{"device_type", OwnerIngest, func(e *Event) any { return e.DeviceType },
		func(e *Event, n int) { e.DeviceType = "desktop" }},
	{"screen_resolution", OwnerIngest, func(e *Event) any { return e.ScreenResolution },
		func(e *Event, n int) { e.ScreenResolution = s(fmt.Sprintf("%dx900", 1400+n)) }},
	{"browser", OwnerIngest, func(e *Event) any { return e.Browser },
		func(e *Event, n int) { e.Browser = s("Chrome") }},
	{"os", OwnerIngest, func(e *Event) any { return e.OS },
		func(e *Event, n int) { e.OS = s("macOS") }},
	{"timestamp", OwnerIngest, func(e *Event) any { return e.Timestamp }, nil},
	{"created_at", OwnerIngest, func(e *Event) any { return e.CreatedAt }, nil},
	{"utm_source", OwnerIngest, func(e *Event) any { return e.UTMSource },
		func(e *Event, n int) { e.UTMSource = s(fmt.Sprintf("src%d", n)) }},
	{"utm_medium", OwnerIngest, func(e *Event) any { return e.UTMMedium },
		func(e *Event, n int) { e.UTMMedium = s("cpc") }},
	{"utm_campaign", OwnerIngest, func(e *Event) any { return e.UTMCampaign },
		func(e *Event, n int) { e.UTMCampaign = s(fmt.Sprintf("camp%d", n)) }},
	{"utm_term", OwnerIngest, func(e *Event) any { return e.UTMTerm },
		func(e *Event, n int) { e.UTMTerm = s(fmt.Sprintf("term%d", n)) }},
	{"utm_content", OwnerIngest, func(e *Event) any { return e.UTMContent },
		func(e *Event, n int) { e.UTMContent = s(fmt.Sprintf("content%d", n)) }},
	{"properties", OwnerIngest, func(e *Event) any { return e.Properties },
		func(e *Event, n int) { e.Properties = JSONBMap{"k": fmt.Sprintf("v%d", n)} }},
	// * revenue is the column this registry exists for. It has been on the struct, on the table
	// * and absent from the buffer's INSERT the entire time: 708 custom events, 0 non-NULL.
	{"revenue", OwnerIngest, func(e *Event) any { return e.Revenue },
		func(e *Event, n int) { e.Revenue = f(float64(n) + 1.5) }},
	{"is_datacenter", OwnerIngest, func(e *Event) any { return e.IsDatacenter },
		func(e *Event, n int) { e.IsDatacenter = b(n%2 == 0) }},

	// * human_signals: the page's human-signal bits as the tracker sent them on the pageview, which the
	// * bot filter's rules 8 and 10 read. The previous filter's other signal columns (detection_score,
	// * ua_class, asn_class, referrer_source, signal_rev, ja4_class) are no longer written, so they are
	// * not in this registry.
	{"human_signals", OwnerIngest, func(e *Event) any { return e.HumanSignals },
		func(e *Event, n int) { e.HumanSignals = i(n % 64) }},

	// * Metrics-owned. duration has a struct field because the quarantine writer carries it;
	// * visible_duration and scroll_depth have none, so they can only ever be written by the
	// * metrics endpoint. Their Bind is nil and the guards below know that is deliberate.
	{"duration", OwnerMetrics, func(e *Event) any { return e.Duration },
		func(e *Event, n int) { e.Duration = f(float64(n)) }},
	{"visible_duration", OwnerMetrics, nil, nil},
	{"scroll_depth", OwnerMetrics, nil, nil},
	// * engaged_duration (migration 177) — seconds the page was visible AND the visitor active,
	// * accumulated in bounded ticks by script >= v1.2.0. NULL is an instrument boundary (an
	// * older script never measured it); the product metric reads it and falls back to a bounded
	// * legacy approximation — see PageTimeExpr. Metrics-owned like its two siblings.
	{"engaged_duration", OwnerMetrics, nil, nil},

	// * Pipeline-owned: written only by a conviction and cleared only by a release, never bound
	// * from an Event.
	//
	// * It is deliberately NOT OwnerIngest. Ingest must never be able to set it: a verdict is
	// * reached after the event exists, by an adjudicator, with grounds and an expiry and a row in
	// * cerberus_verdicts to point at. A column an ingest INSERT could fill would let a conviction
	// * be asserted at the point of arrival with none of that — which is the pre-storage
	// * irreversibility that 82% of v1's quarantine consists of.
	//
	// * Nil Bind is what says so, and the registry's guards understand nil to mean "not writable
	// * from an Event" rather than "forgotten" — which is precisely the distinction this registry
	// * was built to make, after four months of a column that was silently neither.
	{"cerberus_verdict_id", OwnerPipeline, nil, nil},
}

// eventColumnsFor returns the writable columns for the given owners, in registry order.
func eventColumnsFor(owners ...ColumnOwner) []EventColumn {
	want := map[ColumnOwner]bool{}
	for _, o := range owners {
		want[o] = true
	}
	out := make([]EventColumn, 0, len(EventColumns))
	for _, c := range EventColumns {
		if want[c.Owner] && c.Bind != nil {
			out = append(out, c)
		}
	}
	return out
}

// EventInsertSQL builds an INSERT whose column list and placeholder count cannot disagree,
// because both are generated from the same slice.
//
// extra names are appended after the registry columns and bound by the caller in the same order;
// they exist for the quarantine writer's detection metadata, which is not a property of an event.
func EventInsertSQL(table string, extra []string, owners ...ColumnOwner) string {
	cols := eventColumnsFor(owners...)
	names := make([]string, 0, len(cols)+len(extra))
	for _, c := range cols {
		names = append(names, c.Name)
	}
	names = append(names, extra...)

	placeholders := make([]string, len(names))
	for i := range names {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
	}
	return fmt.Sprintf("INSERT INTO %s (\n\t\t\t%s\n\t\t) VALUES (%s)",
		table, strings.Join(names, ", "), strings.Join(placeholders, ", "))
}

// EventBindArgs returns the values in exactly the order EventInsertSQL names them, with every
// string made valid UTF-8 (validUTF8Arg).
func EventBindArgs(e *Event, extra []any, owners ...ColumnOwner) []any {
	cols := eventColumnsFor(owners...)
	args := make([]any, 0, len(cols)+len(extra))
	for _, c := range cols {
		args = append(args, validUTF8Arg(c.Bind(e)))
	}
	return append(args, extra...)
}

// validUTF8Arg replaces invalid UTF-8 in a string column's value with U+FFFD and returns any other
// value unchanged; a valid string is returned as it is, with no copy.
//
// WHY HERE (PULSE-212, 02-10-2026). Postgres refuses invalid UTF-8 in a text column, and the event
// buffer inserts a whole flush in one transaction, so one such value dropped every event in its
// batch (measured: 6 events lost for one path, 11:36:40 UTC). The bytes come from url.Parse, which
// unescapes paths, query values and referrers without checking UTF-8: a URL whose percent-encoding
// was cut mid-character ("/%E5%87", two bytes of a three-byte character) arrives intact as
// JSON and leaves the parser as invalid bytes. This is the one place every events and
// quarantined_events INSERT binds through (native ingest, the buffer, quarantine moves), so no
// path can store, or drop, such a value again.
func validUTF8Arg(v any) any {
	switch x := v.(type) {
	case string:
		if !utf8.ValidString(x) {
			return strings.ToValidUTF8(x, "\uFFFD")
		}
	case *string:
		if x != nil && !utf8.ValidString(*x) {
			fixed := strings.ToValidUTF8(*x, "\uFFFD")
			return &fixed
		}
	}
	return v
}

// EventSharedNames returns the column names common to events and quarantined_events, for the
// INSERT…SELECT used when moving rows between them.
func EventSharedNames() []string {
	cols := eventColumnsFor(OwnerIngest, OwnerMetrics)
	names := make([]string, 0, len(cols)+2)
	for _, c := range cols {
		names = append(names, c.Name)
	}
	// * visible_duration, scroll_depth and engaged_duration have no Bind but DO exist on both
	// * tables, so a row-to-row copy must carry them or engagement is destroyed by the move.
	return append(names, "visible_duration", "scroll_depth", "engaged_duration")
}

// FillEvent populates every fillable column with a deterministic non-zero value. Used by the
// round-trip guard so that adding a column to the registry automatically extends the test.
func FillEvent(e *Event, n int) {
	for _, c := range EventColumns {
		if c.Fill != nil {
			c.Fill(e, n)
		}
	}
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC().Truncate(time.Microsecond)
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = e.Timestamp
	}
}
