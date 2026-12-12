package chdash

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-236 Track C — event properties on ClickHouse (plan §3 Track C, issue #970) ─────────
//
// The ClickHouse arms for database.Client.GetEventPropertyKeys/GetEventPropertyValues
// (internal/database/stats.go:2188,2219) — the Outbound card's two calls per view and the goal
// drill-down's property-key list. Both Postgres leaves read ONLY native `events` rows (no
// imported_* merge at all — unlike GetStatsForDateRange/GetTopPages etc, these two have nothing
// of their own to merge, so F5 does not gate this surface the way it gates A4/A5), so unlike
// GetDashboardCH this needs none of that statement's multi-stage TEMPORARY TABLE setup: ONE
// scan, the same shape as estimateRowCount/LateRowCount above — this file's own two SELECTs are
// therefore written directly here rather than sourced from internal/database, the identical
// choice those two already made for a ClickHouse-only statement with no Postgres twin to share a
// Go-side row mapper with.
//
// `properties` is mirrored into ClickHouse as Postgres's own jsonb TEXT output verbatim
// (internal/cdc/schema.sql's own header comment: "the one deliberate type departure... holds the
// jsonb column's TEXT representation... not a schema opinion") — key order matches
// jsonb_object_keys' own order for the same reason. 🔴 Its WHITESPACE is NOT already normalised
// the way an earlier draft of this comment assumed: Postgres's own jsonb-to-text rendering puts
// a space after every `:` and `,` inside a nested value (measured directly:
// `'{"a":[1,2,3]}'::jsonb::text` is `{"a": [1, 2, 3]}`), and that space travels into the mirror
// verbatim. eventPropertyValuesCHQuery's own doc comment is where this actually bites (a
// re-serialising extractor drops it; a position-based one does not) — read that before touching
// the value CASE below.

// chEventPropertiesBaseFilter is today_single_pass_ch_sql.go's own base row filter
// (FINAL + _deleted=0 + excluded=false + cerberus_verdict_id IS NULL), reused verbatim: the SAME
// two guards GetEventPropertyKeys/GetEventPropertyValues apply on the Postgres side
// (excluded = false AND cerberus_verdict_id IS NULL), plus _deleted=0 for ClickHouse's own
// CDC-mirror tombstone semantics, which Postgres's events table has no equivalent of (a Postgres
// row is truly deleted, never tombstoned-then-superseded).
//
// Plus the held-session anti-join (database.HeldSessionsExcludedCH), the same fragment every
// visibility read composes; every statement below is scoped by {site_id:UUID}.
func chEventPropertiesBaseFilter() string {
	return `_deleted = 0 AND excluded = false` + database.MarkedRowsExcludedCH("") + database.HeldSessionsExcludedCH("", database.HoldsScopeSite)
}

// eventPropertyKeysCHQuery mirrors GetEventPropertyKeys' own Postgres statement
// (internal/database/stats.go:2188). The inner subquery applies every row-level filter — site,
// guards, event name, range, "has properties" — BEFORE the ARRAY JOIN runs: ARRAY JOIN
// multiplies whatever rowset it is handed, and ClickHouse evaluates it on the FROM clause's own
// result (after FINAL, before WHERE) — so an ARRAY JOIN written directly against
// `pulse.events FINAL` would expand JSONExtractKeys for the WHOLE mirrored table across every
// site before any WHERE clause ever narrowed it, which is both wrong (unbounded cost, not the
// single-site scan the row guard below was sized against) and unnecessary. Filtering first, in
// the subquery, keeps this statement's cost identical to any other per-site, per-range
// ClickHouse read.
//
// `jsonb_object_keys(properties)` becomes `ARRAY JOIN JSONExtractKeys(assumeNotNull(properties))`,
// and `properties != '{}'::jsonb` becomes the equivalent literal string comparison — properties'
// mirrored TEXT is Postgres's own canonical jsonb rendering, so '{}' is the exact text an empty
// object round-trips to on both engines. `properties IS NOT NULL` is explicit rather than relied
// on as implicit NULL-propagation through JSONExtractKeys (not guaranteed identically across
// every ClickHouse function/version) — the Postgres leaf's own `!=` against a NULL properties
// column is also implicitly false for the identical reason (`NULL != '{}'` is NULL, not true),
// so this keeps both sides excluding a NULL-properties row the same way, for the same reason.
//
// 🔴 MEASURED (not assumed): `JSONExtractKeys` of the inner subquery's bare `properties` column
// — still typed Nullable(String) even though the WHERE clause already guarantees no row reaches
// here with a NULL value — fails to even PLAN: "code: 43, Nested type Array(String) cannot be
// inside Nullable type". ClickHouse infers a Nullable-argument function's return type as
// Nullable too, and `Nullable(Array(String))` is not a legal type at all (only scalar types may
// be Nullable) — a WHERE filter narrows VALUES, never a column's declared TYPE. assumeNotNull
// strips the Nullable wrapper at the type level for a value this statement has already proven,
// by construction, cannot be NULL at this point.
//
// filterWhereSQL is the page's own filters as a row predicate: chfilter.Compile's `where`
// fragment after bindFilterPlaceholders (a leading " AND " and Named parameters), "" when no
// filter is on. It goes into the INNER subquery, with every other row-level predicate and
// before the ARRAY JOIN, so the keys are counted over exactly the event rows the goals card
// counted under the same filters (that card's rows are ch_src's, which splices the same
// fragment into the same table's WHERE). Until 15-11-2026 this statement took no filter at
// all: under a filter the dashboard listed an event with its filtered count, and its
// properties added up to the whole site's.
func eventPropertyKeysCHQuery(filterWhereSQL string) string {
	return `
	SELECT key, count(*) AS cnt
	FROM (
		SELECT properties
		FROM pulse.events FINAL
		WHERE site_id = {site_id:UUID}
		  AND ` + chEventPropertiesBaseFilter() + `
		  AND event_name = {event_name:String}
		  AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
		  AND properties IS NOT NULL AND properties != '{}'` + filterWhereSQL + `
	)
	ARRAY JOIN JSONExtractKeys(assumeNotNull(properties)) AS key
	GROUP BY key
	-- Total order, identical to the Postgres leaf's ORDER BY count DESC, key COLLATE "C": a
	-- String compares by bytes here, so tied keys come back in the same order on both engines.
	ORDER BY cnt DESC, key ASC
	LIMIT 50
`
}

// eventPropertyValuesCHQuery mirrors GetEventPropertyValues' own Postgres statement
// (internal/database/stats.go:2219): `properties ? {key}` (top-level key existence, true even
// when the key's own value is JSON null) becomes `JSONHas(properties, {prop_key})`;
// `properties->>{key}` becomes a type-aware CASE reproducing exactly what that operator does to
// each JSON value shape — string: unquoted/unescaped (JSONExtractString); null: SQL NULL;
// everything else (number, bool, array, nested object): its own JSON text (see the next
// paragraph for why that is `trim(simpleJSONExtractRaw(...))`, never `JSONExtractRaw`). No
// ARRAY JOIN here (nothing is unnested, one output row per input row), so this needs no
// subquery the way the keys statement above does.
//
// 🔴 MEASURED (not assumed): `JSONExtractRaw` does NOT return the original substring — it
// PARSES the value and RE-SERIALISES it in ClickHouse's own compact form, which drops a space
// Postgres's jsonb rendering always carries after `:` and `,` inside a nested value (jsonb's own
// external text form, confirmed directly: `'{"a":[1,2,3]}'::jsonb::text` is
// `{"a": [1, 2, 3]}`, WITH spaces — not the compact form this file's header comment originally
// assumed `properties` would always already be in) AND drops a decimal literal's trailing zero
// (`'{"a":1.50}'::jsonb::text` is `{"a": 1.50}`, but `JSONExtractRaw` of the equivalent mirrored
// text gives `1.5` — ClickHouse's full JSON parser roundtrips every number through Float64/Int64
// before re-serialising it, same as jsonb normalises `1e10`/`-0` but, unlike jsonb's own
// `numeric`-backed storage, without preserving input scale). `simpleJSONExtractRaw`, by
// contrast, is ClickHouse's OTHER (regex/position-based, not fully-parsing) JSON extractor:
// measured directly against the real mirrored data, it returns the ORIGINAL byte span verbatim
// — Postgres's own spacing AND number-literal fidelity intact — plus exactly one leading space
// (the one between `:` and the value in the source text, which its scan does not consume),
// which `trim()` removes. Kept for scalars/arrays/objects alike for this reason: switching the
// ELSE branch wholesale to a full-parser extractor would fix the scoping bug below at the cost
// of reintroducing silent reformatting nobody asked for. The String case already uses
// JSONExtractString, not this family, because jsonb's unescaping has no textual-fidelity
// question to begin with (UnicodeQuotesAndBackslashes already measures it correct) and the
// "simple" family's own docs note weaker handling of a string value containing an unescaped
// JSON-special character.
//
// 🔴 MEASURED, THE BUG THIS QUERY USED TO HAVE (PULSE-236 Track C fix-round): simpleJSONExtractRaw
// is a TEXTUAL/positional scan with no notion of nesting — it returns the span after the FIRST
// textual occurrence of `"{prop_key}":` in the whole `properties` text, which is only the real
// top-level value when no earlier TOP-LEVEL sibling's own value happens to contain that same
// key name nested inside it. `properties` is Postgres's own jsonb::text rendering, which sorts
// keys by (length, then byte value) — so a one-byte sibling key whose value is an object/array
// containing a key of the SAME NAME as the one being looked up sorts before a longer target key
// and its nested occurrence is textually first. Reproduced directly against this exact CASE
// expression and ClickHouse 25.8.33.6: for the mirrored text `{"a": {"id": 5}, "id": 10}`, this
// branch returned `5` (the value of `a.id`) where the Postgres oracle's `properties->>'id'`
// returns `10` (the true top-level value) — confirmed independently of any Go test harness, via
// a bare SQL query against both engines. Not reachable through today's event-ingestion API
// (internal/api/events.go's `Props` is `map[string]string`, so `database.JSONBMap.Value()`
// always JSON-marshals every property value as a STRING — a sibling value can never be an
// object or array through that path, and an escaped quote inside a string value can never
// produce the bare `"key":` substring this scan looks for, since JSON string-escaping always
// keeps the backslash in front of it). The column itself carries no such constraint, though,
// and this statement's whole job is to answer identically to the oracle for ANY row the table
// could hold — direct SQL, a future write path, or pre-existing data — which is exactly what
// Track C's own adversarial-value-shape test coverage already exists to pin for the single-key
// case; TestCHEventPropertyValuesEquivalence's own "KeyCollisionInNestedSiblingValue" case
// (chread_event_properties_equivalence_test.go) extends it to the multi-key case this bug needed.
//
// THE FIX keeps the same byte-preserving scan but makes it start AFTER every such false match
// instead of at the beginning of the string, using the full parser only to COUNT false matches
// (never to produce the final value, so none of its reformatting ever reaches the result):
// `top_level_pairs` is `properties`' own top-level (key, value) pairs in source order — jsonb's
// sort order, so identical to the textual order `properties` was mirrored in — `target_pair_index`
// is this lookup's own key's position in that list, and `preceding_false_matches` sums, over every
// pair BEFORE it, how many times `"{prop_key}":` occurs inside THAT pair's own (reserialised, but
// here only ever used for counting, never for its bytes) value text — which is exactly the number
// of textual occurrences of the pattern that exist in `properties` before the real one, at any
// nesting depth, by construction of JSONExtractKeysAndValuesRaw's own top-level scoping. `arrayFold`
// then walks `position(properties, pattern, …)` forward exactly that many extra times (ClickHouse's
// own bounded, deterministic way to find the Nth occurrence of a substring; both accumulator slots
// are typed UInt64 up front because arrayFold requires the lambda's return type to match the seed's
// — an untyped `(0, 1)` seed infers UInt8 from the literals and the lambda's own UInt64 output then
// fails to typecheck against it) to land on the start of the real top-level occurrence, and
// `simpleJSONExtractRaw` runs exactly as it always did, just on the substring from there — so a
// row with no false match ahead of it (every row this statement serves today) takes the identical
// single-step path it always took: skip 0 ⇒ `range(1, 2)` ⇒ one `position` call ⇒ the same offset a
// bare `position(properties, pattern)` would have given, with none of the formatting/fidelity
// properties measured above disturbed.
//
// 🔴 MEASURED: the bound parameter backing this LIMIT is named `limit_n`, never `limit` — a
// native-protocol query parameter literally spelled `limit` makes ClickHouse 25.8.33.6's parser
// fail the WHOLE statement with "code: 26, Cannot parse quoted string: expected opening quote
// ”', got '<the value's first digit>'", reproduced on a minimal `SELECT 1 LIMIT {limit:UInt64}`
// over the native protocol (clickhouse-go AND the bare `clickhouse-client` CLI alike) but NOT
// over the HTTP interface — a collision between the parameter's NAME and the `LIMIT` keyword
// immediately preceding it, specific to the native protocol's parser. `limit_n` is
// TodaySinglePassClickHouseParams' own established name for the identical situation
// (today_single_pass_ch_sql.go) — followed here for the same reason, not reinvented.
//
// filterWhereSQL: the page's filters as a row predicate, exactly as eventPropertyKeysCHQuery
// takes it ("" when no filter is on), appended to this statement's own WHERE.
func eventPropertyValuesCHQuery(filterWhereSQL string) string {
	return `
	WITH
	  assumeNotNull(properties) AS properties_nn,
	  concat('"', {prop_key:String}, '":') AS prop_key_pattern,
	  JSONExtractKeysAndValuesRaw(properties_nn) AS top_level_pairs,
	  arrayFirstIndex(p -> p.1 = {prop_key:String}, top_level_pairs) AS target_pair_index,
	  arraySum(arrayMap(
	    i -> if(i < target_pair_index, countSubstrings(top_level_pairs[i].2, prop_key_pattern), 0),
	    arrayEnumerate(top_level_pairs)
	  )) AS preceding_false_matches,
	  arrayFold(
	    (acc, x) -> (
	      position(properties_nn, prop_key_pattern, acc.2),
	      position(properties_nn, prop_key_pattern, acc.2) + 1
	    ),
	    range(1::UInt64, preceding_false_matches + 2),
	    (0::UInt64, 1::UInt64)
	  ).1 AS top_level_value_start
	SELECT
	  CASE JSONType(properties, {prop_key:String})
	    WHEN 'Null' THEN NULL
	    WHEN 'String' THEN JSONExtractString(properties, {prop_key:String})
	    ELSE trim(simpleJSONExtractRaw(substring(properties_nn, top_level_value_start), {prop_key:String}))
	  END AS value,
	  count(*) AS cnt
	FROM pulse.events FINAL
	WHERE site_id = {site_id:UUID}
	  AND ` + chEventPropertiesBaseFilter() + `
	  AND event_name = {event_name:String}
	  AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
	  AND properties IS NOT NULL
	  AND JSONHas(properties, {prop_key:String})` + filterWhereSQL + `
	GROUP BY value
	-- Total order, identical to the Postgres leaf's ORDER BY count DESC, value COLLATE "C" NULLS LAST.
	ORDER BY cnt DESC, value ASC NULLS LAST
	LIMIT {limit_n:UInt64}
`
}

// GetEventPropertyKeysCH is GetEventPropertyKeys' ClickHouse arm (surface "event_properties"):
// distinct top-level property keys for eventName in [start, end], ranked by occurrence. Applies
// the SAME row-count guard every raw ClickHouse build must (checkRowGuard/ErrTooManyRows — this
// track's own NON-NEGOTIABLE) before running anything, waits for the CDC watermark to reach
// snapshotAt, and queries on the pool (c.db), never a pinned connection: this is one stateless
// SELECT with no TEMPORARY TABLE state to protect, the same reasoning LateRowCount's own doc
// comment gives for its identical choice.
//
// filterWhere/filterArgs are the compiled dashboard filter's row predicate ("" / nil when no
// filter is on), in chfilter.Compile's "?" convention, rewritten onto this statement's Named
// parameters by bindFilterPlaceholders as EventPropertyStatsCH below does. events are the page's
// event conditions (nil for none), spliced beside them (appendEventConditions), so an opened
// event's properties are counted among the same visitors as its row on the Events list. The row
// guard is narrowed by neither: it estimates every row of this event name in range, so under a
// filter it can only over-count, never let a larger scan through.
func (c *Client) GetEventPropertyKeysCH(ctx context.Context, siteID, eventName string, start, end time.Time, filterWhere string, filterArgs []any, events []database.EventCondition, snapshotAt time.Time, watermarkBudget time.Duration) (keys []*database.EventPropertyKey, err error) {
	defer func() { c.recordQueryAvailability(err) }()

	if err = c.checkEventRowGuard(ctx, siteID, eventName, start, end, snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	whereSQL, whereNamed := bindFilterPlaceholders(filterWhere, filterArgs, "epf")
	whereSQL, whereNamed = appendEventConditions(whereSQL, whereNamed, events, siteID, start, end)
	query := eventPropertyKeysCHQuery(whereSQL)
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}

	args := append([]any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("event_name", eventName),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()),
	}, whereNamed...)
	rows, queryErr := c.db.QueryContext(settingsCtx, query, args...)
	if queryErr != nil {
		err = fmt.Errorf("chdash: event property keys: %w", queryErr)
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var k database.EventPropertyKey
		if scanErr := rows.Scan(&k.Key, &k.Count); scanErr != nil {
			err = fmt.Errorf("chdash: event property keys: scan: %w", scanErr)
			return nil, err
		}
		keys = append(keys, &k)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		err = fmt.Errorf("chdash: event property keys: %w", rowsErr)
		return nil, err
	}
	return keys, nil
}

