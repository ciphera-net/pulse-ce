package database_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-236 Track F3 — a reusable, table-driven ClickHouse-vs-Postgres equivalence harness.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// Plan: an internal note §2 F3. Every chdash hard-case
// test above this file (chdash_hardcases_test.go) is its OWN function: rrSetup once, seed by
// hand, chLoadSiteFixture once, build and compare once. That is correct for a REGRESSION test
// pinned to one specific bug, but it means a future surface (Track A onward) migrating onto the
// router would need to re-derive "how do I seed a same-microsecond tie / a NULL beacon / a DST
// day" from scratch, in its own test file, the same way this file's own hard cases were derived
// one at a time across several PULSE-236 rounds. RunCHReadEquivalence below is the reusable
// RUNNER (seed → load → build both engines → diff with ShadowDiff, Track F2's own generic
// comparator — p224vCompareEverything generalised from one hand-written comparison function to
// any typed result), and chreadHardCase* below are the reusable FIXTURE BUILDERS, one per named
// hard case in §2 F3's own list. A future surface's own equivalence test imports neither of
// these by package (they are unexported, same visibility as rrSeedEvent/chLoadSiteFixture
// themselves) but by COPYING this file's shape, exactly as every existing hard-case test already
// copies chdash_hardcases_test.go's own shape — this package has no public test-helper exports,
// consistent with Go's own "testing helpers are not a library" convention.
//
// No real surface is migrated by this stage (plan §2 F1's own rule, still true for F2/F3): the
// demonstration test below reuses the ONE leaf already wired to ClickHouse — GetStatsForDateRange
// (Postgres oracle) vs *chdash.Client's own dashboard statement's Stats card (buildTodaySinglePass's
// "existing" arm, same as every other hard-case test in this package) — to PROVE the harness
// itself, not to add new ClickHouse coverage to an already-covered surface. A later track wires
// its own BuildPG/BuildCH pair for its OWN new statement.

// CHReadEquivalenceCase is one table-driven row: a name, an optional fixture seeder, and the two
// builders whose results RunCHReadEquivalence diffs. T is whatever typed result the surface
// under test returns — the SAME type on both sides, since BuildPG is this case's Postgres oracle
// (plan §1.4: "the oracle is always forced to its raw branch, never a rollup or daily_stats") and
// BuildCH is the ClickHouse arm being proved equivalent to it.
type CHReadEquivalenceCase[T any] struct {
	Name string
	// Seed populates Postgres for this ONE case via c (rrSetup's own *database.Client) and
	// siteID — rrSeedEvent, mustMarkExcluded, mustMarkConvicted, or a direct c.DB().Exec, exactly
	// as every hard-case test already seeds. Nil means "no seeding beyond rrSetup's own site",
	// which is itself a valid case (an empty-site equivalence check).
	Seed func(t *testing.T, c *database.Client, siteID string)
	// BuildPG returns this case's Postgres oracle.
	BuildPG func(t *testing.T, ctx context.Context, c *database.Client, siteID string) T
	// BuildCH returns the SAME surface's ClickHouse answer, run against the identical fixture
	// AFTER RunCHReadEquivalence has copied it into ClickHouse (chLoadSiteFixture) — a case's
	// own BuildCH never calls chLoadSiteFixture itself.
	BuildCH func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) T
}

// RunCHReadEquivalence runs every case as its own subtest, each against a FRESH rrSetup site (no
// cross-case interference — a case's fixture never leaks into the next one's counts): seed, copy
// to ClickHouse, build both engines' answers, and assert database.ShadowDiff (Track F2's generic
// comparator) finds nothing. This is the table-driven generalisation §2 F3 calls for: one runner,
// reusable by any future surface's own table of cases, rather than one hand-written comparison
// function per surface (p224vCompareEverything's own shape, written once per surface today).
func RunCHReadEquivalence[T any](t *testing.T, cases []CHReadEquivalenceCase[T]) {
	t.Helper()
	for _, tc := range cases {
		tc := tc
		t.Run(tc.Name, func(t *testing.T) {
			c, siteID := rrSetup(t)
			cc := chClient(t)
			ctx := context.Background()

			if tc.Seed != nil {
				tc.Seed(t, c, siteID)
			}

			ch := chRawConn(t)
			chLoadSiteFixture(t, c, ch, siteID)

			want := tc.BuildPG(t, ctx, c, siteID)
			got := tc.BuildCH(t, ctx, cc, siteID)

			diffs := database.ShadowDiff(got, want)
			if len(diffs) != 0 {
				t.Errorf("%s: ClickHouse disagrees with the forced-raw Postgres oracle — %d diff(s), first at %q (got=%+v want=%+v, all diffs=%+v)",
					tc.Name, len(diffs), diffs[0].Path, got, want, diffs)
			}
		})
	}
}

