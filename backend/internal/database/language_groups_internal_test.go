package database

// PULSE-173: white-box (package database, not database_test) so this file can reach the
// unexported dimensionRatesQuery/dimensionRatesSpec/languageGroupStatsQuery — the shared
// machinery GetLanguageGroupStats and GetLanguageStats both compose (dimension_rates.go) — as
// the ORACLE for "the group's own numbers equal a direct query over the group, not a
// recombination of the flat rows". It cannot import internal/database/dbtesting (that package
// imports database, and an in-package _test.go importing it back is a cycle Go's tooling
// refuses at build time — verified directly against this repo's build), so it opens its own
// throwaway connection and seeds the couple of tables it needs by hand instead.

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
)

// openInternalTestClient is dbtesting.OpenDB's white-box equivalent — same env var, same
// skip-if-unset contract, no schema stubs (this file only touches organizations/sites/events,
// which a migrated test database already has).
func openInternalTestClient(t *testing.T) *Client {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("ping: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewClientFromDB(db)
}

func seedInternalSite(t *testing.T, c *Client) string {
	t.Helper()
	orgID := uuid.New().String()
	if _, err := c.DB().Exec(`INSERT INTO organizations (id, name, slug, created_at, updated_at) VALUES ($1, 'Test Org', $2, NOW(), NOW())`, orgID, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM organizations WHERE id = $1`, orgID) })

	siteID := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO sites (id, user_id, organization_id, domain, name, slug)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		siteID, uuid.New().String(), orgID, "test-"+siteID+".example.com", "Test Site "+siteID, "test-"+siteID,
	); err != nil {
		t.Fatalf("insert site: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM sites WHERE id = $1`, siteID) })
	return siteID
}

func ensureInternalEventsPartitions(t *testing.T, c *Client) {
	t.Helper()
	for _, monthsAhead := range []int{-2, -1, 0, 1} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create events partition (months_ahead=%d): %v", monthsAhead, err)
		}
	}
}