// GetEventPropertyValuesCH is GetEventPropertyValues' ClickHouse arm. See GetEventPropertyKeysCH's
// own doc comment for the shared shape; the two differences are the value's JSON-type-aware CASE
// (eventPropertyValuesCHQuery's own doc comment) and that a JSON-null property value scans to an
// empty Go string here, never an error: UNLIKE the Postgres leaf — whose
// `rows.Scan(&v.Value, ...)` scans directly into EventPropertyValue.Value, a bare (non-pointer)
// string, and therefore ERRORS outright on a real SQL NULL — this arm scans into sql.NullString
// first, so a JSON-null property value can never crash it. EventPropertyValue.Value has no way
// to represent "null" distinctly from "" at all (it is not *string), so mapping NULL to "" here
// is the same inherent limitation the Postgres leaf's own result type already carries, applied
// without panicking — a pre-existing gap in that type, not one this track introduces or is
// scoped to fix (plan §3 Track C names only GetEventPropertyKeys/Values' own leaves and
// callers).
//
// filterWhere/filterArgs and events: the page's filters, as GetEventPropertyKeysCH takes them.
func (c *Client) GetEventPropertyValuesCH(ctx context.Context, siteID, eventName, propKey string, start, end time.Time, filterWhere string, filterArgs []any, events []database.EventCondition, snapshotAt time.Time, watermarkBudget time.Duration, limit int) (values []*database.EventPropertyValue, err error) {
	defer func() { c.recordQueryAvailability(err) }()

	if err = c.checkEventRowGuard(ctx, siteID, eventName, start, end, snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	whereSQL, whereNamed := bindFilterPlaceholders(filterWhere, filterArgs, "epf")
	whereSQL, whereNamed = appendEventConditions(whereSQL, whereNamed, events, siteID, start, end)
	query := eventPropertyValuesCHQuery(whereSQL)
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}

	args := append([]any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("event_name", eventName),
		clickhouse.Named("prop_key", propKey),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()),
		clickhouse.Named("limit_n", uint64(limit)),
	}, whereNamed...)
	rows, queryErr := c.db.QueryContext(settingsCtx, query, args...)
	if queryErr != nil {
		err = fmt.Errorf("chdash: event property values: %w", queryErr)
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var v database.EventPropertyValue
		var value sql.NullString
		if scanErr := rows.Scan(&value, &v.Count); scanErr != nil {
			err = fmt.Errorf("chdash: event property values: scan: %w", scanErr)
			return nil, err
		}
		if value.Valid {
			v.Value = value.String
		}
		values = append(values, &v)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		err = fmt.Errorf("chdash: event property values: %w", rowsErr)
		return nil, err
	}
	return values, nil
}