// ─── Reusable hard-case fixture builders (§2 F3's own named list) ─────────────────────────────
//
// Each returns a Seed closure plugging straight into CHReadEquivalenceCase.Seed, reusing
// rrSeedEvent/mustMarkExcluded/mustMarkConvicted/bruDate/rrLoc/rrF64 — this package's OWN
// existing fixture primitives (rollup_reader_equivalence_test.go, chdash_hardcases_test.go) —
// rather than re-deriving event rows from scratch. The vocabulary (what "legacy row" or "NULL
// beacon" means) matches those existing files exactly: "legacy" is the raw wall-clock `duration`
// column with no `engagedDuration` (the pre-v1.2.0 tracker beacon shape,
// TestCHDashboardLegacyDurationNullVisibleDurationEquivalence's own fixture), not a visitor-id
// shape — reusing the established meaning rather than inventing a second one.

// chreadHardCaseSameMicrosecondTies seeds two pageviews of the SAME visit at the identical
// microsecond timestamp — the exact tie TestCHDashboardSameMicrosecondTieBreak exists for, reused
// here as a reusable builder any future surface's own equivalence table can include.
func chreadHardCaseSameMicrosecondTies(tie time.Time) func(t *testing.T, c *database.Client, siteID string) {
	return func(t *testing.T, c *database.Client, siteID string) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-tie-s", visitorID: "hc-tie-v", path: "/tie-a", country: "BE",
			ts: tie, engagedDuration: rrF64(5)})
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-tie-s", visitorID: "hc-tie-v", path: "/tie-b", country: "BE",
			ts: tie, engagedDuration: rrF64(7)})
	}
}

// chreadHardCaseNonUniformVisits seeds one single-page bounce and one three-page visit on the
// same day — "non-uniform visits" (§2 F3's own phrase): the bounce-rate and avg-duration
// denominators behave differently for a one-page visit than a multi-page one, so a surface's own
// averaging logic must agree with Postgres on BOTH shapes, not just whichever one its own
// development fixture happened to use.
func chreadHardCaseNonUniformVisits(day time.Time) func(t *testing.T, c *database.Client, siteID string) {
	return func(t *testing.T, c *database.Client, siteID string) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-nu-bounce", visitorID: "hc-nu-bounce-v", path: "/nu-bounce", country: "BE",
			ts: day.Add(9 * time.Hour), engagedDuration: rrF64(3)})
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-nu-multi", visitorID: "hc-nu-multi-v", path: "/nu-a", country: "BE",
			ts: day.Add(10 * time.Hour), engagedDuration: rrF64(12)})
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-nu-multi", visitorID: "hc-nu-multi-v", path: "/nu-b", country: "BE",
			ts: day.Add(10*time.Hour + 2*time.Minute), engagedDuration: rrF64(20)})
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-nu-multi", visitorID: "hc-nu-multi-v", path: "/nu-c", country: "BE",
			ts: day.Add(10*time.Hour + 5*time.Minute), engagedDuration: rrF64(8)})
	}
}

// chreadHardCaseNullBeacons seeds a page with NO duration measurement at all — engagedDuration,
// visibleDuration and duration all nil (rrEvent's own zero value for each), the true "no beacon
// ever arrived" shape every avg_duration/avg_scroll_depth computation must leave unmeasured on
// both engines rather than silently reading as zero.
func chreadHardCaseNullBeacons(day time.Time) func(t *testing.T, c *database.Client, siteID string) {
	return func(t *testing.T, c *database.Client, siteID string) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-null-s", visitorID: "hc-null-v", path: "/null-beacon", country: "BE",
			ts: day.Add(14 * time.Hour)})
	}
}

