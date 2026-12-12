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
	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-344 — the export's event_properties table on ClickHouse (chdash.Client.EventPropertyStatsCH).
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// database.Client.GetEventPropertyStats' own equivalence suite, against its forced-raw Postgres
// oracle (it never reads a rollup — stats_event_properties.go's own doc comment). Reuses
// RunCHReadEquivalence/CHReadEquivalenceCase (chread_equivalence_harness_test.go) the same way
// chread_event_properties_equivalence_test.go already does for GetEventPropertyKeys/Values, and
// chreadGuardClauses (same file) for the guard mutation checks below.
//
// Unlike GetEventPropertyKeys/Values (one event name, no filters, no visitor dedup at all —
// they rank distinct KEYS or VALUES, never a visitor count), GetEventPropertyStats ranks
// (event_name, prop_key, prop_value) triples ACROSS every custom event, with the dashboard's own
// filters, and carries a per-triple VISITORS count deduplicated per session
// (coalesce(min(visitor_id), session_id), grouped by session before the outer uniqExact/
// COUNT(DISTINCT)) — the same shape GetGoalCounts' sibling statement uses. These cases are chosen
// to exercise that dedup directly, never assumed from the keys/values suite's own coverage.

// chreadPropStatsSeedEvent is chreadPropSeedEvent's own shape
// (chread_event_properties_equivalence_test.go) plus a visitor_id — EventPropertyStatsCH's own
// vkey derivation (coalesce(min(visitor_id), session_id)) is the one thing this leaf needs that
// neither sibling statement does, so the shared helper's signature would not fit here unchanged.
// visitorID == "" inserts a real SQL/ClickHouse NULL (the "legacy session, no visitor_id" shape
// every other vkey-dependent fixture in this package already uses), never the empty string.
func chreadPropStatsSeedEvent(t *testing.T, c *database.Client, siteID, eventName, sessionID, visitorID string, ts time.Time, propsJSON string) string {
	t.Helper()
	id := uuid.New().String()
	var visitorArg any
	if visitorID != "" {
		visitorArg = visitorID
	}
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp, excluded, properties)
		VALUES ($1, $2, $3, $4, $5, '/', 'desktop', $6, false, $7::jsonb)
	`, id, siteID, sessionID, visitorArg, eventName, ts, propsJSON)
	if err != nil {
		t.Fatalf("chreadPropStatsSeedEvent: %v", err)
	}
	return id
}

// chEventPropertyStatsCH is EventPropertyStatsCH's own call, compiling filters via chfilter the
// same way chEventPropertyStatsArm (internal/api/chread_export_event_properties.go) does in
// production — this package cannot import internal/api (it would cycle the other way), so the
// compile step is restated here rather than shared by name, the same precedent
// chread_event_properties_equivalence_test.go's own file predates needing.
func chEventPropertyStatsCH(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string, start, end time.Time, limit int, filters []database.DimensionFilter) []*database.EventPropertyStat {
	t.Helper()
	var filterWhere string
	var filterArgs []any
	if len(filters) > 0 {
		w, a, _, err := chfilter.Compile(filters, "")
		if err != nil {
			t.Fatalf("chfilter.Compile: %v", err)
		}
		filterWhere, filterArgs = w, a
	}
	stats, err := cc.EventPropertyStatsCH(ctx, siteID, start, end, limit, filterWhere, filterArgs, nil, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("EventPropertyStatsCH: %v", err)
	}
	return stats
}

func chreadEventPropertyStatsCase(name string, start, end time.Time, limit int, filters []database.DimensionFilter, seed func(t *testing.T, c *database.Client, siteID string)) CHReadEquivalenceCase[[]*database.EventPropertyStat] {
	return CHReadEquivalenceCase[[]*database.EventPropertyStat]{
		Name: name,
		Seed: seed,
		BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.EventPropertyStat {
			stats, err := c.GetEventPropertyStats(ctx, siteID, start, end, limit, filters)
			if err != nil {
				t.Fatalf("GetEventPropertyStats: %v", err)
			}
			return stats
		},
		BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.EventPropertyStat {
			return chEventPropertyStatsCH(t, ctx, cc, siteID, start, end, limit, filters)
		},
	}
}

// TestCHEventPropertyStatsEquivalence proves EventPropertyStatsCH against GetEventPropertyStats'
// own forced-raw oracle across: multiple custom events each with their own keys (proving the
// two-scan key discovery covers more than one event name, unlike the Keys/Values suite's own
// single-event-name cases), a repeat visitor across two SESSIONS on different days whose visitor
// count must be 1 (never 2 — visitors are not additive, this leaf's whole reason for a
// per-session vkey dedup rather than a bare row count), a legacy session with no visitor_id, a
// dashboard filter narrowing the population, and the nested-sibling-key collision
// GetEventPropertyValuesCH's own suite needed a fix for, now exercised through the SEPARATE
// per-key-column path this leaf uses instead of that one's single-key lookup.
func TestCHEventPropertyStatsEquivalence(t *testing.T) {
	RunCHReadEquivalence(t, []CHReadEquivalenceCase[[]*database.EventPropertyStat]{
		// Two different custom events, each contributing its OWN key — proves the key-discovery
		// scan (eventPropertyStatsKeysCHQuery) is not pinned to one event_name the way
		// GetEventPropertyKeysCH's own statement is. Strictly decreasing counts so ORDER BY count
		// DESC is unambiguous.
		chreadEventPropertyStatsCase("MultipleEventsOwnKeys", bruDate(2026, time.October, 1), bruDate(2026, time.October, 2).Add(-time.Microsecond), 50, nil,
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 1)
				for i := 0; i < 3; i++ {
					chreadPropStatsSeedEvent(t, c, siteID, "signup", fmt.Sprintf("mes-su-%d", i), fmt.Sprintf("mes-su-v%d", i),
						day.Add(time.Duration(i)*time.Hour), `{"plan":"pro"}`)
				}
				for i := 0; i < 2; i++ {
					chreadPropStatsSeedEvent(t, c, siteID, "purchase", fmt.Sprintf("mes-pu-%d", i), fmt.Sprintf("mes-pu-v%d", i),
						day.Add(time.Duration(i)*time.Hour+10*time.Minute), `{"sku":"widget"}`)
				}
			}),

		// A repeat visitor across TWO SESSIONS, two different days, same (event, key, value) —
		// this is the non-additive-visitors proof: the range spans both days in one call (never
		// summed from two per-day reads), so a correct leaf counts ONE visitor, and a leaf that
		// mistakenly summed per-session or per-row counts would report two.
		chreadEventPropertyStatsCase("RepeatVisitorAcrossTwoDaysCountsOnce",
			bruDate(2026, time.October, 2), bruDate(2026, time.October, 4).Add(-time.Microsecond), 50, nil,
			func(t *testing.T, c *database.Client, siteID string) {
				chreadPropStatsSeedEvent(t, c, siteID, "signup", "repeat-day1", "repeat-visitor", bruDate(2026, time.October, 2).Add(9*time.Hour), `{"plan":"pro"}`)
				chreadPropStatsSeedEvent(t, c, siteID, "signup", "repeat-day2", "repeat-visitor", bruDate(2026, time.October, 3).Add(9*time.Hour), `{"plan":"pro"}`)
				// A legacy session with no visitor_id at all: its own vkey falls back to the
				// session id, so it must count as a THIRD, distinct visitor, not merge into the
				// repeat visitor's count.
				chreadPropStatsSeedEvent(t, c, siteID, "signup", "repeat-legacy", "", bruDate(2026, time.October, 3).Add(10*time.Hour), `{"plan":"pro"}`)
			}),

		// A dashboard filter (country) narrows the population exactly as it narrows the
		// Postgres leaf's per_session CTE — a row outside the filter must vanish from BOTH
		// engines' rankings, not merely from one.
		chreadEventPropertyStatsCase("DashboardFilterNarrowsPopulation",
			bruDate(2026, time.October, 5), bruDate(2026, time.October, 6).Add(-time.Microsecond), 50,
			[]database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}},
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 5)
				for i := 0; i < 3; i++ {
					id := chreadPropStatsSeedEvent(t, c, siteID, "signup", fmt.Sprintf("filt-be-%d", i), fmt.Sprintf("filt-be-v%d", i),
						day.Add(time.Duration(i)*time.Hour), `{"plan":"pro"}`)
					if _, err := c.DB().Exec(`UPDATE events SET country = 'BE' WHERE id = $1`, id); err != nil {
						t.Fatalf("set country: %v", err)
					}
				}
				id := chreadPropStatsSeedEvent(t, c, siteID, "signup", "filt-fr-0", "filt-fr-v0", day.Add(4*time.Hour), `{"plan":"pro"}`)
				if _, err := c.DB().Exec(`UPDATE events SET country = 'FR' WHERE id = $1`, id); err != nil {
					t.Fatalf("set country: %v", err)
				}
			}),

		// A DST day: one property event on each side of Brussels' 2026 fall-back transition
		// (chreadHardCaseDSTDay's own date), read over the site-local day's full (25-hour) range.
		chreadEventPropertyStatsCase("DSTDay",
			time.Date(2026, time.October, 25, 0, 0, 0, 0, rrLoc), time.Date(2026, time.October, 26, 0, 0, 0, 0, rrLoc).Add(-time.Microsecond), 50, nil,
			func(t *testing.T, c *database.Client, siteID string) {
				chreadPropStatsSeedEvent(t, c, siteID, "signup", "dst-before", "dst-before-v",
					time.Date(2026, time.October, 25, 2, 30, 0, 0, rrLoc), `{"plan":"pro"}`)
				chreadPropStatsSeedEvent(t, c, siteID, "signup", "dst-after", "dst-after-v",
					time.Date(2026, time.October, 25, 2, 30, 0, 0, rrLoc).Add(90*time.Minute), `{"plan":"free"}`)
			}),

		// The nested-sibling-key collision (TestCHEventPropertyValuesEquivalence's own
		// "KeyCollisionInNestedSiblingValue" case), now through the per-discovered-key column
		// path EventPropertyStatsCH uses instead of a single bound-key lookup: three top-level
		// keys, two of them colliding siblings ahead of the target "id", proving the
		// false-match-skip derivation (eventPropertyKeyExprs) is correct when it runs as one of
		// SEVERAL generated columns, not only in isolation.
		chreadEventPropertyStatsCase("KeyCollisionInNestedSiblingValue",
			bruDate(2026, time.October, 22), bruDate(2026, time.October, 23).Add(-time.Microsecond), 50, nil,
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 22)
				for i := 0; i < 3; i++ {
					chreadPropStatsSeedEvent(t, c, siteID, "signup", fmt.Sprintf("coll-ten-%d", i), fmt.Sprintf("coll-ten-v%d", i),
						day.Add(time.Duration(i)*time.Minute), `{"a":{"id":5},"id":10}`)
				}
				for i := 0; i < 2; i++ {
					chreadPropStatsSeedEvent(t, c, siteID, "signup", fmt.Sprintf("coll-twenty-%d", i), fmt.Sprintf("coll-twenty-v%d", i),
						day.Add(time.Duration(i)*time.Minute+time.Hour), `{"a":{"id":5},"id":20}`)
				}
				chreadPropStatsSeedEvent(t, c, siteID, "signup", "coll-thirty", "coll-thirty-v",
					day.Add(2*time.Hour), `{"a":{"id":5},"z":[{"id":1},{"id":2}],"id":{"id":30}}`)
			}),

		// Excluded/convicted rows must never be counted — re-confirmed on THIS statement, same
		// shape as the Keys/Values suite's own equivalent case.
		chreadEventPropertyStatsCase("ExcludedAndConvictedRowsNeverCount",
			bruDate(2026, time.October, 28), bruDate(2026, time.October, 29).Add(-time.Microsecond), 50, nil,
			func(t *testing.T, c *database.Client, siteID string) {
				day := bruDate(2026, time.October, 28)
				for i := 0; i < 3; i++ {
					chreadPropStatsSeedEvent(t, c, siteID, "signup", fmt.Sprintf("guard-keep-%d", i), fmt.Sprintf("guard-keep-v%d", i),
						day.Add(time.Duration(i)*time.Minute), `{"keep":"yes"}`)
				}
				excludedID := chreadPropStatsSeedEvent(t, c, siteID, "signup", "guard-excl", "guard-excl-v", day.Add(10*time.Hour), `{"excludedkey":"x"}`)
				mustMarkExcluded(t, c, excludedID)
				convictedID := chreadPropStatsSeedEvent(t, c, siteID, "signup", "guard-conv", "guard-conv-v", day.Add(11*time.Hour), `{"convictedkey":"x"}`)
				mustMarkConvicted(t, c, siteID, "guard-conv", convictedID)
			}),
	})
}

// TestCHEventPropertyStatsEmptyRangeIsEmptyNeverNil pins the nil-vs-empty-slice contract
// directly (ShadowDiff's own ".nilness" label would catch a NIL-vs-[] mismatch inside
// RunCHReadEquivalence too, but this asserts it explicitly, the same way
// TestCHEventPropertiesNullPropertiesRowIsSkippedNotErrored does for its own surface): a range
// with no custom-event property at all returns an EMPTY, non-nil slice on both engines —
// GetEventPropertyStats' own `stats := []*EventPropertyStat{}` initialisation, and
// EventPropertyStatsCH's own identical initialisation before its "zero keys discovered" early
// return.
func TestCHEventPropertyStatsEmptyRangeIsEmptyNeverNil(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	day := bruDate(2026, time.October, 9)
	// A pageview (never a custom event) and nothing else in range: GetEventPropertyStats' own
	// `event_name != 'pageview'` guard leaves zero rows, same as a genuinely empty site would.
	chreadPropStatsSeedEvent(t, c, siteID, "pageview", "empty-pv", "empty-pv-v", day.Add(9*time.Hour), `{"irrelevant":"x"}`)
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	start, end := day, bruDate(2026, time.October, 10).Add(-time.Microsecond)

	pg, err := c.GetEventPropertyStats(ctx, siteID, start, end, 50, nil)
	if err != nil {
		t.Fatalf("GetEventPropertyStats: %v", err)
	}
	if pg == nil || len(pg) != 0 {
		t.Fatalf("Postgres oracle: got %#v, want a non-nil empty slice (the fixture, not the ClickHouse arm, would be broken)", pg)
	}

	ch := chEventPropertyStatsCH(t, ctx, cc, siteID, start, end, 50, nil)
	if ch == nil {
		t.Fatal("EventPropertyStatsCH: got nil, want a non-nil empty slice")
	}
	if len(ch) != 0 {
		t.Fatalf("EventPropertyStatsCH: got %d rows, want 0: %+v", len(ch), ch)
	}
}

// TestCHEventPropertyStatsTooManyKeysRefusesCleanly proves eventPropertyStatsMaxKeys' own
// refusal (chdash/event_properties.go's header comment: "refuses outright rather than silently
// covering only the first N keys") — never a partial key set returned as if it were complete.
func TestCHEventPropertyStatsTooManyKeysRefusesCleanly(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	day := bruDate(2026, time.October, 10)
	for i := 0; i < 70; i++ {
		chreadPropStatsSeedEvent(t, c, siteID, "signup", fmt.Sprintf("manykeys-%d", i), fmt.Sprintf("manykeys-v%d", i),
			day.Add(time.Duration(i)*time.Minute), fmt.Sprintf(`{"k%d":"x"}`, i))
	}
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	start, end := day, bruDate(2026, time.October, 11).Add(-time.Microsecond)
	_, err := cc.EventPropertyStatsCH(ctx, siteID, start, end, 50, "", nil, nil, time.Now(), time.Second)
	if err == nil {
		t.Fatal("EventPropertyStatsCH: got nil error over 70 distinct keys (cap 64), want a refusal")
	}
}

// ─── Mutation checks: excluded/cerberus_verdict_id, re-confirmed on THIS statement ─────────────
//
// Reuses chreadGuardClauses/chreadStopMerges (chread_equivalence_harness_test.go) for the
// omittable clause set — the SAME "REAL agrees with the oracle, MUTATED disagrees" pattern every
// other surface's own guard check already applies, restated as a minimal probe over this
// statement's own population (every custom event with a non-empty object `properties`, not the
// dashboard's ch_marks) for the identical reason
// chread_event_properties_equivalence_test.go's own probe is not chreadGuardHeadline verbatim.

// chreadPropStatsGuardHeadline runs a minimal `count(*)` probe over pulse.events for one (site,
// range), FINAL-qualified, including every chreadGuardClauses entry except omit, restricted to
// the SAME population EventPropertyStatsCH's own two scans read (non-pageview, non-empty object
// properties) — this is the row count BEFORE the ARRAY JOIN unpivots it into (event, key, value)
// rows, which is what a guard's own row-level removal/inclusion is decided on.
func chreadPropStatsGuardHeadline(t *testing.T, ch *sql.DB, siteID string, start, end time.Time, omit string) int {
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
		WHERE site_id = {site_id:UUID} AND event_name != 'pageview'
		  AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
		  AND properties IS NOT NULL AND properties != '{}'
		  AND JSONType(assumeNotNull(properties)) = 'Object'
		  %s
	`, where)
	row := ch.QueryRowContext(context.Background(), query,
		chdriver.Named("site_id", siteID), chdriver.Named("start", start), chdriver.Named("end", end))
	var n int
	if err := row.Scan(&n); err != nil {
		t.Fatalf("chreadPropStatsGuardHeadline(omit=%q): %v", omit, err)
	}
	return n
}

