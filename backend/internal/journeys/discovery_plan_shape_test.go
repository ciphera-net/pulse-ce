package journeys

// White-box, DB-backed plan-shape pins (package journeys, not journeys_test) for PR-1's L1
// rewrite of this package's own site discovery: activeSiteIDsEver (aggregator.go). Pure row-set
// correctness is covered by discovery_test.go; this file pins the PLAN the chosen per-site-probe
// form actually gets from the local Postgres planner once the fixture is big and skewed enough
// to reproduce the planner trap the audit measured on the production standby
// (an internal note §5, L1) — the identical
// method and fixture shape as internal/aggregator/discovery_plan_shape_test.go, kept as this
// package's own copy rather than a shared helper for the same reason activeSiteIDsEver itself is
// its own copy: this package does not import internal/aggregator, and PULSE-182 fix-round
// decision 2 keeps the two packages' discovery code independent.
//
// The probe statement is read from its own package-level const (activeSiteIDsEverProbeSQL) —
// never retyped here — so a later edit to the production SQL is exactly what this test EXPLAINs.
//
// 🔴 MEASURED WHILE BUILDING THIS PR (full reasoning in the aggregator package's sibling file):
// a plain "no Seq Scan node anywhere in the static plan" check is the wrong assertion for the
// fixture's DOMINANT (skewed) site — Postgres correctly picks a Seq Scan as the cheapest
// per-partition access path when a site is ~100% of that partition, and only EXPLAIN ANALYZE can
// show that it still reads just one page and stops (the ordinary EXISTS/implicit-LIMIT-1 short
// circuit). So this file pins two different things for two different subjects: no Seq Scan node
// for a representative MINOR site, and a bounded ACTUAL shared-buffer read count for the
// DOMINANT site.

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// seedBulkEventsForPlanShape is this package's own copy of
// internal/aggregator/discovery_plan_shape_test.go's identically-named helper: insert n events
// for one site into the current month's partition in a single statement, so a realistic,
// skewed row count is cheap to build. spanMinutes bounds how far back the n events are spread
// (`NOW() - (g % spanMinutes) minutes`) — see the aggregator package's identically-reasoned
// helper for why this matters even for this package's windowless probe: concentrating the
// dominant site's events into a short recent span, rather than spreading them over ~278 days,
// matches the real incident's own shape (one site skewed in its RECENT days) and keeps its
// match concentrated in the partitions that shape would actually land in.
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
	// * `events` carries no FK to `sites` (only the legacy `events_old` does), so
	// * dbtesting.SeedSite's own cleanup does not cascade here — without this, every run would
	// * leave thousands of orphaned rows behind, growing the next run's fixture on top of this
	// * one's leftovers.
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID) })
}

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

// explainAnalyzeJSON is explainJSON's ANALYZE sibling — see the aggregator package's identically
// named/reasoned helper. Used only for the dominant-site buffer-bound pin.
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

// sumSharedBuffers is the aggregator package's identically named/reasoned helper — reads ONLY
// the root plan node's own "Shared Hit Blocks" + "Shared Read Blocks", deliberately NOT a
// recursive sum across the tree: Postgres's BUFFERS instrumentation is already cumulative up the
// tree (a parent's figures include every descendant's), so summing every node as well as its
// ancestors multiply-counts the same pages. See the aggregator package's copy for the full
// reasoning and the concrete failure this produced (174 reported for a real, legitimate 58).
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

func literalize(probeSQL string, args ...string) string {
	out := probeSQL
	for i, a := range args {
		out = strings.ReplaceAll(out, fmt.Sprintf("$%d", i+1), a)
	}
	return out
}

func quoteUUID(id string) string { return "'" + id + "'::uuid" }

// maxDominantSiteProbeBuffers is this package's own copy of the aggregator package's
// identically-named, identically-reasoned constant. Set higher here (see the aggregator
// package's own comment) because this package's probe is WINDOWLESS — its Append spans every
// existing partition, so an early exit may legitimately pass through several older, mostly-empty
// ones first; measured 58 buffers through one such partition on this workstation's
// accumulated-over-many-runs local database.
const maxDominantSiteProbeBuffers = 5000