// chreadHardCaseLegacyRows seeds a page carrying ONLY the legacy raw wall-clock `duration` column
// (the pre-v1.2.0 tracker beacon shape) — TestCHDashboardLegacyDurationNullVisibleDurationEquivalence's
// own fixture, reused as a builder.
func chreadHardCaseLegacyRows(day time.Time) func(t *testing.T, c *database.Client, siteID string) {
	return func(t *testing.T, c *database.Client, siteID string) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-legacy-s", visitorID: "hc-legacy-v", path: "/legacy", country: "BE",
			ts: day.Add(15 * time.Hour), duration: rrF64(450)})
	}
}

// chreadHardCaseDSTDay seeds a page on each side of Brussels' 2026 fall-back DST transition
// (25-10-2026, 03:00 CEST -> 02:00 CET) — TestCHDashboardDSTAndMultiDayRange's own date, reused.
func chreadHardCaseDSTDay() func(t *testing.T, c *database.Client, siteID string) {
	return func(t *testing.T, c *database.Client, siteID string) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-dst-before", visitorID: "hc-dst-before-v", path: "/dst-before", country: "BE",
			ts: time.Date(2026, time.October, 25, 2, 30, 0, 0, rrLoc), engagedDuration: rrF64(4)})
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-dst-after", visitorID: "hc-dst-after-v", path: "/dst-after", country: "BE",
			ts: time.Date(2026, time.October, 25, 2, 30, 0, 0, rrLoc).Add(90 * time.Minute), engagedDuration: rrF64(6)})
	}
}

// chreadHardCaseExcludedRow seeds a clean page plus one Cerberus marks excluded (mustMarkExcluded)
// — the excluded half of TestCHDashboardExcludedAndConvictedRowsNeverCount, isolated so a future
// surface can exercise it without also needing the convicted half.
func chreadHardCaseExcludedRow(day time.Time) func(t *testing.T, c *database.Client, siteID string) {
	return func(t *testing.T, c *database.Client, siteID string) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-excl-keep-s", visitorID: "hc-excl-keep-v", path: "/excl-keep", country: "BE",
			ts: day.Add(9 * time.Hour), engagedDuration: rrF64(11)})
		excludedID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-excl-s", visitorID: "hc-excl-v", path: "/excl-drop", country: "BE",
			ts: day.Add(9*time.Hour + time.Minute), engagedDuration: rrF64(99)})
		mustMarkExcluded(t, c, excludedID)
	}
}

// chreadHardCaseConvictedRow seeds a clean page plus one Cerberus marks convicted
// (mustMarkConvicted) — the convicted half of TestCHDashboardExcludedAndConvictedRowsNeverCount,
// isolated the same way chreadHardCaseExcludedRow is.
func chreadHardCaseConvictedRow(day time.Time) func(t *testing.T, c *database.Client, siteID string) {
	return func(t *testing.T, c *database.Client, siteID string) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-conv-keep-s", visitorID: "hc-conv-keep-v", path: "/conv-keep", country: "BE",
			ts: day.Add(9 * time.Hour), engagedDuration: rrF64(11)})
		convictedID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hc-conv-s", visitorID: "hc-conv-v", path: "/conv-drop", country: "BE",
			ts: day.Add(10 * time.Hour), engagedDuration: rrF64(77)})
		mustMarkConvicted(t, c, siteID, "hc-conv-s", convictedID)
	}
}

// ─── Demonstration: the harness, proven against the one surface already on the router ─────────
//
// chreadStatsCase builds one CHReadEquivalenceCase[*database.Stats] whose window is exactly
// [day, day+1) in Europe/Brussels — GIVEN its own day, rather than one window shared across
// every case in a table. Sharing a single window across every hard case was tried first and
// silently defeated the point of a mismatched one: a case whose Seed places events on a day
// OUTSIDE that shared window compares two EMPTY results and trivially "passes" without
// exercising its own fixture at all. Scoping the window to each case's own day, here, is what
// makes "the harness actually proves something" true rather than assumed.
func chreadStatsCase(name string, day time.Time, seed func(t *testing.T, c *database.Client, siteID string)) CHReadEquivalenceCase[*database.Stats] {
	start := day
	end := bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)
	return CHReadEquivalenceCase[*database.Stats]{
		Name: name,
		Seed: seed,
		BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) *database.Stats {
			stats, err := c.GetStatsForDateRange(ctx, siteID, start, end, rrTZ)
			if err != nil {
				t.Fatalf("GetStatsForDateRange: %v", err)
			}
			return stats
		},
		BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) *database.Stats {
			return chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false).Stats
		},
	}
}