// chreadPropStatsPGCount is the omittable-guard probe's own Postgres oracle: a bare row count
// under the SAME guards/range/"non-empty object properties" GetEventPropertyStats itself applies
// before its jsonb_each_text LATERAL ever runs.
func chreadPropStatsPGCount(t *testing.T, c *database.Client, siteID string, start, end time.Time) int {
	t.Helper()
	var n int
	err := c.DB().QueryRow(`
		SELECT count(*) FROM events
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL
		  AND event_name != 'pageview' AND timestamp >= $2 AND timestamp <= $3
		  AND jsonb_typeof(properties) = 'object' AND properties != '{}'::jsonb
	`, siteID, start, end).Scan(&n)
	if err != nil {
		t.Fatalf("chreadPropStatsPGCount: %v", err)
	}
	return n
}

func chreadPropStatsAssertGuardMatters(t *testing.T, c *database.Client, ch *sql.DB, siteID string, start, end time.Time, omit string) {
	t.Helper()
	want := chreadPropStatsPGCount(t, c, siteID, start, end)
	real := chreadPropStatsGuardHeadline(t, ch, siteID, start, end, "")
	if real != want {
		t.Fatalf("omit=%q: the REAL (unmutated) probe disagrees with the Postgres oracle: got %d want %d — fixture is broken before any mutation is even applied", omit, real, want)
	}
	mutated := chreadPropStatsGuardHeadline(t, ch, siteID, start, end, omit)
	if mutated == want {
		t.Errorf("omit=%q: removing this guard did NOT change the answer (still %d) — the fixture does not exercise it, or the guard does not matter the way this test assumes", omit, mutated)
	}
}