// appendEventConditions splices the page's event conditions (database.EventConditionsCH) after a
// statement's bound filter fragment and adds their Named parameters: the property reads' half of the
// event filter (design an internal note §6.2).
// With no condition it returns its inputs unchanged, so an unfiltered statement keeps its text byte
// for byte. The conditions carry their own site and range (the statement's `start`/`end` are not
// the dashboard pass's `start_date`/`end_date`), so they need nothing from the statement.
func appendEventConditions(whereSQL string, named []any, events []database.EventCondition, siteID string, start, end time.Time) (string, []any) {
	if len(events) == 0 {
		return whereSQL, named
	}
	params := map[string]any{}
	whereSQL += database.EventConditionsCH(events, siteID, start, end, params)
	for k, v := range params {
		named = append(named, clickhouse.Named(k, v))
	}
	return whereSQL, named
}

// ─── PULSE-344 — the export's event_properties table on ClickHouse ────────────────────────────
//
// The member export's own leaf (database.Client.GetEventPropertyStats, stats_event_properties.go):
// every custom event's property keys and values at once, over the WHOLE requested range, with the
// dashboard's own filters (unstripped — an event_name filter narrows it). Unlike
// GetEventPropertyKeysCH/ValuesCH above, this has no event name to pin and no single property key
// to look up: it ranks every (event_name, prop_key, prop_value) triple the range contains, which
// is exactly the shape nothing on this surface needed before.
//
// 🔴 MEASURED (not assumed): this is why it is TWO statements, not one. `simpleJSONExtractRaw` —
// the byte-preserving extractor GetEventPropertyValuesCH's own false-match fix depends on
// (eventPropertyValuesCHQuery's header comment) — REQUIRES its key argument to be a query-plan
// CONSTANT (`Code: 44 ... Argument at index 1 for function simpleJSONExtractRaw must be constant`,
// reproduced directly against a per-row ARRAY-JOINed key). A bound query PARAMETER is constant by
// this definition (every existing call already relies on that); a value read off the row — the
// only way to visit "every key" in one pass — is not. The full-parsing alternative
// (JSONExtractRaw) DOES accept a per-row key, but re-serialises the value exactly the way that
// same header comment measured: a nested object's spacing is dropped and a decimal literal's
// trailing zero disappears (`1.50` -> `1.5`), which would make this statement DISAGREE with the
// Postgres leaf's own `jsonb_each_text`-derived text, not merely format it differently.
//
// The fix: discover the range's own (small, closed) set of top-level keys first
// (eventPropertyStatsKeysCHQuery, one scan, ARRAY JOIN JSONExtractKeys — the Track C keys
// statement's own shape, generalised past one event name), then read the range ONCE MORE with one
// pair of columns PER DISCOVERED KEY, each keyed by its OWN bound parameter
// (eventPropertyKeyExprs) — so every value is still decoded by the exact byte-preserving,
// false-match-corrected expression eventPropertyValuesCHQuery already proved correct, just N
// times over N *constant* keys in one row, rather than once over a key that varies per row. An
// `ARRAY JOIN` over the per-row tuple `({key}, value, has)` array, filtered to the keys this row
// actually HAS, then unpivots those N columns back into one row per (event, key, value) pair —
// the same row shape the Postgres leaf's `jsonb_each_text` produces directly. Two full scans of
// the range (one cheap aggregate, one wider SELECT), never N — the table is read exactly twice
// regardless of how many keys it holds, which is the whole point of pre-discovering them instead
// of a UNION ALL with one branch per key.
//
// eventPropertyStatsMaxKeys bounds the second scan's own column/tuple count: past it, the
// generated SQL text and the per-row CPU cost of N JSON lookups both grow without the usual
// closed-vocabulary assumption holding, and EventPropertyStatsCH refuses outright rather than
// silently covering only the first N keys of a range that has more — database.RouteRead's normal
// fallback then serves the Postgres leaf, which has no such limit. Observed property-key
// vocabularies are a handful per site; 64 is headroom over that, not a tuned product ceiling.
const eventPropertyStatsMaxKeys = 64