// TestCHReadEquivalenceHarnessAcrossHardCases wires GetStatsForDateRange (the headline-stats
// Postgres oracle) against chBuildExplicit's own dash.Stats (the identical ClickHouse statement
// every chdash_hardcases_test.go test already exercises) through RunCHReadEquivalence, across
// every hard case above, in ONE table — proving the generic runner and every fixture builder
// above actually agree with the oracle on a real Postgres+ClickHouse pair, end to end. Every day
// below stays inside the current month (rrSetup only pre-creates months 0/-1/-2 relative to
// time.Now(); a date outside that window needs its own create_monthly_partition call, the way
// TestCHDashboardLegacyDurationNullVisibleDurationEquivalence's December fixture does) except
// DSTDay's own fixed 2026 fall-back date, which already falls in October.
func TestCHReadEquivalenceHarnessAcrossHardCases(t *testing.T) {
	tie := time.Date(2026, time.October, 9, 14, 0, 0, 123456000, rrLoc)

	RunCHReadEquivalence(t, []CHReadEquivalenceCase[*database.Stats]{
		chreadStatsCase("SameMicrosecondTies", bruDate(2026, time.October, 9), chreadHardCaseSameMicrosecondTies(tie)),
		chreadStatsCase("NonUniformVisits", bruDate(2026, time.October, 12), chreadHardCaseNonUniformVisits(bruDate(2026, time.October, 12))),
		chreadStatsCase("NullBeacons", bruDate(2026, time.October, 13), chreadHardCaseNullBeacons(bruDate(2026, time.October, 13))),
		chreadStatsCase("LegacyRows", bruDate(2026, time.October, 14), chreadHardCaseLegacyRows(bruDate(2026, time.October, 14))),
		chreadStatsCase("DSTDay", bruDate(2026, time.October, 25), chreadHardCaseDSTDay()),
		chreadStatsCase("ExcludedRow", bruDate(2026, time.October, 16), chreadHardCaseExcludedRow(bruDate(2026, time.October, 16))),
		chreadStatsCase("ConvictedRow", bruDate(2026, time.October, 17), chreadHardCaseConvictedRow(bruDate(2026, time.October, 17))),
	})
}

// ══════════════════════════════════════════════════════════════════════════════════════════════
// Mutation-check helper pattern (§2 F3's own requirement).
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// today_single_pass_ch_sql.go's base row filter is one literal clause:
//
//	FROM pulse.events FINAL WHERE site_id = {site_id:UUID} AND _deleted = 0
//	  AND excluded = false AND cerberus_verdict_id IS NULL
//
// That statement has no runtime seam to swap ONE clause out of an otherwise-compiled, multi-CTE
// query — "mutation-checked" here cannot mean literally re-running chdash.Client with doctored
// SQL. chreadGuardHeadline below is a MINIMAL, self-contained headline probe built fresh per
// variant instead, reusing a chRawConn connection (never chdash.Client — this is test-only
// infrastructure, exactly like chLoadSiteFixture's own writer connection): the REAL variant
// includes every one of the base filter's own clauses, and a MUTATED variant omits exactly one —
// proving, on a fixture built specifically to expose it, that the omitted clause's removal
// changes the answer. A future surface's own equivalence test builds the identical KIND of probe
// for its own statement's own guards — the reusable PATTERN is chreadGuardHeadline/
// chreadAssertGuardMatters' shape and assertion, not this exact SQL or clause list.

// chreadGuardClauses are the base row filter's own guard clauses, named — chreadGuardHeadline
// builds its WHERE clause by including every one of these EXCEPT the one named by omit, which is
// the executable form of "remove one guard" for a statement this test never re-implements with a
// boolean flag per clause.
var chreadGuardClauses = map[string]string{
	"deleted":   "_deleted = 0",
	"excluded":  "excluded = false",
	"convicted": "cerberus_verdict_id IS NULL",
}

