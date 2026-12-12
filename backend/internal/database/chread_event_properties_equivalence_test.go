package database_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-236 Track C — event properties on ClickHouse (plan §3 Track C, issue #970).
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// GetEventPropertyKeysCH/GetEventPropertyValuesCH's own equivalence suite, against the forced-raw
// Postgres oracle (GetEventPropertyKeys/GetEventPropertyValues, stats.go:2188/2219 — neither reads
// a rollup or daily_stats; both are always raw). Reuses RunCHReadEquivalence/CHReadEquivalenceCase
// (Track F3's own reusable harness, chread_equivalence_harness_test.go) rather than hand-writing a
// second comparison function, and chreadGuardClauses (same file) for the mutation-check probe
// below — the SAME two per-row guards (excluded, cerberus_verdict_id IS NULL) GetEventPropertyKeys/
// GetEventPropertyValues already apply on the Postgres side.
//
// 🔴 _deleted=0/FINAL are deliberately NOT re-mutation-tested here. Both guards are properties of
// the `pulse.events` TABLE'S OWN ENGINE (ReplacingMergeTree(_version, _deleted), schema.sql),
// identical for every statement that reads it — chread_equivalence_harness_test.go's own
// "deleted_equals_zero"/"final" subtests already measured, against this exact engine, that FINAL
// alone already elides a tombstoned row (making the explicit _deleted=0 clause defensive, not
// independently load-bearing) and that omitting FINAL lets two physical versions of one logical
// row double-count. Re-deriving that same engine-level measurement per surface would prove nothing
// new; this suite's own mutation tests below cover what IS specific to these two statements:
// excluded/cerberus_verdict_id (re-confirmed on THIS query text, not assumed from the dashboard's)
// and the NULL-properties/JSON-null-value safety this surface is the first to need at all.

// chreadPropSeedEvent seeds one event of eventName carrying propsJSON as its properties (cast to
// jsonb at insert time, so an invalid literal fails loudly at seed time rather than silently
// becoming something else). Unlike rrSeedEvent (rollup_reader_equivalence_test.go), which has no
// properties field at all — no existing fixture in this package needed one before this track —
// this is a deliberately minimal, standalone insert: Track C's two leaves read nothing but
// site_id/event_name/timestamp/excluded/cerberus_verdict_id/properties, so nothing else here
// needs to vary.
func chreadPropSeedEvent(t *testing.T, c *database.Client, siteID, eventName, sessionID string, ts time.Time, propsJSON string) string {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded, properties)
		VALUES ($1, $2, $3, $4, '/', 'desktop', $5, false, $6::jsonb)
	`, id, siteID, sessionID, eventName, ts, propsJSON)
	if err != nil {
		t.Fatalf("chreadPropSeedEvent: %v", err)
	}
	return id
}

// ─── Keys equivalence (A9, GetEventPropertyKeys) ───────────────────────────────────────────────

func chreadEventPropertyKeysCase(name string, day time.Time, eventName string, seed func(t *testing.T, c *database.Client, siteID string)) CHReadEquivalenceCase[[]*database.EventPropertyKey] {
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)
	return CHReadEquivalenceCase[[]*database.EventPropertyKey]{
		Name: name,
		Seed: seed,
		BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.EventPropertyKey {
			keys, err := c.GetEventPropertyKeys(ctx, siteID, eventName, start, end, nil)
			if err != nil {
				t.Fatalf("GetEventPropertyKeys: %v", err)
			}
			return keys
		},
		BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.EventPropertyKey {
			keys, err := cc.GetEventPropertyKeysCH(ctx, siteID, eventName, start, end, "", nil, nil, time.Now(), time.Second)
			if err != nil {
				t.Fatalf("GetEventPropertyKeysCH: %v", err)
			}
			return keys
		},
	}
}

// TestCHEventPropertyKeysEquivalence proves GetEventPropertyKeysCH against GetEventPropertyKeys'
// own forced-raw oracle (it is always raw — there is no rollup for this leaf) across the shapes
// §3 Track C's own exactness-test list names: a ranked, tie-free basic case; the empty-object
// '{}' exclusion; and excluded/convicted rows mixed in with rows that must survive.
func TestCHEventPropertyKeysEquivalence(t *testing.T) {
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.EventPropertyKey]{
		// Strictly decreasing counts (delta=4, alpha=3, bravo=2, charlie=1) so ORDER BY count DESC
		// is unambiguous on both engines — a tie at the cut-off is the plan's own documented,
		// accepted, cross-engine collation divergence (§4.2.6), not something this case exists to
		// exercise.
		chreadEventPropertyKeysCase("BasicRanking", bruDate(2026, time.October, 26), "signup",
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 26)
				for i := 0; i < 4; i++ {
					chreadPropSeedEvent(t, c, siteID, "signup", fmt.Sprintf("basic-delta-%d", i), day.Add(time.Duration(i)*time.Hour), `{"delta":1}`)
				}
				for i := 0; i < 3; i++ {
					chreadPropSeedEvent(t, c, siteID, "signup", fmt.Sprintf("basic-alpha-%d", i), day.Add(time.Duration(i)*time.Hour+time.Minute), `{"alpha":1}`)
				}
				for i := 0; i < 2; i++ {
					chreadPropSeedEvent(t, c, siteID, "signup", fmt.Sprintf("basic-bravo-%d", i), day.Add(time.Duration(i)*time.Hour+2*time.Minute), `{"bravo":1}`)
				}
				chreadPropSeedEvent(t, c, siteID, "signup", "basic-charlie-0", day.Add(3*time.Minute), `{"charlie":1}`)
				// A different event name with its own key: proves the event_name filter, via the
				// comparison itself — if either engine's statement forgot it, "zzz" would appear.
				chreadPropSeedEvent(t, c, siteID, "purchase", "basic-other-event", day.Add(4*time.Minute), `{"zzz":1}`)
			}),

		// A row whose properties is the literal empty object contributes NOTHING — the same
		// "jsonb_object_keys/JSONExtractKeys of an empty object yields zero rows" the plan's own
		// `properties != '{}'` guard describes.
		chreadEventPropertyKeysCase("EmptyObjectContributesNoKeys", bruDate(2026, time.October, 27), "signup",
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 27)
				chreadPropSeedEvent(t, c, siteID, "signup", "empty-keep", day.Add(9*time.Hour), `{"real":1}`)
				chreadPropSeedEvent(t, c, siteID, "signup", "empty-drop", day.Add(10*time.Hour), `{}`)
			}),

		// Ties at the LIMIT 50 cut-off: 60 keys, every one seen exactly twice, so the whole ranking
		// is ties and which 50 survive is decided by the tie-break alone. Both engines must return
		// the same 50 keys in the same order (byte order: upper case sorts before lower case,
		// digits before letters), the shadow-measured production mismatch of 04-10-2026.
		chreadEventPropertyKeysCase("TiesAtTheLimitBreakIdentically", bruDate(2026, time.October, 29), "signup",
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 29)
				names := []string{"Zeta", "alpha", "Alpha", "beta", "9lives", "_under", "émile", "Émile"}
				for i := 0; i < 52; i++ {
					names = append(names, fmt.Sprintf("k%02d", i))
				}
				for i, k := range names {
					for j := 0; j < 2; j++ {
						chreadPropSeedEvent(t, c, siteID, "signup", fmt.Sprintf("tie-%d-%d", i, j), day.Add(time.Duration(i*2+j)*time.Minute), fmt.Sprintf(`{%q:1}`, k))
					}
				}
			}),

		// Excluded/convicted rows' keys must never be counted — GetEventPropertyKeysCH's own
		// guards, re-confirmed on THIS statement rather than assumed from the dashboard's.
		chreadEventPropertyKeysCase("ExcludedAndConvictedRowsNeverCount", bruDate(2026, time.October, 28), "signup",
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 28)
				// Strictly decreasing counts (keep=3, keep2=2, keep3=1) — a tie here is the plan's
				// own accepted cross-engine ordering divergence (§4.2.6), not this case's concern.
				for i := 0; i < 3; i++ {
					chreadPropSeedEvent(t, c, siteID, "signup", fmt.Sprintf("guard-keep-%d", i), day.Add(time.Duration(i)*time.Minute), `{"keep":1}`)
				}
				for i := 0; i < 2; i++ {
					chreadPropSeedEvent(t, c, siteID, "signup", fmt.Sprintf("guard-keep2-%d", i), day.Add(time.Duration(i)*time.Minute+time.Hour), `{"keep2":1}`)
				}
				chreadPropSeedEvent(t, c, siteID, "signup", "guard-keep3-0", day.Add(2*time.Hour), `{"keep3":1}`)
				excludedID := chreadPropSeedEvent(t, c, siteID, "signup", "guard-excl", day.Add(10*time.Hour), `{"excludedkey":1}`)
				mustMarkExcluded(t, c, excludedID)
				convictedID := chreadPropSeedEvent(t, c, siteID, "signup", "guard-conv", day.Add(11*time.Hour), `{"convictedkey":1}`)
				mustMarkConvicted(t, c, siteID, "guard-conv", convictedID)
			}),
	})
}

// ─── Values equivalence (A8, GetEventPropertyValues) ──────────────────────────────────────────

func chreadEventPropertyValuesCase(name string, day time.Time, eventName, propKey string, limit int, seed func(t *testing.T, c *database.Client, siteID string)) CHReadEquivalenceCase[[]*database.EventPropertyValue] {
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)
	return CHReadEquivalenceCase[[]*database.EventPropertyValue]{
		Name: name,
		Seed: seed,
		BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.EventPropertyValue {
			values, err := c.GetEventPropertyValues(ctx, siteID, eventName, propKey, start, end, limit, nil)
			if err != nil {
				t.Fatalf("GetEventPropertyValues: %v", err)
			}
			return values
		},
		BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.EventPropertyValue {
			values, err := cc.GetEventPropertyValuesCH(ctx, siteID, eventName, propKey, start, end, "", nil, nil, time.Now(), time.Second, limit)
			if err != nil {
				t.Fatalf("GetEventPropertyValuesCH: %v", err)
			}
			return values
		},
	}
}

// chreadPropValues seeds n events, one property key -> jsonValue (already valid JSON text — a
// number, "true"/"false", a quoted string, an array or object), one minute apart starting at
// day — so each case below reads as "this many of THIS JSON value" rather than a hand-built
// properties literal repeated at every call site.
func chreadPropValues(t *testing.T, c *database.Client, siteID, eventName, propKey string, day time.Time, jsonValue string, n int, namePrefix string) {
	t.Helper()
	for i := 0; i < n; i++ {
		props := fmt.Sprintf(`{%q:%s}`, propKey, jsonValue)
		chreadPropSeedEvent(t, c, siteID, eventName, fmt.Sprintf("%s-%d", namePrefix, i), day.Add(time.Duration(i)*time.Minute), props)
	}
}

// TestCHEventPropertyValuesEquivalence proves GetEventPropertyValuesCH against
// GetEventPropertyValues' own oracle across §3 Track C's own adversarial-value list: numbers,
// booleans, nested objects, arrays, unicode, quotes and backslashes, and a very long string.
//
// 🔴 A JSON-literal-null VALUE is deliberately NOT a case here. Measured, not assumed: the
// Postgres oracle's own `rows.Scan(&v.Value, &v.Count)` scans directly into
// EventPropertyValue.Value, a bare (non-pointer, non-sql.NullString) string — a real SQL NULL
// (which `properties->>key` produces for a JSON-null value) makes THAT Scan call error outright,
// failing GetEventPropertyValues for the WHOLE batch, not just that one row. There is therefore
// no correct oracle ANSWER to compare against for this input — a pre-existing gap in that
// leaf/type, out of this track's own scope (plan §3 Track C names only
// GetEventPropertyKeys/Values' own leaves and callers, not a fix to EventPropertyValue's shape).
// TestCHEventPropertiesJSONNullValueMapsToEmptyStringWithoutCrashing below pins
// GetEventPropertyValuesCH's own (deliberately more permissive) behaviour directly, with no
// Postgres oracle call in the loop to crash.
func TestCHEventPropertyValuesEquivalence(t *testing.T) {
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.EventPropertyValue]{
		// Ties at the limit for values: twelve values with equal counts and a limit of 5, so the
		// tie-break alone decides which five come back (byte order, NULL last), identically on
		// both engines.
		chreadEventPropertyValuesCase("TiesAtTheLimitBreakIdentically", bruDate(2026, time.October, 30), "signup", "plan", 5,
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 30)
				for i, v := range []string{`"pro"`, `"Pro"`, `"basic"`, `"Basic"`, `"10"`, `"9"`, `"z"`, `"é"`, `"É"`, `"_x"`, `" lead"`, `"enterprise"`} {
					chreadPropValues(t, c, siteID, "signup", "plan", day.Add(time.Duration(i)*time.Minute), v, 2, fmt.Sprintf("tieval-%d", i))
				}
			}),

		chreadEventPropertyValuesCase("AdversarialValueShapes", bruDate(2026, time.October, 29), "signup", "data", 20,
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 29)
				// Strictly decreasing counts (6..1) so ORDER BY count DESC is unambiguous on both
				// engines — ties at a cut-off are the plan's own accepted cross-engine divergence
				// (§4.2.6), not this case's concern.
				chreadPropValues(t, c, siteID, "signup", "data", day, `"hello"`, 6, "adv-string")
				chreadPropValues(t, c, siteID, "signup", "data", day, `42`, 5, "adv-number")
				chreadPropValues(t, c, siteID, "signup", "data", day, `true`, 4, "adv-bool")
				chreadPropValues(t, c, siteID, "signup", "data", day, `[1,2,3]`, 3, "adv-array")
				chreadPropValues(t, c, siteID, "signup", "data", day, `{"nested":"obj"}`, 2, "adv-object")
				chreadPropValues(t, c, siteID, "signup", "data", day, `3.14`, 1, "adv-float")
			}),

		chreadEventPropertyValuesCase("UnicodeQuotesAndBackslashes", bruDate(2026, time.October, 30), "signup", "weird", 20,
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 30)
				chreadPropValues(t, c, siteID, "signup", "weird", day, `"café™ 日本語"`, 3, "weird-unicode")
				chreadPropValues(t, c, siteID, "signup", "weird", day, `"quo\"te"`, 2, "weird-quote")
				chreadPropValues(t, c, siteID, "signup", "weird", day, `"back\\slash"`, 1, "weird-backslash")
			}),

		// A very long string value — proves JSONExtractString/->> agree past any small fixed
		// buffer either engine's JSON parser might otherwise apply.
		chreadEventPropertyValuesCase("VeryLongStringValue", bruDate(2026, time.October, 31), "signup", "bio", 20,
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 31)
				long := make([]byte, 4000)
				for i := range long {
					long[i] = 'a' + byte(i%26)
				}
				chreadPropValues(t, c, siteID, "signup", "bio", day, fmt.Sprintf("%q", string(long)), 2, "long-a")
				chreadPropValues(t, c, siteID, "signup", "bio", day, `"short"`, 1, "long-b")
			}),

		// 🔴 PULSE-236 Track C fix-round: a sibling TOP-LEVEL property whose own value is a
		// nested object/array containing a key of the SAME NAME as the one being looked up.
		// `chreadPropValues` above always seeds exactly one top-level key, so it could never
		// reach this — every row here carries at least two. The sibling key ("a", "z") is
		// chosen shorter than the target ("id") so it sorts BEFORE it in jsonb's own
		// (length-then-byte) key order and its own canonical rendering is what gets mirrored —
		// the ordering a textual/positional scan (simpleJSONExtractRaw, unqualified by nesting
		// depth) can be fooled by, which is exactly the bug this case exists to pin. Verified
		// directly against the oracle before writing this case (not assumed): Postgres renders
		// `{"a":{"id":5},"id":10}` as `{"a": {"id": 5}, "id": 10}` and
		// `properties->>'id'` returns `10`, never the nested `5`.
		chreadEventPropertyValuesCase("KeyCollisionInNestedSiblingValue", bruDate(2026, time.October, 22), "signup", "id", 20,
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 22)
				// Strictly decreasing counts (3/2/1) so ORDER BY count DESC is unambiguous —
				// ties at a cut-off are the plan's own accepted cross-engine divergence
				// (§4.2.6), not this case's concern. Each row's own `id` value differs (10/20/30)
				// so GROUP BY value keeps the three apart.
				for i := 0; i < 3; i++ {
					chreadPropSeedEvent(t, c, siteID, "signup", fmt.Sprintf("coll-ten-%d", i), day.Add(time.Duration(i)*time.Minute), `{"a":{"id":5},"id":10}`)
				}
				for i := 0; i < 2; i++ {
					chreadPropSeedEvent(t, c, siteID, "signup", fmt.Sprintf("coll-twenty-%d", i), day.Add(time.Duration(i)*time.Minute+time.Hour), `{"a":{"id":5},"id":20}`)
				}
				// Three top-level keys (two colliding siblings ahead of the target, one of
				// them an ARRAY of objects rather than a bare object) and a target value that
				// is itself an object — proving the fix's "preceding false matches" count
				// isn't accidentally right only for a single preceding sibling, and that a
				// collision inside the target's OWN value (after it, never counted as
				// "preceding") does not perturb the result either.
				chreadPropSeedEvent(t, c, siteID, "signup", "coll-thirty", day.Add(2*time.Hour), `{"a":{"id":5},"z":[{"id":1},{"id":2}],"id":{"id":30}}`)
			}),

		// Excluded/convicted rows' values must never be counted — same shape as the keys suite's
		// own equivalent case, for this statement's own guards.
		chreadEventPropertyValuesCase("ExcludedAndConvictedRowsNeverCount", bruDate(2026, time.October, 15), "signup", "plan", 20,
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 15)
				chreadPropSeedEvent(t, c, siteID, "signup", "vguard-keep", day.Add(9*time.Hour), `{"plan":"pro"}`)
				excludedID := chreadPropSeedEvent(t, c, siteID, "signup", "vguard-excl", day.Add(10*time.Hour), `{"plan":"enterprise"}`)
				mustMarkExcluded(t, c, excludedID)
				convictedID := chreadPropSeedEvent(t, c, siteID, "signup", "vguard-conv", day.Add(11*time.Hour), `{"plan":"free"}`)
				mustMarkConvicted(t, c, siteID, "vguard-conv", convictedID)
			}),
	})
}

// ─── NULL-safety: this track's own new surface-specific behaviour, pinned directly ────────────

// TestCHEventPropertiesNullPropertiesRowIsSkippedNotErrored proves a row whose `properties`
// column is a real SQL/ClickHouse NULL (not the usual '{}' default — e.g. a pre-039-migration
// legacy row, or an explicit NULL write) contributes nothing to either statement and, just as
// importantly, does not make either one ERROR: `properties IS NOT NULL` in both
// eventPropertyKeysCHQuery/eventPropertyValuesCHQuery exists for exactly this row shape.
func TestCHEventPropertiesNullPropertiesRowIsSkippedNotErrored(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	day := bruDate(2026, time.October, 16)

	id := chreadPropSeedEvent(t, c, siteID, "signup", "nullprops-s", day.Add(9*time.Hour), `{"k":"v"}`)
	if _, err := c.DB().Exec(`UPDATE events SET properties = NULL WHERE id = $1`, id); err != nil {
		t.Fatalf("set properties null: %v", err)
	}

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)
	cc := chClient(t)

	start, end := day, bruDate(2026, time.October, 17).Add(-time.Microsecond)

	keys, err := cc.GetEventPropertyKeysCH(ctx, siteID, "signup", start, end, "", nil, nil, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetEventPropertyKeysCH: %v", err)
	}
	if len(keys) != 0 {
		t.Errorf("GetEventPropertyKeysCH: got %d keys for a NULL-properties row, want 0: %+v", len(keys), keys)
	}

	values, err := cc.GetEventPropertyValuesCH(ctx, siteID, "signup", "k", start, end, "", nil, nil, time.Now(), time.Second, 20)
	if err != nil {
		t.Fatalf("GetEventPropertyValuesCH: %v", err)
	}
	if len(values) != 0 {
		t.Errorf("GetEventPropertyValuesCH: got %d values for a NULL-properties row, want 0: %+v", len(values), values)
	}

	// The Postgres leaves agree a NULL-properties row contributes nothing (unlike the JSON-null
	// VALUE case below, a NULL `properties` column itself never reaches EventPropertyValue.Value
	// at all — jsonb_object_keys/->> on a NULL properties column return no rows before any Scan
	// happens), so this is a genuine equivalence, checked directly rather than through the harness.
	pgKeys, err := c.GetEventPropertyKeys(ctx, siteID, "signup", start, end, nil)
	if err != nil {
		t.Fatalf("GetEventPropertyKeys: %v", err)
	}
	if len(pgKeys) != 0 {
		t.Fatalf("GetEventPropertyKeys: got %d keys for a NULL-properties row, want 0 (the fixture, not the ClickHouse arm, would be broken): %+v", len(pgKeys), pgKeys)
	}
}

// TestCHEventPropertiesJSONNullValueMapsToEmptyStringWithoutCrashing pins
// GetEventPropertyValuesCH's own behaviour on a JSON-null property VALUE (`{"plan": null}`,
// distinct from a NULL `properties` column above) directly — see
// TestCHEventPropertyValuesEquivalence's own doc comment for why this is not in the equivalence
// harness: the Postgres oracle itself errors on this input, so there is no oracle answer to
// compare against.
func TestCHEventPropertiesJSONNullValueMapsToEmptyStringWithoutCrashing(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	day := bruDate(2026, time.October, 18)
	chreadPropSeedEvent(t, c, siteID, "signup", "nullval-s", day.Add(9*time.Hour), `{"plan":null}`)

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)
	cc := chClient(t)

	start, end := day, bruDate(2026, time.October, 19).Add(-time.Microsecond)

	if _, err := c.GetEventPropertyValues(ctx, siteID, "signup", "plan", start, end, 20, nil); err == nil {
		t.Fatal("GetEventPropertyValues: expected the pre-existing NULL-scan error on a JSON-null value, got nil — if this has been fixed, this test and GetEventPropertyValuesCH's own doc comment should be revisited")
	}

	values, err := cc.GetEventPropertyValuesCH(ctx, siteID, "signup", "plan", start, end, "", nil, nil, time.Now(), time.Second, 20)
	if err != nil {
		t.Fatalf("GetEventPropertyValuesCH: %v", err)
	}
	if len(values) != 1 || values[0].Value != "" || values[0].Count != 1 {
		t.Fatalf("GetEventPropertyValuesCH: got %+v, want exactly one row {Value:\"\" Count:1}", values)
	}
}

// ─── Mutation checks: excluded/cerberus_verdict_id, re-confirmed on THIS statement ─────────────
//
// Reuses chreadGuardClauses (chread_equivalence_harness_test.go) for the omittable clause set,
// the same "REAL agrees with the oracle, MUTATED disagrees" pattern chreadAssertGuardMatters
// already established — restated here as a standalone probe/assert pair because this statement's
// own shape (JSONHas-gated, not the dashboard's multi-CTE ch_marks) needs its own minimal query,
// the same reason this file's header comment gives for not reusing that one verbatim.

// chreadPropGuardHeadline runs a minimal `count(*)` probe over pulse.events for one (site, event,
// range, propKey), FINAL-qualified, including every chreadGuardClauses entry except omit.
func chreadPropGuardHeadline(t *testing.T, ch *sql.DB, siteID, eventName, propKey string, start, end time.Time, omit string) int {
	t.Helper()
	where := ""
	for name, clause := range chreadGuardClauses {
		if name == omit {
			continue
		}
		where += " AND " + clause
	}
	query := fmt.Sprintf(`
		SELECT count(*) FROM pulse.events FINAL
		WHERE site_id = {site_id:UUID} AND event_name = {event_name:String}
		  AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
		  AND JSONHas(properties, {prop_key:String})
		  %s
	`, where)
	row := ch.QueryRowContext(context.Background(), query,
		chdriver.Named("site_id", siteID), chdriver.Named("event_name", eventName),
		chdriver.Named("prop_key", propKey), chdriver.Named("start", start), chdriver.Named("end", end))
	var n int
	if err := row.Scan(&n); err != nil {
		t.Fatalf("chreadPropGuardHeadline(omit=%q): %v", omit, err)
	}
	return n
}

// chreadPropPGCount is the omittable-guard probe's own Postgres oracle: a bare row count under
// the SAME guards/event_name/range/"has key" GetEventPropertyKeys/Values already apply,
// independent of EventPropertyValue's own NULL-scan limitation (this file's header comment) —
// so a guard mutation test never trips over a DIFFERENT, unrelated pre-existing gap.
func chreadPropPGCount(t *testing.T, c *database.Client, siteID, eventName, propKey string, start, end time.Time) int {
	t.Helper()
	var n int
	err := c.DB().QueryRow(`
		SELECT count(*) FROM events
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL
		  AND event_name = $2 AND timestamp >= $3 AND timestamp <= $4
		  AND properties ? $5
	`, siteID, eventName, start, end, propKey).Scan(&n)
	if err != nil {
		t.Fatalf("chreadPropPGCount: %v", err)
	}
	return n
}

func chreadPropAssertGuardMatters(t *testing.T, c *database.Client, ch *sql.DB, siteID, eventName, propKey string, start, end time.Time, omit string) {
	t.Helper()
	want := chreadPropPGCount(t, c, siteID, eventName, propKey, start, end)
	real := chreadPropGuardHeadline(t, ch, siteID, eventName, propKey, start, end, "")
	if real != want {
		t.Fatalf("omit=%q: the REAL (unmutated) probe disagrees with the Postgres oracle: got %d want %d — fixture is broken before any mutation is even applied", omit, real, want)
	}
	mutated := chreadPropGuardHeadline(t, ch, siteID, eventName, propKey, start, end, omit)
	if mutated == want {
		t.Errorf("omit=%q: removing this guard did NOT change the answer (still %d) — the fixture does not exercise it, or the guard does not matter the way this test assumes", omit, mutated)
	}
}

func TestCHEventPropertiesGuardMutationsBreakAgreement(t *testing.T) {
	day := bruDate(2026, time.October, 20)
	start, end := day, bruDate(2026, time.October, 21).Add(-time.Microsecond)

	t.Run("excluded", func(t *testing.T) {
		c, siteID := rrSetup(t)
		chreadPropSeedEvent(t, c, siteID, "signup", "mut-excl-keep", day.Add(9*time.Hour), `{"k":"v"}`)
		excludedID := chreadPropSeedEvent(t, c, siteID, "signup", "mut-excl-drop", day.Add(10*time.Hour), `{"k":"v"}`)
		mustMarkExcluded(t, c, excludedID)

		ch := chRawConn(t)
		chLoadSiteFixture(t, c, ch, siteID)
		chreadPropAssertGuardMatters(t, c, ch, siteID, "signup", "k", start, end, "excluded")
	})

	t.Run("cerberus_verdict_id_is_null", func(t *testing.T) {
		c, siteID := rrSetup(t)
		chreadPropSeedEvent(t, c, siteID, "signup", "mut-conv-keep", day.Add(9*time.Hour), `{"k":"v"}`)
		convictedID := chreadPropSeedEvent(t, c, siteID, "signup", "mut-conv-drop", day.Add(10*time.Hour), `{"k":"v"}`)
		mustMarkConvicted(t, c, siteID, "mut-conv-drop", convictedID)

		ch := chRawConn(t)
		chLoadSiteFixture(t, c, ch, siteID)
		chreadPropAssertGuardMatters(t, c, ch, siteID, "signup", "k", start, end, "convicted")
	})
}