// errTooManyEventPropertyKeysCH is EventPropertyStatsCH's own refusal when the range's distinct
// top-level key count exceeds eventPropertyStatsMaxKeys — a clean, counted (database.RouteRead's
// fallback_ok/fallback_error) refusal, never a silently partial key set.
var errTooManyEventPropertyKeysCH = errors.New("chdash: event property stats: more distinct top-level keys in range than eventPropertyStatsMaxKeys")

// eventPropertyStatsKeysCHQuery is eventPropertyKeysCHQuery's own shape (ARRAY JOIN
// JSONExtractKeys, same base filter) generalised past one event_name: every custom event's
// top-level keys in [start, end], under filterWhereSQL (bindFilterPlaceholders' own Named
// rewrite of the compiled dashboard filter, "" when unfiltered — the SAME fragment the second
// scan splices in, so a filtered discovery can never disagree with a filtered extraction about
// which keys exist). limit_n is eventPropertyStatsMaxKeys+1, the same "+1 to detect overflow
// without a second count" shape this codebase uses throughout (e.g. site_export.go's
// customEventCounts).
func eventPropertyStatsKeysCHQuery(filterWhereSQL string) string {
	return `
		SELECT key
		FROM (
			SELECT properties
			FROM pulse.events FINAL
			WHERE site_id = {site_id:UUID}
			  AND ` + chEventPropertiesBaseFilter() + `
			  AND event_name != 'pageview'
			  AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
			  AND properties IS NOT NULL AND properties != '{}'
			  AND JSONType(assumeNotNull(properties)) = 'Object'` + filterWhereSQL + `
		)
		ARRAY JOIN JSONExtractKeys(assumeNotNull(properties)) AS key
		GROUP BY key
		ORDER BY key ASC
		LIMIT {limit_n:UInt64}
	`
}