// chreadGuardHeadline runs a minimal `count(*)` / `uniqExact(session_id)` probe over
// pulse.events for siteID over [start, end], FINAL-qualified iff final is true, including every
// chreadGuardClauses entry except omit (omit == "" includes all of them — the REAL, unmutated
// variant).
func chreadGuardHeadline(t *testing.T, ch *sql.DB, siteID string, start, end time.Time, final bool, omit string) (pageviews, visitors int) {
	t.Helper()
	from := "pulse.events"
	if final {
		from = "pulse.events FINAL"
	}
	where := ""
	for name, clause := range chreadGuardClauses {
		if name == omit {
			continue
		}
		where += " AND " + clause
	}
	query := fmt.Sprintf(`
		SELECT count(*) AS pageviews, uniqExact(session_id) AS visitors
		FROM %s
		WHERE site_id = {site_id:UUID}
		  AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
		  AND event_name = 'pageview'
		  %s
	`, from, where)
	row := ch.QueryRowContext(context.Background(), query,
		chdriver.Named("site_id", siteID), chdriver.Named("start", start), chdriver.Named("end", end))
	if err := row.Scan(&pageviews, &visitors); err != nil {
		t.Fatalf("chreadGuardHeadline(final=%v, omit=%q): %v", final, omit, err)
	}
	return
}

// chreadStopMerges pauses pulse.events' background merges for the rest of the calling test
// (restarted on cleanup), so the extra physical ReplacingMergeTree versions a test deliberately
// creates (via a second chLoadSiteFixture call) stay as SEPARATE, un-merged parts long enough to
// query them without FINAL — proven necessary, not assumed: without this, a background merge on
// this fast, otherwise-idle test ClickHouse collapsed the duplicate versions on its own within
// the same test run, before the "without FINAL" probe ran, making that probe agree with the
// FINAL-qualified one and silently defeat the whole point of the final/_deleted=0 mutation
// checks below (both rely on seeing the un-merged state deterministically, not racing a
// background thread for it).
func chreadStopMerges(t *testing.T, ch *sql.DB) {
	t.Helper()
	if _, err := ch.Exec(`SYSTEM STOP MERGES pulse.events`); err != nil {
		t.Fatalf("SYSTEM STOP MERGES pulse.events: %v", err)
	}
	t.Cleanup(func() {
		if _, err := ch.Exec(`SYSTEM START MERGES pulse.events`); err != nil {
			t.Errorf("SYSTEM START MERGES pulse.events (cleanup): %v", err)
		}
	})
}

// chreadAssertGuardMatters is the reusable mutation-check for one of chreadGuardClauses: it runs
// the REAL probe (final=true, omit="") and asserts it agrees with wantPageviews (the Postgres
// oracle, over the identical window — fail fast and loud if even the unmutated probe disagrees,
// since every assertion below it would be meaningless on a broken fixture), then runs the
// MUTATED probe (omit=omit) and asserts it DISAGREES. A guard whose removal does not change the
// answer on its own fixture is not proven to matter — which is this test's entire point, so that
// failure is reported, never silently treated as a pass.
func chreadAssertGuardMatters(t *testing.T, ch *sql.DB, siteID string, start, end time.Time, wantPageviews int, omit string) {
	t.Helper()
	realPV, _ := chreadGuardHeadline(t, ch, siteID, start, end, true, "")
	if realPV != wantPageviews {
		t.Fatalf("omit=%q: the REAL (unmutated) probe disagrees with the Postgres oracle: got %d want %d — fixture is broken before any mutation is even applied",
			omit, realPV, wantPageviews)
	}
	mutatedPV, _ := chreadGuardHeadline(t, ch, siteID, start, end, true, omit)
	if mutatedPV == wantPageviews {
		t.Errorf("omit=%q: removing this guard did NOT change the answer (still %d) — the fixture does not exercise it, or the guard does not matter the way this test assumes",
			omit, mutatedPV)
	}
}

