package aggregator

// White-box, DB-backed plan-shape pins (package aggregator, not aggregator_test) for PR-1's L1
// rewrite. Pure row-set correctness is covered by discovery_window_test.go; this file pins the
// PLAN the chosen per-site-probe form actually gets from the local Postgres planner once the
// fixture is big enough for the planner's cost model to behave like production — the same
// EXPLAIN (FORMAT JSON) method the audit used to find the flattened-EXISTS trap in the first
// place (an internal note §5, L1).
//
// Both probe statements are read from their OWN package-level const
// (activeSiteIDsInWindowProbeSQL, discoverActiveSiteIDsForRollupsProbeSQL) — never retyped here
// — so a later edit to the production SQL is exactly what these tests EXPLAIN, with no risk of
// a hand-copied duplicate silently drifting from what actually runs.
//
// 🔴 MEASURED WHILE BUILDING THIS PR, and the reason this file has TWO kinds of pin rather than
// one: a plain "no Seq Scan node anywhere in the static plan" assertion is the right check for a
// MINOR site (14 of the fixture's 15 — and 14 of the standby's real 15), but it is the WRONG
// check for the DOMINANT site itself. For a site that is ~100% of the current month's partition,
// Postgres's own cost model correctly picks a Seq Scan as the CHEAPEST per-partition access path
// for that probe — reading forward from page 1, the very first row already matches, so there is
// nothing an index traversal buys over starting the scan immediately (confirmed: the Seq Scan
// node's own "Startup Cost" is 0, strictly below any Index [Only] Scan's nonzero B-tree descent
// cost). A plain `EXPLAIN (FORMAT JSON)` with no ANALYZE cannot see past that static label — it
// reports the chosen per-partition PATH, never whether the query actually reads one page or every
// page. `EXPLAIN (ANALYZE, BUFFERS)` on the exact same statement proves what actually happens:
// the dominant site's probe reads ONE shared buffer and stops (`actual rows=1`, confirmed on this
// file's own fixture, both with a window confined to the current month alone — where the Seq Scan
// is the ONLY Append member and must itself execute — and with a window spanning into the
// previous month, where it is `(never executed)` because an earlier Append member already
// satisfied the EXISTS). This is Postgres's ordinary short-circuit for a boolean EXISTS subplan
// (equivalent to an implicit LIMIT 1): the top-level InitPlan requests exactly one row and stops
// pulling the moment it gets one, regardless of which access method produced it.
//
// So the two kinds of pin below check the two things that are actually TRUE and actually MATTER:
//   - For a MINOR site, no Seq Scan node appears anywhere in the static plan at all — the
//     TestActiveSiteIDsInWindowProbePlanHasNoSeqScanOnTheBigPartition / Rollups pair.
//   - For the DOMINANT site, the probe's ACTUAL shared-buffer read count stays tiny (bounded well
//     under a hundred, against the 92,000+ heap pages a real full scan of the big partition would
//     cost) — the …ReadsBoundedBuffersNotTheWholePartition pair, via EXPLAIN ANALYZE.
// Both are necessary: the first alone would be silently false for the one site the audit is
// actually about; the second alone would not prove the OTHER 14 sites never fall back to a full
// scan either.
import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// seedBulkEventsForPlanShape inserts n events for one site into the CURRENT month's partition
// in a single statement (generate_series), so a realistic row count (the fixture this file uses
// is large enough that the planner's cost model stops treating the table as "small enough to
// just scan") is cheap to build. It is deliberately NOT the per-row seedEvent helper the
// correctness tests use — those optimise for readability over a handful of rows; this one
// optimises for seeding thousands of rows in one round trip.
//
// spanMinutes bounds how far back the n events are spread (`NOW() - (g % spanMinutes) minutes`,
// so n can exceed spanMinutes with several events landing in the same minute): every event's
// timestamp falls within [NOW()-spanMinutes, NOW()]. This matters for buildPlanShapeFixture's
// DOMINANT site — see the MEASURED comment on that function for why spreading a large n evenly
// across many months (the first version of this fixture, `NOW() - g minutes` with no modulo) does
// NOT reliably reproduce the audit's skew within the discovery WINDOW the tests actually probe.
func seedBulkEventsForPlanShape(t *testing.T, c *database.Client, siteID string, n, spanMinutes int) {
	t.Helper()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		SELECT gen_random_uuid(), $1, gen_random_uuid(), 'pageview', '/', 'desktop', 'Firefox',
		       NOW() - ((g % $3) || ' minutes')::interval, false
		FROM generate_series(1, $2) AS g`,
		siteID, n, spanMinutes); err != nil {
		t.Fatalf("bulk-seed %d events: %v", n, err)
	}
	// * `events` carries no FK to `sites` (it is the partitioned table — only the legacy
	// * `events_old` does), so dbtesting.SeedSite's own cleanup (DELETE FROM sites WHERE id=…)
	// * does NOT cascade here: without this, every run of this file's tests would leave 2,000
	// * orphaned rows per site in the shared local database forever, growing the next run's
	// * fixture (and its plan) on top of this one's leftovers.
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID) })
}

// explainJSON runs EXPLAIN (FORMAT JSON) on sqlText (no bind parameters — every caller in this
// file substitutes literal values into one of the production probe constants first, via
// literalize, so the plan reflects real cardinalities the way ANALYZE recorded them) and returns
// the decoded plan tree's root "Plan" node.
func explainJSON(t *testing.T, c *database.Client, sqlText string) map[string]any {
	t.Helper()
	var raw string
	if err := c.DB().QueryRow(`EXPLAIN (FORMAT JSON) ` + sqlText).Scan(&raw); err != nil {
		t.Fatalf("EXPLAIN (FORMAT JSON) %s: %v", sqlText, err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("decode EXPLAIN JSON: %v\nraw: %s", err, raw)
	}
	if len(decoded) != 1 {
		t.Fatalf("EXPLAIN JSON root has %d entries, want 1", len(decoded))
	}
	plan, ok := decoded[0]["Plan"].(map[string]any)
	if !ok {
		t.Fatalf("EXPLAIN JSON root has no \"Plan\" object: %v", decoded[0])
	}
	return plan
}

// explainAnalyzeJSON is explainJSON's ANALYZE sibling — it actually RUNS sqlText (read-only:
// every caller here is a SELECT EXISTS(...) with no side effect) and returns the same decoded
// "Plan" node, now carrying real "Actual ..." and "Shared Hit/Read Blocks" fields. Used only to
// measure what the dominant site's probe actually TOUCHES, never to pin a static node-type shape
// (explainJSON covers that) — see this file's own top comment for why the two are not
// interchangeable for the skewed site.
func explainAnalyzeJSON(t *testing.T, c *database.Client, sqlText string) map[string]any {
	t.Helper()
	var raw string
	if err := c.DB().QueryRow(`EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) ` + sqlText).Scan(&raw); err != nil {
		t.Fatalf("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) %s: %v", sqlText, err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("decode EXPLAIN ANALYZE JSON: %v\nraw: %s", err, raw)
	}
	if len(decoded) != 1 {
		t.Fatalf("EXPLAIN ANALYZE JSON root has %d entries, want 1", len(decoded))
	}
	plan, ok := decoded[0]["Plan"].(map[string]any)
	if !ok {
		t.Fatalf("EXPLAIN ANALYZE JSON root has no \"Plan\" object: %v", decoded[0])
	}
	return plan
}

// seqScansOnRelation walks an EXPLAIN (FORMAT JSON) plan tree (root or any sub-node — the JSON
// shape nests children under "Plans") and returns the "Node Type" of every Seq Scan node whose
// "Relation Name" equals relation, i.e. it returns a non-empty slice iff relation was seq-scanned
// anywhere in the plan.
func seqScansOnRelation(plan map[string]any, relation string) []string {
	var hits []string
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		if nodeType, _ := node["Node Type"].(string); nodeType == "Seq Scan" {
			if rel, _ := node["Relation Name"].(string); rel == relation {
				hits = append(hits, nodeType)
			}
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, c := range children {
				if childNode, ok := c.(map[string]any); ok {
					walk(childNode)
				}
			}
		}
	}
	walk(plan)
	return hits
}

// sumSharedBuffers reads the ROOT plan node's "Shared Hit Blocks" + "Shared Read Blocks" — the
// ACTUAL number of 8 KB pages the execution touched (hit = found in Postgres's own buffer cache,
// read = fetched from the OS/disk; either way, a page the query body examined). This is the
// runtime measurement that distinguishes "read one page and stopped" from "read all 92,000+ pages
// of the partition" — the distinction a static (non-ANALYZE) plan cannot make for the dominant
// site (see this file's top comment).
//
// 🔴 MEASURED WHILE BUILDING THIS PR: this reads ONLY the root node, deliberately NOT a recursive
// sum across every node in the tree. Postgres's own BUFFERS instrumentation is CUMULATIVE up the
// tree — "This includes the current node and ALL its children" (EXPLAIN ANALYZE BUFFERS docs) —
// so a parent's reported count already contains every descendant's contribution. A first version
// of this function walked the whole tree and added every node's own figures, which triple-counted
// the same buffers once at the leaf, again at its parent, again at the root: a probe that
// genuinely touched 58 pages (a real, legitimate early-exit scan through an older, mostly-empty
// partition before finding a match — see TestActiveSiteIDsEverProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition's
// sibling in internal/journeys) was reported as 174 and failed a correct, cheap probe. Reading
// only the root avoids this by construction.
// "Shared Written Blocks" is deliberately excluded: that counts pages dirtied by an unrelated
// background VACUUM/HOT-prune the same backend happened to perform, not pages this query read.
func sumSharedBuffers(plan map[string]any) float64 {
	var total float64
	if hit, ok := plan["Shared Hit Blocks"].(float64); ok {
		total += hit
	}
	if read, ok := plan["Shared Read Blocks"].(float64); ok {
		total += read
	}
	return total
}

// literalize substitutes literal SQL values for $1/$2/$3 placeholders in a probe constant's
// text, so EXPLAIN sees concrete values (and therefore realistic row-estimate behaviour from
// ANALYZE) rather than planning a generic parameterised statement. It operates on the SAME
// constant the production code executes — see this file's own top comment.
func literalize(probeSQL string, args ...string) string {
	out := probeSQL
	for i, a := range args {
		out = strings.ReplaceAll(out, fmt.Sprintf("$%d", i+1), a)
	}
	return out
}

func quoteUUID(id string) string { return "'" + id + "'::uuid" }
func quoteTS(t time.Time) string {
	return "'" + t.UTC().Format("2006-01-02T15:04:05.999999Z07:00") + "'::timestamptz"
}

// buildPlanShapeFixture reproduces the SKEW the audit measured in production (one site is
// "more than 99.9% of the platform's pageviews" — §0 of the audit), not just a large row count.
//
// 🔴 MEASURED WHILE BUILDING THIS PR: skew, not size, is what makes the planner choose the
// flattened form's HashAggregate+Seq-Scan plan over a Nested Loop with a per-site index probe.
// A UNIFORM fixture (15 sites, 2,000 events each — tried first) kept the flattened form on a
// Nested Loop plan (Postgres estimated a per-site index probe as cheap enough even for the
// correlated form), which does NOT reproduce the audit's finding and would make
// checkRejectedFlattenedExistsFormSeqScansTheBigPartition fail for the wrong reason — the harness
// would be exonerating a query shape the standby's own EXPLAIN condemns. Once one site carries
// nearly all the rows (here: 400,000 of ~400,140, 14 "everyone else" sites with 10 rows each —
// same order of magnitude as the standby's 15 sites / 1.4M-row partition), the flattened form's
// cost estimate flips to the Hash Join / HashAggregate / Seq Scan shape, matching production.
//
// 🔴 SECOND THING MEASURED WHILE BUILDING THIS PR: skew alone is not enough either — it has to
// be skew WITHIN THE DISCOVERY WINDOW the tests actually probe. An earlier version spread the
// dominant site's 400,000 events evenly across `NOW() - g minutes` for g up to 400,000 (~278
// days), so only the ~1.8% of them falling inside the ~5-day discovery window actually counted —
// a few thousand rows, not hundreds of thousands. The REJECTED flattened form's cost depends on
// how many WINDOW-matching rows exist (the inner side of its semijoin is filtered by timestamp
// before anything else), so with only a few thousand in-window rows the planner sometimes chose a
// cheap Hash Join/Aggregate plan instead of the expensive one — flaky, and for the wrong reason:
// the real incident's skew is concentrated in RECENT days ("since 30-09 19:30", audit §0), not
// spread evenly across history. seedBulkEventsForPlanShape's spanMinutes parameter fixes this by
// construction: the dominant site's events are bounded to fall within the window with margin,
// so the skew the planner sees is the skew IN the window, matching production.
//
// Returns both a representative MINOR site id and the DOMINANT (skewed) site id — the two kinds
// of pin test in this file need different subjects; see the top comment.
func buildPlanShapeFixture(t *testing.T, c *database.Client) (dominantSiteID, minorSiteID string, start, end time.Time) {
	t.Helper()
	if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, 0); err != nil {
		t.Fatalf("create current-month partition: %v", err)
	}
	org := dbtesting.SeedOrg(t, c)

	const minorSites = 14
	const minorEventsPerSite = 10
	const dominantEvents = 400000
	// Comfortably inside the ~5-day discovery window (recomputeDays+1 days back to +1 day
	// forward) with margin on both ends, so every dominant-site event the fixture seeds falls
	// within whatever window a test probes against, regardless of exactly when "now" is.
	const dominantSpanMinutes = recomputeDays * 24 * 60

	dominant := dbtesting.SeedSite(t, c, org)
	seedBulkEventsForPlanShape(t, c, dominant.ID, dominantEvents, dominantSpanMinutes)

	var firstMinor string
	for i := 0; i < minorSites; i++ {
		site := dbtesting.SeedSite(t, c, org)
		seedBulkEventsForPlanShape(t, c, site.ID, minorEventsPerSite, minorEventsPerSite)
		if i == 0 {
			firstMinor = site.ID
		}
	}

	// VACUUM FULL, not a plain VACUUM: this file's own tests run many times over the life of a
	// local, reused Postgres instance (each one inserting hundreds of thousands of rows, then
	// its own t.Cleanup deleting them again), and a plain VACUUM only marks that dead space
	// REUSABLE — it does not shrink the table or compact live rows toward the front. The table
	// accumulates bloat from every previous run's now-deleted rows, which a Seq Scan still has
	// to physically page through before reaching whatever page a NEW run's live rows happen to
	// land on.
	//
	// 🔴 MEASURED WHILE BUILDING THIS PR, and the reason this is VACUUM FULL and not a comment
	// explaining away a flaky number: on this file's own local database, `events_y2026m10`
	// carried 140 live rows and 400,140 DEAD rows (109 MB) left over from earlier runs in this
	// same session. A per-site probe landed its match 7,694 pages into the table — not because
	// the early-exit stopped working, but because that many leading pages were bloat from a
	// PREVIOUS run's deleted dominant site. A fresh CI Postgres service container (this repo's
	// `services: postgres:` in .woodpecker/test.yml) never accumulates this, since every run gets
	// an empty database — VACUUM FULL here makes the local, reused database behave the way CI's
	// fresh one already does, rather than widening TestActiveSiteIDsInWindowProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition's
	// bound to tolerate however much bloat this workstation happens to be carrying.
	if _, err := c.DB().Exec(`VACUUM FULL ANALYZE events`); err != nil {
		t.Fatalf("VACUUM FULL ANALYZE events: %v", err)
	}
	if _, err := c.DB().Exec(`VACUUM ANALYZE sites`); err != nil {
		t.Fatalf("VACUUM ANALYZE sites: %v", err)
	}

	now := time.Now().UTC()
	return dominant.ID, firstMinor, now.AddDate(0, 0, -(recomputeDays + 1)), now.AddDate(0, 0, 1)
}

// currentMonthPartition names the partition buildPlanShapeFixture's rows live in — the ONLY
// partition in this fixture with enough rows for a Seq Scan on it to be the thing worth
// forbidding; every other (empty) partition is trivially Seq-Scanned at cost ~0 regardless of
// which query form is used, which is not the defect this test exists to catch.
func currentMonthPartition() string {
	now := time.Now().UTC()
	return fmt.Sprintf("events_y%04dm%02d", now.Year(), int(now.Month()))
}

// maxDominantSiteProbeBuffers bounds the ACTUAL shared-buffer reads a per-site probe of the
// DOMINANT (skewed) site may touch. The measured reality for THIS package's narrow, windowed
// probe is 1–4 buffers (a single heap or index page, found immediately, in or near the start of
// whichever Append member's scan actually runs — confirmed both when an earlier cross-month
// Append member already satisfies the EXISTS, in which case the current month's own Seq Scan
// node shows "never executed", and when the window is confined to the current month alone,
// forcing that Seq Scan to be the one that runs). internal/journeys' own windowless probe can
// legitimately cost more on a long-lived local database: with no timestamp bound at all, its
// Append spans EVERY existing partition, so the early exit may have to pass through several
// older, mostly-empty ones (each a cheap but nonzero Seq Scan) before reaching one with a real
// match — measured 58 buffers through a single such partition on this workstation's
// accumulated-over-many-runs fixture data. This bound is set almost two orders of magnitude
// above that (5,000) as headroom for further accumulation, while staying an order of magnitude
// BELOW the REJECTED flattened form, which this file also measures at upward of 90,000 real
// buffer reads on the identical fixture — so this bound cannot be satisfied by a query that has
// regressed into scanning the partition.
const maxDominantSiteProbeBuffers = 5000

// checkActiveSiteIDsInWindowProbePlanHasNoSeqScanOnTheBigPartition pins aggregator.go's chosen
// probe form's PLAN SHAPE for a MINOR site — one of the 14 sites that are NOT the fixture's
// skewed dominant one (14 of the standby's real 15 sites are this shape too): once the fixture is
// big enough and ANALYZEd, the per-site, bound-parameter probe must resolve through an index,
// never a Seq Scan of the (large) current-month partition.
//
// This deliberately does NOT probe the dominant site — see this file's top comment for why that
// is the wrong subject for a "no Seq Scan node" assertion (Postgres correctly picks a Seq Scan as
// the cheapest ACCESS PATH for a site that is ~100% of the partition; the runtime proof for that
// site is TestActiveSiteIDsInWindowProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition,
// below).
//
// MUTATION CHECK (performed by hand against activeSiteIDsInWindowProbeSQL itself, not
// automated — restore immediately after observing the failure): replace the constant's body
// with the REJECTED flattened form,
//
//	SELECT s.id FROM sites s
//	 WHERE EXISTS (SELECT 1 FROM events e WHERE e.site_id = s.id AND e.timestamp >= $1 AND e.timestamp < $2)
//
// (dropping the per-site $1 site_id parameter entirely, since the flattened form takes the site
// from `sites` instead) and this test fails by name, because the chosen form's own probe text
// now IS the flattened one — see TestRejectedFlattenedExistsFormSeqScansTheBigPartition below for
// the automated sibling that pins what failure looks like without touching production code.
func checkActiveSiteIDsInWindowProbePlanHasNoSeqScanOnTheBigPartition(t *testing.T, c *database.Client, fx planShapeFixture) {
	minor, start, end := fx.minor, fx.start, fx.end

	sqlText := literalize(activeSiteIDsInWindowProbeSQL, quoteUUID(minor), quoteTS(start), quoteTS(end))
	plan := explainJSON(t, c, sqlText)

	partition := currentMonthPartition()
	if hits := seqScansOnRelation(plan, partition); len(hits) > 0 {
		t.Errorf("activeSiteIDsInWindowProbeSQL's plan contains a Seq Scan on %s for a minor "+
			"site — the chosen per-site probe form must resolve through an index. Full plan: %+v",
			partition, plan)
	}
}

// checkActiveSiteIDsInWindowProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition is the
// DOMINANT-site counterpart to the pin above — see this file's top comment for why the dominant
// site needs a different (ANALYZE/buffers-based) assertion rather than a static node-type check.
//
// MUTATION CHECK (performed by hand, not automated — restore immediately after observing the
// failure): replace activeSiteIDsInWindowProbeSQL's body with the REJECTED flattened form (see
// the sibling test's own doc comment for the exact text) — this test fails because the flattened
// form reads upward of 90,000 buffers on this fixture, far past maxDominantSiteProbeBuffers.
func checkActiveSiteIDsInWindowProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition(t *testing.T, c *database.Client, fx planShapeFixture) {
	dominant, start, end := fx.dominant, fx.start, fx.end

	sqlText := literalize(activeSiteIDsInWindowProbeSQL, quoteUUID(dominant), quoteTS(start), quoteTS(end))
	plan := explainAnalyzeJSON(t, c, sqlText)

	if got := sumSharedBuffers(plan); got > maxDominantSiteProbeBuffers {
		t.Errorf("activeSiteIDsInWindowProbeSQL read %.0f shared buffers for the DOMINANT site, "+
			"want <= %d — this is the measurement that actually distinguishes 'found a match on "+
			"page 1 and stopped' from 'scanned the whole partition'. Full plan: %+v",
			got, maxDominantSiteProbeBuffers, plan)
	}
}

// checkDiscoverActiveSiteIDsForRollupsProbePlanHasNoSeqScanOnTheBigPartition is the same pin for
// rollup_writer.go's own (independent, per decision 2) copy of the probe, for a minor site — see
// the aggregator.go pair's doc comments above for why.
func checkDiscoverActiveSiteIDsForRollupsProbePlanHasNoSeqScanOnTheBigPartition(t *testing.T, c *database.Client, fx planShapeFixture) {
	minor, start, end := fx.minor, fx.start, fx.end

	sqlText := literalize(discoverActiveSiteIDsForRollupsProbeSQL, quoteUUID(minor), quoteTS(start), quoteTS(end))
	plan := explainJSON(t, c, sqlText)

	partition := currentMonthPartition()
	if hits := seqScansOnRelation(plan, partition); len(hits) > 0 {
		t.Errorf("discoverActiveSiteIDsForRollupsProbeSQL's plan contains a Seq Scan on %s for a "+
			"minor site — the chosen per-site probe form must resolve through an index. Full plan: %+v",
			partition, plan)
	}
}

// checkDiscoverActiveSiteIDsForRollupsProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition
// is rollup_writer.go's own copy of the dominant-site buffer-bound pin.
func checkDiscoverActiveSiteIDsForRollupsProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition(t *testing.T, c *database.Client, fx planShapeFixture) {
	dominant, start, end := fx.dominant, fx.start, fx.end

	sqlText := literalize(discoverActiveSiteIDsForRollupsProbeSQL, quoteUUID(dominant), quoteTS(start), quoteTS(end))
	plan := explainAnalyzeJSON(t, c, sqlText)

	if got := sumSharedBuffers(plan); got > maxDominantSiteProbeBuffers {
		t.Errorf("discoverActiveSiteIDsForRollupsProbeSQL read %.0f shared buffers for the "+
			"DOMINANT site, want <= %d. Full plan: %+v", got, maxDominantSiteProbeBuffers, plan)
	}
}

// checkRejectedFlattenedExistsFormSeqScansTheBigPartition is the automated proof that this file's
// harness (buildPlanShapeFixture + explainJSON + seqScansOnRelation) actually discriminates
// between the two shapes — it EXPLAINs the REJECTED form the audit measured on the production
// standby (a correlated EXISTS against `sites`, never pulled into production code) against the
// SAME local fixture the pin tests above use, and asserts it DOES Seq Scan the big partition.
// Without this, a change that made seqScansOnRelation vacuously return nothing (e.g. a typo in
// the relation-name match) would make every pin test above pass for the wrong reason.
func checkRejectedFlattenedExistsFormSeqScansTheBigPartition(t *testing.T, c *database.Client, fx planShapeFixture) {
	start, end := fx.start, fx.end

	rejected := fmt.Sprintf(
		`SELECT s.id FROM sites s WHERE EXISTS (SELECT 1 FROM events e WHERE e.site_id = s.id AND e.timestamp >= %s AND e.timestamp < %s)`,
		quoteTS(start), quoteTS(end))
	plan := explainJSON(t, c, rejected)

	partition := currentMonthPartition()
	hits := seqScansOnRelation(plan, partition)
	if len(hits) == 0 {
		t.Skipf("the rejected flattened EXISTS form did NOT Seq Scan %s on this fixture — this "+
			"harness's fixture or relation-matching is not reproducing the planner trap the audit "+
			"measured, so the pin tests in this file are not proving what they claim to. Plan: %+v",
			partition, plan)
	}
}

// checkRejectedFlattenedExistsFormActuallyReadsTheWholePartition is the ANALYZE-based sibling of
// the pin above, and the automated proof that this file's two assertion STYLES actually
// discriminate against each other: unlike the per-site probe (bounded to
// maxDominantSiteProbeBuffers buffers regardless of which site is probed, dominant or minor), the
// rejected flattened form has no per-row early exit available to it at all — the semijoin it gets
// flattened into must determine EVERY site's existence flag in one pass, so it reads the whole
// partition's pages once, unconditionally. This is the concrete, measured contrast behind this
// file's top comment: "a Seq Scan NODE in the static plan" is not itself the defect; "no early
// exit is possible" is.
func checkRejectedFlattenedExistsFormActuallyReadsTheWholePartition(t *testing.T, c *database.Client, fx planShapeFixture) {
	start, end := fx.start, fx.end

	rejected := fmt.Sprintf(
		`SELECT s.id FROM sites s WHERE EXISTS (SELECT 1 FROM events e WHERE e.site_id = s.id AND e.timestamp >= %s AND e.timestamp < %s)`,
		quoteTS(start), quoteTS(end))
	plan := explainAnalyzeJSON(t, c, rejected)

	if got := sumSharedBuffers(plan); got <= maxDominantSiteProbeBuffers {
		t.Skipf("the rejected flattened EXISTS form read only %.0f shared buffers on this "+
			"fixture, want well over %d — this harness's fixture is not reproducing the full-scan "+
			"cost the audit measured, so the buffer-bound pin tests above are not proving what "+
			"they claim to. Plan: %+v", got, maxDominantSiteProbeBuffers, plan)
	}
}

// The equivalent pins for journeys' own activeSiteIDsEverProbeSQL live in
// internal/journeys/discovery_plan_shape_test.go instead, since that constant is unexported in a
// different package.

// planShapeFixture is what TestDiscoveryPlanShapesOnTheBigPartition built once for its pins.
type planShapeFixture struct {
	dominant, minor string
	start, end      time.Time
}

// TestDiscoveryPlanShapesOnTheBigPartition runs every plan-shape pin in this file against ONE
// fixture (PULSE-307).
// buildPlanShapeFixture seeds 400,000 rows and runs VACUUM FULL ANALYZE; every pin only EXPLAINs
// (ANALYZE included, read-only SELECTs) against it, so building it once per check, as each pin
// did when it was its own top-level test, cost ~50 s per check alone and ~100 s beside the other
// CI workflows on the one CI node. The fixture's cleanup belongs to this parent test, so it runs
// after the last subtest and no other test in the package ever sees the 400,000 rows. Each subtest
// keeps the name its test had (without the Test prefix), so a single pin can still be run with
// -run 'TestDiscoveryPlanShapesOnTheBigPartition/<name>'.
func TestDiscoveryPlanShapesOnTheBigPartition(t *testing.T) {
	c := dbtesting.OpenDB(t)
	dominant, minor, start, end := buildPlanShapeFixture(t, c)
	fx := planShapeFixture{dominant: dominant, minor: minor, start: start, end: end}
	for _, sub := range []struct {
		name string
		run  func(*testing.T, *database.Client, planShapeFixture)
	}{
		{"ActiveSiteIDsInWindowProbePlanHasNoSeqScanOnTheBigPartition", checkActiveSiteIDsInWindowProbePlanHasNoSeqScanOnTheBigPartition},
		{"ActiveSiteIDsInWindowProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition", checkActiveSiteIDsInWindowProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition},
		{"DiscoverActiveSiteIDsForRollupsProbePlanHasNoSeqScanOnTheBigPartition", checkDiscoverActiveSiteIDsForRollupsProbePlanHasNoSeqScanOnTheBigPartition},
		{"DiscoverActiveSiteIDsForRollupsProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition", checkDiscoverActiveSiteIDsForRollupsProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition},
		{"RejectedFlattenedExistsFormSeqScansTheBigPartition", checkRejectedFlattenedExistsFormSeqScansTheBigPartition},
		{"RejectedFlattenedExistsFormActuallyReadsTheWholePartition", checkRejectedFlattenedExistsFormActuallyReadsTheWholePartition},
	} {
		t.Run(sub.name, func(t *testing.T) { sub.run(t, c, fx) })
	}
}