// eventPropertyKeyExprs returns, for a bound key parameter name keyParam (e.g. "pk0" binds
// {pk0:String}), the "this row's properties has this key" boolean and the key's own value-text
// expression. The value expression is eventPropertyValuesCHQuery's exact CASE (JSONType dispatch;
// String unescaped via JSONExtractString; anything else the false-match-corrected
// simpleJSONExtractRaw scan — this file's own header comment has the full derivation), repeated
// here rather than shared by name because that query additionally wraps its CASE in
// `WHERE JSONHas(...)`, folding "key absent" and "key present with a JSON null value" into the
// same outcome (right for a single known key's `->>`-style lookup; wrong here, where "absent"
// must drop the row entirely while "null" must keep it with a NULL value — exactly what the
// caller's own `has` column, kept separate, is for).
func eventPropertyKeyExprs(keyParam string) (hasExpr, valueExpr string) {
	k := fmt.Sprintf("{%s:String}", keyParam)
	pattern := fmt.Sprintf(`concat('"', %s, '":')`, k)
	pairs := `JSONExtractKeysAndValuesRaw(assumeNotNull(properties))`
	target := fmt.Sprintf(`arrayFirstIndex(p -> p.1 = %s, %s)`, k, pairs)
	falseMatches := fmt.Sprintf(`arraySum(arrayMap(i -> if(i < %s, countSubstrings((%s)[i].2, %s), 0), arrayEnumerate(%s)))`,
		target, pairs, pattern, pairs)
	start := fmt.Sprintf(`arrayFold((acc, x) -> (position(assumeNotNull(properties), %[1]s, acc.2), position(assumeNotNull(properties), %[1]s, acc.2) + 1), range(1::UInt64, %[2]s + 2), (0::UInt64, 1::UInt64)).1`,
		pattern, falseMatches)
	hasExpr = fmt.Sprintf(`JSONHas(assumeNotNull(properties), %s)`, k)
	valueExpr = fmt.Sprintf(`CASE JSONType(assumeNotNull(properties), %[1]s)
		WHEN 'Null' THEN NULL
		WHEN 'String' THEN toNullable(JSONExtractString(assumeNotNull(properties), %[1]s))
		ELSE toNullable(trim(simpleJSONExtractRaw(substring(assumeNotNull(properties), %[2]s), %[1]s)))
	END`, k, start)
	return hasExpr, valueExpr
}