func TestCHReadEquivalenceHarness_GuardMutationsBreakAgreement(t *testing.T) {
	// Stays inside the current month for the same reason TestCHReadEquivalenceHarnessAcrossHardCases'
	// own dates do — see that test's doc comment.
	day := bruDate(2026, time.October, 20)
	start := day
	end := bruDate(2026, time.October, 21).Add(-time.Microsecond)

	t.Run("excluded", func(t *testing.T) {
		c, siteID := rrSetup(t)
		ctx := context.Background()
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mut-excl-keep-s", visitorID: "mut-excl-keep-v", path: "/keep", country: "BE", ts: day.Add(9 * time.Hour)})
		excludedID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mut-excl-s", visitorID: "mut-excl-v", path: "/drop", country: "BE", ts: day.Add(10 * time.Hour)})
		mustMarkExcluded(t, c, excludedID)

		ch := chRawConn(t)
		chLoadSiteFixture(t, c, ch, siteID)

		want, err := c.GetStatsForDateRange(ctx, siteID, start, end, rrTZ)
		if err != nil {
			t.Fatalf("GetStatsForDateRange: %v", err)
		}
		chreadAssertGuardMatters(t, ch, siteID, start, end, want.Pageviews, "excluded")
	})

	t.Run("cerberus_verdict_id_is_null", func(t *testing.T) {
		c, siteID := rrSetup(t)
		ctx := context.Background()
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mut-conv-keep-s", visitorID: "mut-conv-keep-v", path: "/keep", country: "BE", ts: day.Add(9 * time.Hour)})
		convictedID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mut-conv-s", visitorID: "mut-conv-v", path: "/drop", country: "BE", ts: day.Add(10 * time.Hour)})
		mustMarkConvicted(t, c, siteID, "mut-conv-s", convictedID)

		ch := chRawConn(t)
		chLoadSiteFixture(t, c, ch, siteID)

		want, err := c.GetStatsForDateRange(ctx, siteID, start, end, rrTZ)
		if err != nil {
			t.Fatalf("GetStatsForDateRange: %v", err)
		}
		chreadAssertGuardMatters(t, ch, siteID, start, end, want.Pageviews, "convicted")
	})

	t.Run("deleted_equals_zero", func(t *testing.T) {
		// MEASURED FINDING, not the mutation this subtest set out to prove: internal/cdc/schema.sql
		// declares `ENGINE = ReplacingMergeTree(_version, _deleted)` — the TWO-argument form,
		// where the second argument is ClickHouse's own `is_deleted` engine parameter, not an
		// ordinary column. FINAL on THIS engine already drops a row whose highest-version state
		// is deleted, with no explicit `_deleted = 0` filter needed at all — proven below, not
		// assumed: the fixture is the same seed→load→delete→reload→(FINAL, no explicit deleted
		// clause) sequence chreadGuardHeadline's "omit=deleted" variant exercises, and it agrees
		// with the Postgres oracle on its own. So `_deleted = 0` in today_single_pass_ch_sql.go's
		// base filter is DEFENSIVE alongside FINAL for this exact "row's own latest version is
		// the tombstone" shape, not independently load-bearing the way `excluded`/
		// `cerberus_verdict_id IS NULL` are (proven above: those two have no engine-level
		// equivalent and DO change the answer when removed). This subtest exists to keep that
		// distinction MEASURED rather than assumed the next time this file is read — see the
		// uniqExact note at the end of this test for the identical discipline applied there.
		c, siteID := rrSetup(t)
		ctx := context.Background()
		id := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mut-del-s", visitorID: "mut-del-v", path: "/deleted", country: "BE", ts: day.Add(9 * time.Hour)})
		ch := chRawConn(t)
		chreadStopMerges(t, ch)
		chLoadSiteFixture(t, c, ch, siteID) // v1, _deleted=0

		if _, err := c.DB().Exec(`DELETE FROM events WHERE id = $1`, id); err != nil {
			t.Fatalf("delete event: %v", err)
		}
		chLoadSiteFixture(t, c, ch, siteID) // v2 tombstones v1; nothing left in Postgres to re-insert as v3

		want, err := c.GetStatsForDateRange(ctx, siteID, start, end, rrTZ)
		if err != nil {
			t.Fatalf("GetStatsForDateRange: %v", err)
		}
		if want.Pageviews != 0 {
			t.Fatalf("Postgres oracle: pageviews = %d, want 0 (the row was deleted)", want.Pageviews)
		}
		// The REAL variant (FINAL + the explicit deleted clause) agrees with the oracle, as
		// every other scenario's real variant does.
		real, _ := chreadGuardHeadline(t, ch, siteID, start, end, true, "")
		if real != want.Pageviews {
			t.Fatalf("real probe: pageviews = %d, want %d", real, want.Pageviews)
		}
		// The MEASURED FINDING: omitting the explicit clause (FINAL alone) gives the SAME
		// answer, because FINAL's own is_deleted parameter already excludes this row.
		omitted, _ := chreadGuardHeadline(t, ch, siteID, start, end, true, "deleted")
		if omitted != want.Pageviews {
			t.Errorf("omitting the explicit _deleted = 0 clause (FINAL alone) disagreed with the oracle (got %d want %d) — this would mean ReplacingMergeTree's is_deleted parameter no longer elides a deleted row under FINAL, contradicting this subtest's own doc comment; re-measure before trusting that comment",
				omitted, want.Pageviews)
		}
	})

	t.Run("final", func(t *testing.T) {
		// FINAL's own guard needs MULTIPLE physical versions of the SAME logical row, at least
		// one of them _deleted=0 besides the current one — produced by loading the SAME
		// unchanged fixture into ClickHouse TWICE: the second call's own tombstone step marks
		// the first call's row _deleted=1 at a higher version, then its fresh-insert step
		// re-inserts the SAME still-present Postgres row as a THIRD, newer, _deleted=0 version.
		// Without FINAL, a bare `_deleted = 0` filter matches BOTH the original v1 row and the
		// new v3 row — two physical rows for one logical pageview.
		c, siteID := rrSetup(t)
		ctx := context.Background()
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mut-final-s", visitorID: "mut-final-v", path: "/final", country: "BE", ts: day.Add(9 * time.Hour)})
		ch := chRawConn(t)
		chreadStopMerges(t, ch)
		chLoadSiteFixture(t, c, ch, siteID) // v1, _deleted=0
		chLoadSiteFixture(t, c, ch, siteID) // v2 tombstones v1; v3 re-inserts the SAME unchanged Postgres row

		want, err := c.GetStatsForDateRange(ctx, siteID, start, end, rrTZ)
		if err != nil {
			t.Fatalf("GetStatsForDateRange: %v", err)
		}
		if want.Pageviews != 1 {
			t.Fatalf("Postgres oracle: pageviews = %d, want 1", want.Pageviews)
		}

		real, _ := chreadGuardHeadline(t, ch, siteID, start, end, true, "")
		if real != want.Pageviews {
			t.Fatalf("real (FINAL) probe: pageviews = %d, want %d", real, want.Pageviews)
		}
		mutatedPV, _ := chreadGuardHeadline(t, ch, siteID, start, end, false, "")
		if mutatedPV == want.Pageviews {
			t.Error("removing FINAL did not change the answer — fixture does not exercise it (two physical _deleted=0 versions were expected)")
		}
	})

	// uniqExact -> uniq is deliberately NOT mutation-checked here. ClickHouse's uniq() switches
	// to an approximate (HyperLogLog-family) algorithm only above a real cardinality threshold —
	// at the handful of distinct visitors a fast CI fixture can seed, uniq() is exact, so this
	// mutation would never diverge and a test asserting it did would be lying about what it
	// proved (chreadAssertGuardMatters' own "the fixture does not exercise it" failure mode would
	// catch exactly this, correctly, every run). today_single_pass_ch_sql.go's own header comment
	// already states uniqExact "matches that exactly, at every scale" — proven at real scale by
	// chdash_scale_equivalence_test.go/chdash_scale_week_equivalence_test.go, which are
	// deliberately excluded from ordinary CI for the identical reason (10M-row loadtest fixture,
	// CH_SCALE_* env — see those files' own headers). This guard's correctness is therefore
	// proven at the scale where it is MEANINGFUL, not re-asserted here at a scale where it is not.
}