// seedInternalEvent inserts one pageview with no beacon (duration/engaged_duration both NULL),
// so PageTimeExpr derives its time on page purely from the gap to the NEXT pageview in the same
// session (dimension_rates.go's RowDwellExpr/PageTimeExpr) — the same construction
// TestDimensionRatesTieOutWithHeadline uses.
func seedInternalEvent(t *testing.T, c *Client, siteID, sessionID, visitorID, language string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	var lang interface{}
	if language != "" {
		lang = language
	}
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, browser, timestamp, language, excluded)
		VALUES ($1, $2, $3, $4, 'pageview', '/', 'desktop', 'Edge', $5, $6, false)`,
		id, siteID, sessionID, visitorID, ts, lang,
	); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

// languageGroupOracleSpec is a SINGLE-LEVEL dimensionRatesSpec grouped by the exact same
// LanguageGroupKeyExpr the grouped query composes — i.e. what GetLanguageStats's own machinery
// would give if asked to group by language_group instead of the raw language. It shares every
// constant (VisitMarksCTE, VisitPropsCTE, LanguageGroupKeyExpr) with the production query, so
// the two cannot disagree about what a visit is; only the grouping SHAPE differs (one level vs
// GetLanguageGroupStats' two).
func languageGroupOracleSpec() dimensionRatesSpec {
	return dimensionRatesSpec{
		selectExprs: LanguageGroupKeyExpr + ` as language_group`,
		outCols:     `sl.language_group`,
		nDims:       1,
		rawCols:     `language`,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       `LIMIT $4`,
	}
}

// TestLanguageGroupStatsMatchesDirectGroupQuery proves GetLanguageGroupStats' own group-level
// numbers (pageviews, visitors, bounce_rate, avg_duration) are EXACTLY what a plain, single-level
// dimensionRatesBreakdown query grouped by the same LanguageGroupKeyExpr would give — never a
// recombination of the flat per-locale LanguageStat rows (which the contract explicitly forbids:
// visitors are not additive across locales and rates cannot be averaged without weighting).
//
// This is also the regression test for B3 (PULSE-173 review): the oracle groups its own `slice`
// purely by (language_group, session_id, visit_no) — it never carries the raw `language` column
// into that GROUP BY at all — so it is naturally immune to the double-count the review found, and
// sA below is built specifically to trip it: ONE visit (one session, one visit_no) whose two
// pageviews carry TWO DIFFERENT raw tags of the SAME group (en-US, then en). The buggy query
// grouped its slice by (language_group, language, session_id, visit_no), so sA produced two slice
// rows that both joined the SAME `visits` row at the (language_group)-only level — inflating the
// group's bounce_rate denominator (and double-weighting its duration in the AVG) by counting that
// one visit twice. The fixed query cannot do this: sA is folded into one row before the join.
func TestLanguageGroupStatsMatchesDirectGroupQuery(t *testing.T) {
	c := openInternalTestClient(t)
	ensureInternalEventsPartitions(t, c)
	siteID := seedInternalSite(t, c)
	base := time.Now().Add(-3 * time.Hour)

	// "en" group: a 2-pageview visit carrying TWO DIFFERENT member tags (en-US, then bare
	// "en") — the shape that trips the double-count — plus one single-page bounce under a
	// third raw tag in the same group.
	sA := uuid.New().String()
	seedInternalEvent(t, c, siteID, sA, uuid.New().String(), "en-US", base)
	seedInternalEvent(t, c, siteID, sA, "", "en", base.Add(60*time.Second))
	seedInternalEvent(t, c, siteID, uuid.New().String(), uuid.New().String(), "en-GB", base.Add(5*time.Minute))
	seedInternalEvent(t, c, siteID, uuid.New().String(), uuid.New().String(), "en", base.Add(10*time.Minute))

	// "fr" group: one 2-pageview visit, 30s apart.
	sD := uuid.New().String()
	seedInternalEvent(t, c, siteID, sD, uuid.New().String(), "fr-FR", base.Add(20*time.Minute))
	seedInternalEvent(t, c, siteID, sD, "", "fr-FR", base.Add(20*time.Minute+30*time.Second))

	start, end := base.Add(-time.Hour), base.Add(time.Hour)
	ctx := context.Background()

	got, err := c.GetLanguageGroupStats(ctx, siteID, start, end, 50, nil)
	if err != nil {
		t.Fatalf("GetLanguageGroupStats: %v", err)
	}

	oracleQuery, _ := dimensionRatesBreakdown(languageGroupOracleSpec()).query(nil, nil, nil)
	rows, err := c.getDB().QueryContext(ctx, oracleQuery, siteID, start, end, 50)
	if err != nil {
		t.Fatalf("oracle query: %v", err)
	}
	defer rows.Close()

	type oracleRow struct {
		pageviews            int
		visitors             int
		bounceRate, avgDur   sql.NullFloat64
		hasBounce, hasAvgDur bool
	}
	oracle := map[string]oracleRow{}
	for rows.Next() {
		var key string
		var pv, vis int
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(&key, &pv, &vis, &bounce, &dur); err != nil {
			t.Fatalf("scan oracle row: %v", err)
		}
		oracle[key] = oracleRow{pageviews: pv, visitors: vis, bounceRate: bounce, avgDur: dur}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("oracle rows: %v", err)
	}

	if len(oracle) == 0 {
		t.Fatal("oracle query returned no groups — the fixture or the query text is wrong")
	}

	for _, g := range got {
		o, ok := oracle[g.Language]
		if !ok {
			t.Errorf("group %q from GetLanguageGroupStats has no oracle row at all", g.Language)
			continue
		}
		if o.pageviews != g.Pageviews {
			t.Errorf("group %q: pageviews = %d, oracle (direct group query) says %d", g.Language, g.Pageviews, o.pageviews)
		}
		if o.visitors != g.Visitors {
			t.Errorf("group %q: visitors = %d, oracle says %d", g.Language, g.Visitors, o.visitors)
		}
		switch {
		case !o.bounceRate.Valid && g.BounceRate != nil:
			t.Errorf("group %q: bounce_rate = %v, oracle says NULL", g.Language, *g.BounceRate)
		case o.bounceRate.Valid && (g.BounceRate == nil || abs(o.bounceRate.Float64-*g.BounceRate) > 0.01):
			t.Errorf("group %q: bounce_rate = %v, oracle says %v", g.Language, g.BounceRate, o.bounceRate.Float64)
		}
		switch {
		case !o.avgDur.Valid && g.AvgDuration != nil:
			t.Errorf("group %q: avg_duration = %v, oracle says NULL", g.Language, *g.AvgDuration)
		case o.avgDur.Valid && (g.AvgDuration == nil || abs(o.avgDur.Float64-*g.AvgDuration) > 0.01):
			t.Errorf("group %q: avg_duration = %v, oracle says %v", g.Language, g.AvgDuration, o.avgDur.Float64)
		}
	}

	// The reverse direction: every oracle group must also appear in GetLanguageGroupStats'
	// output, or one of the two aggregation branches is silently dropping a group.
	if len(got) != len(oracle) {
		t.Errorf("GetLanguageGroupStats returned %d groups, oracle returned %d", len(got), len(oracle))
	}

	// sA's two-tags-in-one-visit shape must still show up correctly at the MEMBER level: both
	// raw tags present, each carrying its own row — the group-level fix must not collapse them.
	var enGroup *LanguageGroupStat
	for _, g := range got {
		if g.Language == "en" {
			enGroup = g
		}
	}
	if enGroup == nil {
		t.Fatal("no \"en\" group in GetLanguageGroupStats' output")
	}
	wantMembers := map[string]bool{"en-US": true, "en": true, "en-GB": true}
	for _, m := range enGroup.Members {
		delete(wantMembers, m)
	}
	if len(wantMembers) != 0 {
		t.Errorf("en.Members = %v, missing %v — sA's two tags (en-US, en) must both survive the fix", enGroup.Members, wantMembers)
	}

	wantEn, ok := oracle["en"]
	if !ok || wantEn.visitors != 3 || wantEn.pageviews != 4 {
		t.Fatalf("fixture sanity check failed: oracle en group = %+v, want visitors=3 pageviews=4", wantEn)
	}
	wantFr, ok := oracle["fr"]
	if !ok || wantFr.visitors != 1 || wantFr.pageviews != 2 {
		t.Fatalf("fixture sanity check failed: oracle fr group = %+v, want visitors=1 pageviews=2", wantFr)
	}
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

// TestLanguageGroupStatsQueryPlan EXPLAINs GetLanguageGroupStats' two-aggregations-over-one-scan
// query next to the flat per-locale query (dimensionRatesQuery over the plain `language`
// dimension, the same shape GetLanguageStats runs) over an IDENTICAL fixture, and fails only if
// either statement errors — its purpose is the printed plan (`-v`), which the PR/report quotes,
// not a structural assertion on the planner's own choices (those are the planner's to make, and
// asserting on them makes the test flaky across Postgres versions). See PULSE-162: the dashboard
// is already the bottleneck at scale, so a card whose grouped view secretly cost TWO scans
// instead of one would make it worse. Read the plan for a single `CTE visit_marks` materialised
// once (one `Index Scan` on the events partition) and an `Append` of two `GroupAggregate`
// branches each reading `CTE Scan on visit_marks` — never two separate scans of events.
func TestLanguageGroupStatsQueryPlan(t *testing.T) {
	c := openInternalTestClient(t)
	ensureInternalEventsPartitions(t, c)
	siteID := seedInternalSite(t, c)
	base := time.Now().Add(-3 * time.Hour)

	for i, tag := range []string{"en-US", "en-GB", "en", "fr-FR", "nl-NL", "de-DE"} {
		seedInternalEvent(t, c, siteID, uuid.New().String(), uuid.New().String(), tag, base.Add(time.Duration(i)*time.Minute))
	}
	start, end := base.Add(-time.Hour), base.Add(time.Hour)

	groupedQuery, groupedArgs := languageGroupStatsQuery(nil)
	groupedArgs = append([]interface{}{siteID, start, end}, groupedArgs...)
	explainGrouped, err := explainQuery(c, groupedQuery, groupedArgs)
	if err != nil {
		t.Fatalf("EXPLAIN GetLanguageGroupStats' query: %v", err)
	}
	t.Logf("GetLanguageGroupStats (two aggregations over one shared scan) plan:\n%s", explainGrouped)

	flatSpec := dimensionRatesSpec{
		selectExprs: `COALESCE(language, 'Unknown') as language`,
		outCols:     `sl.language`,
		nDims:       1,
		rawCols:     `language`,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       `LIMIT $4`,
	}
	flatQuery := dimensionRatesQuery(flatSpec)
	explainFlat, err := explainQuery(c, flatQuery, []interface{}{siteID, start, end, 50})
	if err != nil {
		t.Fatalf("EXPLAIN GetLanguageStats' query: %v", err)
	}
	t.Logf("GetLanguageStats (flat, today's query) plan:\n%s", explainFlat)
}

func explainQuery(c *Client, query string, args []interface{}) (string, error) {
	rows, err := c.getDB().Query("EXPLAIN "+query, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	out := ""
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return "", err
		}
		out += line + "\n"
	}
	return out, rows.Err()
}