// eventPropertyStatsExtractCHQuery builds the second scan for exactly the keys discovered by
// eventPropertyStatsKeysCHQuery: one has/value column pair per key (eventPropertyKeyExprs), an
// ARRAY JOIN over the per-row tuple array — `arrayFilter` drops every key this row does not have
// before the join, so a row with none of the discovered keys (impossible by construction, since
// every key came FROM this same population, but kept for a filtered re-run that narrows which
// rows qualify) contributes no output row at all, the same "row contributes nothing when its
// array is empty" rule the mock in this file's header comment measured directly — then the SAME
// per_session/final aggregation shape GetEventPropertyStats' own Postgres leaf uses: vkey is
// `coalesce(min(visitor_id), session_id)` grouped by (event_name, prop_key, prop_value,
// session_id) exactly as that leaf's `per_session` CTE groups, so a session's run of identical
// (event, key, value) rows collapses to one `cnt` before the outer COUNT(DISTINCT vkey)-equivalent
// `uniqExact(vkey)` ever sees it — the same reason GetGoalCounts' sibling statement
// (today_single_pass_ch_sql.go's `g_out`) groups by session first. ORDER BY carries COLLATE "C"'s
// own ClickHouse equivalent (a bare String already compares by bytes — GetEventPropertyKeys'
// OWN header comment names the exact production incident this avoids: "the ClickHouse shadow
// measured swapped tied rows" — stats_event_properties.go's Postgres leaf now orders the same way,
// see its own updated comment).
func eventPropertyStatsExtractCHQuery(keys []string, filterWhereSQL string) string {
	cols := make([]string, 0, len(keys)*2)
	tuples := make([]string, 0, len(keys))
	for i := range keys {
		pk := fmt.Sprintf("pk%d", i)
		has, val := eventPropertyKeyExprs(pk)
		cols = append(cols, fmt.Sprintf("%s AS has%d", has, i))
		cols = append(cols, fmt.Sprintf("%s AS v%d", val, i))
		tuples = append(tuples, fmt.Sprintf("({%s:String}, v%d, has%d)", pk, i, i))
	}
	return `
		WITH per_session AS (
			SELECT event_name, kv.1 AS prop_key, kv.2 AS prop_value, session_id,
				coalesce(min(visitor_id), session_id) AS vkey, count(*) AS cnt
			FROM (
				SELECT event_name, session_id, visitor_id,
					` + strings.Join(cols, ",\n\t\t\t\t\t") + `
				FROM pulse.events FINAL
				WHERE site_id = {site_id:UUID}
				  AND ` + chEventPropertiesBaseFilter() + `
				  AND event_name != 'pageview'
				  AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
				  AND properties IS NOT NULL AND properties != '{}'
				  AND JSONType(assumeNotNull(properties)) = 'Object'` + filterWhereSQL + `
			)
			ARRAY JOIN arrayFilter(x -> x.3, [` + strings.Join(tuples, ", ") + `]) AS kv
			GROUP BY event_name, prop_key, prop_value, session_id
		)
		SELECT event_name, prop_key, prop_value, sum(cnt) AS cnt, uniqExact(vkey) AS visitors
		FROM per_session
		GROUP BY event_name, prop_key, prop_value
		ORDER BY cnt DESC, visitors DESC, event_name ASC, prop_key ASC, prop_value ASC NULLS LAST
		LIMIT {limit_n:UInt64}
	`
}