// TestCHEventPropertyStatsGuardMutationsBreakAgreement is this statement's own mutation check
// (handover's own requirement: "mutation-check at least one assertion per new statement"). Run
// by hand before this test existed, against a real build with each guard clause commented out of
// eventPropertyStatsKeysCHQuery/eventPropertyStatsExtractCHQuery in turn: the REAL probe agreed
// with the Postgres oracle and the MUTATED one (with "excluded" or "convicted" removed) did not —
// restored before committing. This test re-runs that exact proof on every CI run, on the probe
// rather than the full statement (chread_event_properties_equivalence_test.go's own file header
// gives the identical reason: no runtime seam to swap one clause out of an otherwise-compiled
// query), and additionally pins the per-row population filter
// (event_name/properties-is-object/non-empty) the two real scans share with this probe.
func TestCHEventPropertyStatsGuardMutationsBreakAgreement(t *testing.T) {
	day := bruDate(2026, time.October, 20)
	start, end := day, bruDate(2026, time.October, 21).Add(-time.Microsecond)

	t.Run("excluded", func(t *testing.T) {
		c, siteID := rrSetup(t)
		chreadPropStatsSeedEvent(t, c, siteID, "signup", "mut-excl-keep", "mut-excl-keep-v", day.Add(9*time.Hour), `{"k":"v"}`)
		excludedID := chreadPropStatsSeedEvent(t, c, siteID, "signup", "mut-excl-drop", "mut-excl-drop-v", day.Add(10*time.Hour), `{"k":"v"}`)
		mustMarkExcluded(t, c, excludedID)

		ch := chRawConn(t)
		chLoadSiteFixture(t, c, ch, siteID)
		chreadPropStatsAssertGuardMatters(t, c, ch, siteID, start, end, "excluded")
	})

	t.Run("cerberus_verdict_id_is_null", func(t *testing.T) {
		c, siteID := rrSetup(t)
		chreadPropStatsSeedEvent(t, c, siteID, "signup", "mut-conv-keep", "mut-conv-keep-v", day.Add(9*time.Hour), `{"k":"v"}`)
		convictedID := chreadPropStatsSeedEvent(t, c, siteID, "signup", "mut-conv-drop", "mut-conv-drop-v", day.Add(10*time.Hour), `{"k":"v"}`)
		mustMarkConvicted(t, c, siteID, "mut-conv-drop", convictedID)

		ch := chRawConn(t)
		chLoadSiteFixture(t, c, ch, siteID)
		chreadPropStatsAssertGuardMatters(t, c, ch, siteID, start, end, "convicted")
	})
}