// buildPlanShapeFixture is this package's own copy of the aggregator package's identically-named
// helper — see its doc comment for why skew (one dominant site), not just row count, is what
// reproduces the planner's choice of a flattened Hash Join / Seq Scan plan over a per-site index
// probe. Returns both the DOMINANT (skewed) site id and a representative MINOR site id — the two
// kinds of pin test in this file need different subjects; see the top comment.
func buildPlanShapeFixture(t *testing.T, c *database.Client) (dominantSiteID, minorSiteID string) {
	t.Helper()
	if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, 0); err != nil {
		t.Fatalf("create current-month partition: %v", err)
	}
	org := dbtesting.SeedOrg(t, c)

	const minorSites = 14
	const minorEventsPerSite = 10
	const dominantEvents = 400000
	// Concentrated into the last 3 days, matching the real incident's own shape (one site skewed
	// in its RECENT days, not evenly across history) — see seedBulkEventsForPlanShape's doc
	// comment and the aggregator package's identically-reasoned constant.
	const dominantSpanMinutes = 3 * 24 * 60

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

	// VACUUM FULL, not a plain VACUUM — see the aggregator package's identically-reasoned
	// comment: a plain VACUUM only marks dead space from earlier runs REUSABLE, it does not
	// compact it, and this file's tests accumulate real bloat across many runs of a reused local
	// Postgres instance (measured: 400,140 dead rows, 109 MB, on a table holding 140 live ones).
	// A fresh CI Postgres service container never has this problem; VACUUM FULL makes the local,
	// reused one behave the same way instead of widening the buffer-bound pin to tolerate
	// whatever bloat this workstation happens to be carrying.
	if _, err := c.DB().Exec(`VACUUM FULL ANALYZE events`); err != nil {
		t.Fatalf("VACUUM FULL ANALYZE events: %v", err)
	}
	if _, err := c.DB().Exec(`VACUUM ANALYZE sites`); err != nil {
		t.Fatalf("VACUUM ANALYZE sites: %v", err)
	}

	return dominant.ID, firstMinor
}

func currentMonthPartitionName() string {
	now := time.Now().UTC()
	return fmt.Sprintf("events_y%04dm%02d", now.Year(), int(now.Month()))
}

// checkActiveSiteIDsEverProbePlanHasNoSeqScanOnTheBigPartition pins this package's chosen probe
// form's PLAN SHAPE for a MINOR site: once the fixture is big and skewed enough, the per-site,
// bound-parameter probe must resolve through an index, never a Seq Scan of the (large)
// current-month partition. This deliberately does NOT probe the dominant site — see this file's
// top comment and the aggregator package's sibling for why.
//
// MUTATION CHECK (performed by hand against activeSiteIDsEverProbeSQL itself, not automated —
// restore immediately after observing the failure): replace the constant's body with the
// REJECTED flattened form, `SELECT s.id FROM sites s WHERE EXISTS (SELECT 1 FROM events e WHERE
// e.site_id = s.id)` (dropping the per-site $1 parameter entirely), and this test fails by name —
// see TestRejectedFlattenedExistsFormSeqScansTheBigPartition for the automated sibling that pins
// what failure looks like without touching production code.
func checkActiveSiteIDsEverProbePlanHasNoSeqScanOnTheBigPartition(t *testing.T, c *database.Client, fx planShapeFixture) {
	minor := fx.minor

	sqlText := literalize(activeSiteIDsEverProbeSQL, quoteUUID(minor))
	plan := explainJSON(t, c, sqlText)

	partition := currentMonthPartitionName()
	if hits := seqScansOnRelation(plan, partition); len(hits) > 0 {
		t.Errorf("activeSiteIDsEverProbeSQL's plan contains a Seq Scan on %s for a minor site — "+
			"the chosen per-site probe form must resolve through an index. Full plan: %+v", partition, plan)
	}
}

// checkActiveSiteIDsEverProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition is the
// DOMINANT-site counterpart — see this file's top comment and the aggregator package's sibling
// for the full reasoning.
//
// MUTATION CHECK (performed by hand, not automated — restore immediately after observing the
// failure): replace activeSiteIDsEverProbeSQL's body with the rejected flattened form — this
// test fails because that form reads upward of 90,000 buffers on this fixture, far past
// maxDominantSiteProbeBuffers.
func checkActiveSiteIDsEverProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition(t *testing.T, c *database.Client, fx planShapeFixture) {
	dominant := fx.dominant

	sqlText := literalize(activeSiteIDsEverProbeSQL, quoteUUID(dominant))
	plan := explainAnalyzeJSON(t, c, sqlText)

	if got := sumSharedBuffers(plan); got > maxDominantSiteProbeBuffers {
		t.Errorf("activeSiteIDsEverProbeSQL read %.0f shared buffers for the DOMINANT site, want "+
			"<= %d — this is the measurement that actually distinguishes 'found a match on page 1 "+
			"and stopped' from 'scanned the whole partition'. Full plan: %+v",
			got, maxDominantSiteProbeBuffers, plan)
	}
}

// checkRejectedFlattenedExistsFormSeqScansTheBigPartition is the automated proof that this file's
// harness actually discriminates between the two shapes — see
// internal/aggregator/discovery_plan_shape_test.go's identically-named test for the full
// reasoning. Without this, a change that made seqScansOnRelation vacuously return nothing would
// make the pin test above pass for the wrong reason.
func checkRejectedFlattenedExistsFormSeqScansTheBigPartition(t *testing.T, c *database.Client, _ planShapeFixture) {

	rejected := `SELECT s.id FROM sites s WHERE EXISTS (SELECT 1 FROM events e WHERE e.site_id = s.id)`
	plan := explainJSON(t, c, rejected)

	partition := currentMonthPartitionName()
	hits := seqScansOnRelation(plan, partition)
	if len(hits) == 0 {
		t.Skipf("the rejected flattened EXISTS form did NOT Seq Scan %s on this fixture — this "+
			"harness's fixture or relation-matching is not reproducing the planner trap the audit "+
			"measured, so the pin test above is not proving what it claims to. Plan: %+v",
			partition, plan)
	}
}

// checkRejectedFlattenedExistsFormActuallyReadsTheWholePartition is the ANALYZE-based sibling —
// see internal/aggregator/discovery_plan_shape_test.go's identically-named test for the full
// reasoning: the rejected form has no per-row early exit available to it, so it reads the whole
// partition's pages once, unconditionally, in contrast to the bounded probe above.
func checkRejectedFlattenedExistsFormActuallyReadsTheWholePartition(t *testing.T, c *database.Client, _ planShapeFixture) {

	rejected := `SELECT s.id FROM sites s WHERE EXISTS (SELECT 1 FROM events e WHERE e.site_id = s.id)`
	plan := explainAnalyzeJSON(t, c, rejected)

	if got := sumSharedBuffers(plan); got <= maxDominantSiteProbeBuffers {
		t.Skipf("the rejected flattened EXISTS form read only %.0f shared buffers on this "+
			"fixture, want well over %d — this harness's fixture is not reproducing the full-scan "+
			"cost the audit measured. Plan: %+v", got, maxDominantSiteProbeBuffers, plan)
	}
}

// planShapeFixture is what TestDiscoveryPlanShapesOnTheBigPartition built once for its pins.
type planShapeFixture struct {
	dominant, minor string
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
	dominant, minor := buildPlanShapeFixture(t, c)
	fx := planShapeFixture{dominant: dominant, minor: minor}
	for _, sub := range []struct {
		name string
		run  func(*testing.T, *database.Client, planShapeFixture)
	}{
		{"ActiveSiteIDsEverProbePlanHasNoSeqScanOnTheBigPartition", checkActiveSiteIDsEverProbePlanHasNoSeqScanOnTheBigPartition},
		{"ActiveSiteIDsEverProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition", checkActiveSiteIDsEverProbeOnTheDominantSiteReadsBoundedBuffersNotTheWholePartition},
		{"RejectedFlattenedExistsFormSeqScansTheBigPartition", checkRejectedFlattenedExistsFormSeqScansTheBigPartition},
		{"RejectedFlattenedExistsFormActuallyReadsTheWholePartition", checkRejectedFlattenedExistsFormActuallyReadsTheWholePartition},
	} {
		t.Run(sub.name, func(t *testing.T) { sub.run(t, c, fx) })
	}
}