// EventPropertyStatsCH is GetEventPropertyStats' ClickHouse arm (surface "export", PULSE-344):
// the member export's event_properties table. filterWhere/filterArgs are the compiled dashboard
// filter's row predicate ("" / nil unfiltered) — chfilter.Compile's own "?" convention, rewritten
// onto this statement's Named parameters by bindFilterPlaceholders exactly as FunnelDayStatsCH's
// identical parameters are (that function's own doc comment has the mixed-params reasoning).
// Guarded like every raw ClickHouse read here: checkRowGuard (watermark + the estimated-row-count
// cap) runs once, before either scan, bounding both by the SAME [site, range] cost estimate —
// neither scan reads outside that population, so one guard call covers them both, the same
// reasoning GetEventPropertyKeysCH/ValuesCH already apply to their own single scan.
//
// Returns an EMPTY, never nil, slice when the range holds no custom-event property at all —
// GetEventPropertyStats' own Postgres leaf initialises `stats := []*EventPropertyStat{}` before
// its loop, so a nil here would be a real behaviour difference an export's JSON/empty-table
// rendering could see, not merely a Go idiom.
func (c *Client) EventPropertyStatsCH(ctx context.Context, siteID string, start, end time.Time, limit int, filterWhere string, filterArgs []any, events []database.EventCondition, snapshotAt time.Time, watermarkBudget time.Duration) (stats []*database.EventPropertyStat, err error) {
	defer func() { c.recordQueryAvailability(err) }()

	if err = c.checkEventRowGuard(ctx, siteID, "", start, end, snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}

	whereSQL, whereNamed := bindFilterPlaceholders(filterWhere, filterArgs, "epf")
	// The page's event conditions (nil for none) beside the filter fragment, in both statements, as the
	// property keys and values reads take them (appendEventConditions).
	whereSQL, whereNamed = appendEventConditions(whereSQL, whereNamed, events, siteID, start, end)

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	execSecs := chMaxExecutionTimeSeconds(ctx)

	keysQuery := eventPropertyStatsKeysCHQuery(whereSQL)
	if execSecs > 0 {
		keysQuery = appendMaxExecutionTime(keysQuery, execSecs)
	}
	keyArgs := append([]any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()),
		clickhouse.Named("limit_n", uint64(eventPropertyStatsMaxKeys+1)),
	}, whereNamed...)
	keyRows, queryErr := c.db.QueryContext(settingsCtx, keysQuery, keyArgs...)
	if queryErr != nil {
		err = fmt.Errorf("chdash: event property stats: discover keys: %w", queryErr)
		return nil, err
	}
	var keys []string
	for keyRows.Next() {
		var k string
		if scanErr := keyRows.Scan(&k); scanErr != nil {
			keyRows.Close()
			err = fmt.Errorf("chdash: event property stats: discover keys: scan: %w", scanErr)
			return nil, err
		}
		keys = append(keys, k)
	}
	rowsErr := keyRows.Err()
	keyRows.Close()
	if rowsErr != nil {
		err = fmt.Errorf("chdash: event property stats: discover keys: %w", rowsErr)
		return nil, err
	}
	if len(keys) > eventPropertyStatsMaxKeys {
		err = fmt.Errorf("chdash: event property stats: %d distinct keys in range: %w", len(keys), errTooManyEventPropertyKeysCH)
		return nil, err
	}
	stats = []*database.EventPropertyStat{}
	if len(keys) == 0 {
		return stats, nil
	}

	extractQuery := eventPropertyStatsExtractCHQuery(keys, whereSQL)
	if execSecs > 0 {
		extractQuery = appendMaxExecutionTime(extractQuery, execSecs)
	}
	extractArgs := append([]any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()),
		clickhouse.Named("limit_n", uint64(limit)),
	}, whereNamed...)
	for i, k := range keys {
		extractArgs = append(extractArgs, clickhouse.Named(fmt.Sprintf("pk%d", i), k))
	}
	rows, queryErr := c.db.QueryContext(settingsCtx, extractQuery, extractArgs...)
	if queryErr != nil {
		err = fmt.Errorf("chdash: event property stats: %w", queryErr)
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var s database.EventPropertyStat
		var value sql.NullString
		if scanErr := rows.Scan(&s.EventName, &s.Property, &value, &s.Count, &s.Visitors); scanErr != nil {
			err = fmt.Errorf("chdash: event property stats: scan: %w", scanErr)
			return nil, err
		}
		if value.Valid {
			v := value.String
			s.Value = &v
		}
		stats = append(stats, &s)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		err = fmt.Errorf("chdash: event property stats: %w", rowsErr)
		return nil, err
	}
	return stats, nil
}

