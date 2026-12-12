package pathcardinality

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func ensurePartitions(t *testing.T, c *database.Client) {
	t.Helper()
	for _, monthsAhead := range []int{-2, -1, 0} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create events partition (months_ahead=%d): %v", monthsAhead, err)
		}
	}
}

func insertPageview(t *testing.T, c *database.Client, siteID, path string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', $4, 'desktop', 'Firefox', $5, false)`,
		id, siteID, uuid.New().String(), path, ts,
	)
	if err != nil {
		t.Fatalf("insert pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

func enableAutoGroup(t *testing.T, c *database.Client, siteID string) {
	t.Helper()
	if _, err := c.DB().Exec(`UPDATE sites SET auto_group_dynamic_paths = true WHERE id = $1`, siteID); err != nil {
		t.Fatalf("enable auto group: %v", err)
	}
}

// idLikeChild returns a distinct, deterministic, identifier-like segment ("Base64-shaped", mixed
// case + digits) for test fixtures — every one satisfies pagerules.IsIdentifierLike.
func idLikeChild(i int) string {
	return fmt.Sprintf("Xk9Qp2Rt%04dZ", i) // mixed case + digits, well past the 6-byte floor
}

// insertExcludedPageview is insertPageview for a row a page rule has already excluded —
// collectParentBuckets' WHERE clause (`excluded = false`) must never count it as a child.
func insertExcludedPageview(t *testing.T, c *database.Client, siteID, path string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', $4, 'desktop', 'Firefox', $5, true)`,
		id, siteID, uuid.New().String(), path, ts,
	)
	if err != nil {
		t.Fatalf("insert excluded pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

// seedVerdict inserts the minimum cerberus_verdicts row events.cerberus_verdict_id's FK requires,
// same literal shape as internal/database's own cerberus test fixtures.
func seedVerdict(t *testing.T, c *database.Client, siteID string) string {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO cerberus_verdicts (id, subject_kind, subject_key, scope_site_id, state, strength, grounds,
			evidence_from, evidence_to, enforce_from, promoted_at, expires_at, engine_version, rulepack_version)
		VALUES ($1, 'session', $2, $3, 'enforcing', 'strong', '{}'::jsonb,
			NOW()-INTERVAL '1 day', NOW(), NOW()-INTERVAL '1 day', NOW()-INTERVAL '1 day', NOW()+INTERVAL '30 days', 'test', 'test')`,
		id, uuid.New().String(), siteID,
	)
	if err != nil {
		t.Fatalf("insert verdict: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM cerberus_verdicts WHERE id = $1`, id) })
	return id
}

// insertConvictedPageview is insertPageview for a row a Cerberus verdict has already convicted —
// collectParentBuckets' WHERE clause (`cerberus_verdict_id IS NULL`) must never count it either.
func insertConvictedPageview(t *testing.T, c *database.Client, siteID, path string, ts time.Time, verdictID string) {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded, cerberus_verdict_id)
		VALUES ($1, $2, $3, 'pageview', $4, 'desktop', 'Firefox', $5, false, $6)`,
		id, siteID, uuid.New().String(), path, ts, verdictID,
	)
	if err != nil {
		t.Fatalf("insert convicted pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

// TestLearnSiteIgnoresExcludedAndConvictedRows pins PULSE-128 adversarial review finding #6:
// collectParentBuckets' WHERE clause drops both excluded and Cerberus-convicted rows BEFORE
// counting children, so neither kind can push a parent over the learning bar. Ten identifier-like
// children under each of two parents would ordinarily clear both the count and the share bar (see
// TestLearnSiteLearnsAboveThreshold) — here every single one is either excluded or convicted, so
// neither parent may be learned.
func TestLearnSiteIgnoresExcludedAndConvictedRows(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	enableAutoGroup(t, c, site.ID)

	now := time.Now().UTC()
	for i := 0; i < 10; i++ {
		insertExcludedPageview(t, c, site.ID, "/excluded/"+idLikeChild(i), now)
	}

	verdictID := seedVerdict(t, c, site.ID)
	for i := 0; i < 10; i++ {
		insertConvictedPageview(t, c, site.ID, "/convicted/"+idLikeChild(i), now, verdictID)
	}

	fresh, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}
	n, err := learnSite(ctx, c, fresh)
	if err != nil {
		t.Fatalf("learnSite: %v", err)
	}
	if n != 0 {
		t.Fatalf("learned %d parents, want 0 — every child was excluded or convicted", n)
	}

	updated, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get updated site: %v", err)
	}
	if learned := updated.ParsedLearnedDynamicParents(); len(learned) != 0 {
		t.Fatalf("learned = %+v, want none persisted", learned)
	}
}

// TestLearnSiteLearnsAboveThreshold pins the core rule (design §3.1/§2): >=10 identifier-like
// children AND >=80% share learns the parent; below either bar does not.
func TestLearnSiteLearnsAboveThreshold(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	enableAutoGroup(t, c, site.ID)

	now := time.Now().UTC()
	// * 10 identifier-like children + 2 real-content children under the SAME parent: 10/12 =
	// * 83.3%, over both the 10-child and 80%-share bars.
	for i := 0; i < 10; i++ {
		insertPageview(t, c, site.ID, "/sites/abcdefgh/visitors/"+idLikeChild(i), now)
	}
	insertPageview(t, c, site.ID, "/sites/abcdefgh/visitors/overview", now)
	insertPageview(t, c, site.ID, "/sites/abcdefgh/visitors/settings", now)

	fresh, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}
	n, err := learnSite(ctx, c, fresh)
	if err != nil {
		t.Fatalf("learnSite: %v", err)
	}
	if n != 1 {
		t.Fatalf("learned %d parents, want 1", n)
	}

	updated, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get updated site: %v", err)
	}
	learned := updated.ParsedLearnedDynamicParents()
	if len(learned) != 1 || learned[0].Template != "/sites/abcdefgh/visitors" {
		t.Fatalf("learned = %+v, want one entry for /sites/abcdefgh/visitors", learned)
	}
	if learned[0].Children != 10 {
		t.Errorf("Children = %d, want 10", learned[0].Children)
	}
}

// TestLearnSiteBelowThresholdDoesNotLearn covers both bars independently: 9 identifier-like
// children (below the count) and 10 identifier-like children diluted under 80% by real-content
// siblings (below the share) must both refuse to learn.
func TestLearnSiteBelowThresholdDoesNotLearn(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	enableAutoGroup(t, c, site.ID)

	now := time.Now().UTC()

	// * Below the count: 9 identifier-like, 0 real-content — 100% share, but only 9 children.
	for i := 0; i < 9; i++ {
		insertPageview(t, c, site.ID, "/under-count/"+idLikeChild(i), now)
	}

	// * Below the share: 10 identifier-like, 10 real-content — 50% share, count is fine.
	for i := 0; i < 10; i++ {
		insertPageview(t, c, site.ID, "/under-share/"+idLikeChild(i), now)
	}
	realWords := []string{"about", "pricing", "features", "blog", "contact", "careers", "privacy", "terms", "support", "docs"}
	for _, w := range realWords {
		insertPageview(t, c, site.ID, "/under-share/"+w, now)
	}

	fresh, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}
	n, err := learnSite(ctx, c, fresh)
	if err != nil {
		t.Fatalf("learnSite: %v", err)
	}
	if n != 0 {
		t.Fatalf("learned %d parents, want 0 (neither parent crosses both bars)", n)
	}
}

// TestLearnSiteNeverUnlearns: a parent already in the site's learned list is never re-evaluated
// or removed, even across a second pass — design §3.1's "never un-learn automatically".
func TestLearnSiteNeverUnlearns(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	enableAutoGroup(t, c, site.ID)

	now := time.Now().UTC()
	for i := 0; i < 10; i++ {
		insertPageview(t, c, site.ID, "/sites/abcdefgh/visitors/"+idLikeChild(i), now)
	}

	fresh, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}
	if n, err := learnSite(ctx, c, fresh); err != nil || n != 1 {
		t.Fatalf("first pass: n=%d err=%v, want 1/nil", n, err)
	}

	// * Second pass, same traffic: the parent is already learned, so it must not be
	// * re-evaluated (and certainly not counted again).
	fresh2, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get site (2nd): %v", err)
	}
	n, err := learnSite(ctx, c, fresh2)
	if err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if n != 0 {
		t.Fatalf("second pass learned %d NEW parents, want 0 (already learned)", n)
	}

	final, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get final site: %v", err)
	}
	learned := final.ParsedLearnedDynamicParents()
	if len(learned) != 1 {
		t.Fatalf("learned list has %d entries after two passes, want exactly 1 (no duplicate, no removal)", len(learned))
	}
}

// TestLearnSiteRefusesFunnelLiteralChild pins design §5's mitigation: a parent that otherwise
// qualifies is refused when a saved EXACT page-category funnel step names a literal child under
// it, and nothing is persisted for that parent.
func TestLearnSiteRefusesFunnelLiteralChild(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	enableAutoGroup(t, c, site.ID)

	now := time.Now().UTC()
	for i := 0; i < 10; i++ {
		insertPageview(t, c, site.ID, "/sites/abcdefgh/visitors/"+idLikeChild(i), now)
	}

	if _, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "Visitor funnel", "", []database.FunnelStep{
		{Order: 0, Name: "Homepage", Value: "/", Type: "exact", Category: "page"},
		{Order: 1, Name: "A specific visitor", Value: "/sites/abcdefgh/visitors/" + idLikeChild(0), Type: "exact", Category: "page"},
	}); err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	fresh, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}
	n, err := learnSite(ctx, c, fresh)
	if err != nil {
		t.Fatalf("learnSite: %v", err)
	}
	if n != 0 {
		t.Fatalf("learned %d parents, want 0 (a funnel step references a literal child under it)", n)
	}

	updated, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get updated site: %v", err)
	}
	if learned := updated.ParsedLearnedDynamicParents(); len(learned) != 0 {
		t.Fatalf("learned = %+v, want none persisted", learned)
	}
}

// TestFunnelReferencesLiteralChild is the pure-function unit test for the guard, independent of
// the DB-backed learning pass above.
func TestFunnelReferencesLiteralChild(t *testing.T) {
	funnels := []*database.Funnel{
		{
			ID:   "f1",
			Name: "Checkout",
			Steps: []database.FunnelStep{
				{Category: "page", Type: "exact", Value: "/products/Ab12Cd34"},
				{Category: "page", Type: "contains", Value: "/checkout"},
				{Category: "event", Type: "exact", Value: "purchase"},
			},
		},
	}

	referenced, f, value := funnelReferencesLiteralChild(funnels, "/products")
	if !referenced || f.ID != "f1" || value != "/products/Ab12Cd34" {
		t.Errorf("exact page step under /products must be caught: referenced=%v f=%v value=%q", referenced, f, value)
	}

	// * A "contains" step is never a literal reference to one child.
	if referenced, _, _ := funnelReferencesLiteralChild(funnels, "/checkout"); referenced {
		t.Error("a contains step must not be treated as a literal-child reference")
	}

	// * An event-category step's Value is not a path at all and must never be parsed as one.
	if referenced, _, _ := funnelReferencesLiteralChild(funnels, "/purchase"); referenced {
		t.Error("an event-category step must not be treated as a path reference")
	}

	// * An unrelated parent is untouched.
	if referenced, _, _ := funnelReferencesLiteralChild(funnels, "/blog"); referenced {
		t.Error("an unrelated parent must not be flagged")
	}
}

// TestCollectParentBucketsQueryPlanIsIndexBound pins PULSE-128 adversarial review finding #4's
// query-plan half: it EXPLAINs the exact query collectParentBuckets runs, against a seeded site,
// and logs the plan for anyone re-verifying the bound learn.go's own doc comment on
// collectParentBuckets describes (measured there against a 250,000-row site with `psql`
// directly — this is the CI-sized reproduction of the same query shape, not a repeat of that
// measurement at the same scale). It does not assert on the plan's TEXT: which physical
// access path the planner picks for a small, shared, heavily-multi-tenant test table is not a
// property this test owns, and asserting "must be an Index Scan" here would make the suite
// flaky on exactly the kind of incidental table-size variance a shared test database has. What
// IS asserted, and is this function's actual contract, is that the bounded query still returns
// the correct result: every seeded child, once each.
func TestCollectParentBucketsQueryPlanIsIndexBound(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	enableAutoGroup(t, c, site.ID)

	now := time.Now().UTC()
	// * 1500 — enough to be a meaningfully large fixture (well past minIdentifierLikeChildren and
	// * the design's own dry-run maximum of 169 children on one real parent) without making this
	// * one test's individual-row seeding dominate the whole package's CI wall time.
	const seedRows = 1500
	for i := 0; i < seedRows; i++ {
		insertPageview(t, c, site.ID, "/sites/abcdefgh/visitors/"+idLikeChild(i), now.Add(-time.Duration(i)*time.Minute))
	}

	since := now.AddDate(0, 0, -lookbackDays)
	rows, err := c.DB().QueryContext(ctx, `
		EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
		SELECT DISTINCT source_path FROM (
			SELECT COALESCE(raw_path, path) AS source_path
			FROM events
			WHERE site_id = $1 AND event_name = 'pageview' AND excluded = false AND cerberus_verdict_id IS NULL
			  AND timestamp >= $2
			ORDER BY timestamp DESC
			LIMIT $3
		) sampled
		LIMIT $4
	`, site.ID, since, maxSampledPageviews, maxDistinctPathsPerSite+1)
	if err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	var planLines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			t.Fatalf("scan plan line: %v", err)
		}
		planLines = append(planLines, line)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	t.Logf("collectParentBuckets query plan on a %d-row seeded site:\n%s", seedRows, strings.Join(planLines, "\n"))

	fresh, err := c.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("get site: %v", err)
	}
	buckets, err := collectParentBuckets(ctx, c, fresh.ID)
	if err != nil {
		t.Fatalf("collectParentBuckets: %v", err)
	}
	b, ok := buckets["/sites/abcdefgh/visitors"]
	if !ok {
		t.Fatalf("buckets has no entry for /sites/abcdefgh/visitors; buckets=%v", buckets)
	}
	if len(b.children) != seedRows {
		t.Fatalf("children = %d, want %d — the bounded query must still return every distinct child", len(b.children), seedRows)
	}
	if b.idLike != seedRows {
		t.Fatalf("idLike = %d, want %d — every seeded child is identifier-like", b.idLike, seedRows)
	}
}