// estimateEventRowCountQuery is the event-property surface's own row-count estimate (PUL-16): the
// rows its statements actually read, i.e. the ONE custom event asked about ({event_name} set), or
// every custom event for the export's stats ({event_name} empty: event_name != 'pageview'). The
// shared estimateRowCountQuery counts the site's WHOLE traffic in range, so a busy site was
// refused a drill-down into a rare event while the Postgres fallback hid it; with no fallback that
// refusal became an error for a cheap query. Like estimateRowCountQuery: no FINAL and none of the
// _deleted / excluded / verdict guards, so it can only over-count.
const estimateEventRowCountQuery = `SELECT count() FROM pulse.events
	WHERE site_id = {site_id:UUID} AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
		AND if({event_name:String} = '', event_name != 'pageview', event_name = {event_name:String})`

// checkEventRowGuard is checkRowGuard with the estimate scoped to eventName (see
// estimateEventRowCountQuery): the same watermark wait, cap and ErrTooManyRows.
func (c *Client) checkEventRowGuard(ctx context.Context, siteID, eventName string, start, end, snapshotAt time.Time, watermarkBudget time.Duration) error {
	waitAt := snapshotAt
	if end.Before(waitAt) {
		waitAt = end
	}
	what := "for event " + strconv.Quote(eventName)
	if eventName == "" {
		what = "for custom events"
	}
	return c.checkRowGuardWith(ctx, siteID, waitAt, watermarkBudget, what, func(ctx context.Context) (int64, error) {
		driverCtx, cancel := clampedExecutionCtx(ctx)
		defer cancel()
		settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
		query := estimateEventRowCountQuery
		if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
			query = appendMaxExecutionTime(query, secs)
		}
		var n int64
		if err := c.db.QueryRowContext(settingsCtx, query,
			clickhouse.Named("site_id", siteID),
			clickhouse.Named("start", start.UTC()),
			clickhouse.Named("end", end.UTC()),
			clickhouse.Named("event_name", eventName)).Scan(&n); err != nil {
			return 0, fmt.Errorf("chdash: estimate event row count: %w", err)
		}
		return n, nil
	})
}
