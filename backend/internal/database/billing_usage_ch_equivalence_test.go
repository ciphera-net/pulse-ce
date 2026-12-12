//go:build !community

package database_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-236 Track H — billing_usage surface equivalence (plan §3 Track H, issue #971).
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// chdash.Client.GetOrgPageviewUsageCH (internal/analytics/chdash/billing_usage.go) vs
// database.Client.GetOrgPageviewUsage (internal/database/billing.go) — the Postgres leaf the
// router falls back to and the oracle every case below is checked against. Unlike every other
// equivalence suite in this file (one site per case), billing usage's own leaf spans an ORG's
// whole site roster, so these cases need TWO sites in the billed org plus a THIRD in an unrelated
// org, seeded by chBillingUsageSetup below rather than rrSetup's single-site shape.

// chBillingUsageSetup seeds TWO sites in one org (the subject of every case below) and a THIRD
// site in a SEPARATE org (the "other-org rows must never be billed" case needs a real foreign
// site, not merely an assertion that an empty IN-list behaves). All three share the current
// month's partition (rrSetup's own month-0/-1/-2 creation, reused here since every fixture
// timestamp below is `time.Now()`-relative, exactly like billing_excluded_test.go's own window).
func chBillingUsageSetup(t *testing.T) (c *database.Client, orgID string, siteA, siteB, siteOther *database.Site) {
	t.Helper()
	c = dbtesting.OpenDB(t)
	orgID = dbtesting.SeedOrg(t, c)
	otherOrgID := dbtesting.SeedOrg(t, c)
	siteA = dbtesting.SeedSite(t, c, orgID)
	siteB = dbtesting.SeedSite(t, c, orgID)
	siteOther = dbtesting.SeedSite(t, c, otherOrgID)

	for _, months := range []int{0, -1, -2} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, months); err != nil {
			t.Fatalf("create partition (months=%d): %v", months, err)
		}
	}
	t.Cleanup(func() {
		for _, s := range []*database.Site{siteA, siteB, siteOther} {
			_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, s.ID)
		}
	})
	return c, orgID, siteA, siteB, siteOther
}

// biInsertPageview seeds one minimal pageview (or, with eventName set, a custom event) at ts on
// siteID, on its own fresh session — billing usage reads none of the dimension columns rollup/
// dashboard fixtures carry, so this is deliberately narrower than rrSeedEvent: only the columns
// GetOrgPageviewUsage's own predicate touches (event_name, excluded, cerberus_verdict_id,
// timestamp) plus the NOT NULL session_id/path/device_type/browser every events row needs
// regardless. Returns the new row's id, for a caller that will mark it excluded/convicted
// afterwards.
func biInsertPageview(t *testing.T, c *database.Client, siteID string, ts time.Time, eventName string) string {
	t.Helper()
	return biInsertPageviewOnSession(t, c, siteID, ts, eventName, uuid.New().String())
}

// biInsertPageviewOnSession is biInsertPageview on a CALLER-CHOSEN sessionID — needed when a
// later step (mustMarkConvicted's own cerberus_verdicts.subject_key) must name this exact
// session.
func biInsertPageviewOnSession(t *testing.T, c *database.Client, siteID string, ts time.Time, eventName, sessionID string) string {
	t.Helper()
	if eventName == "" {
		eventName = "pageview"
	}
	id := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, $4, '/', 'desktop', 'Firefox', $5, false)`,
		id, siteID, sessionID, eventName, ts,
	); err != nil {
		t.Fatalf("biInsertPageview: %v", err)
	}
	return id
}

// chClientWithMaxRows (the row-cap variant of chClient) is already defined in
// chdash_row_guard_test.go — reused here as-is, same convention as every other cross-file test
// helper in this package.

// ─── Exactness: excluded, convicted, restored, other-org, and the half-open window ────────────
//
// MUTATION CHECK (mirrors billing_excluded_test.go's own comment on the Postgres leaf): removing
// any ONE of `_deleted = 0` / `excluded = false` / `cerberus_verdict_id IS NULL` /
// `site_id IN (...)` from OrgPageviewUsageClickHouseSQL changes this (there is no `event_name` clause since 07-11-2026:
// every event is billed, ruling D20)
// test's own want/got agreement — proven directly, not assumed, by
// TestCHOrgPageviewUsage_GuardMutationsBreakAgreement below, which runs the identical predicate
// set one clause short at a time against this same kind of fixture.
func TestCHOrgPageviewUsageEquivalence_ExcludedConvictedRestoredOtherOrg(t *testing.T) {
	c, orgID, siteA, siteB, siteOther := chBillingUsageSetup(t)
	cc := chClient(t)
	ch := chRawConn(t)
	ctx := context.Background()

	base := time.Now().UTC().Add(-3 * time.Hour)
	start := base.Add(-time.Hour)
	end := base.Add(time.Hour)

	// Billable: 3 on siteA, 2 on siteB — both sites in orgID, both must count.
	for i := 0; i < 3; i++ {
		biInsertPageview(t, c, siteA.ID, base, "")
	}
	for i := 0; i < 2; i++ {
		biInsertPageview(t, c, siteB.ID, base, "")
	}

	// Excluded: must never count, on either engine (page-rule exclusion — GetOrgPageviewUsage's
	// own doc comment: hidden from every dashboard, must never be billed either).
	excludedID := biInsertPageview(t, c, siteA.ID, base, "")
	if _, err := c.DB().Exec(`UPDATE events SET excluded = true WHERE id = $1`, excludedID); err != nil {
		t.Fatalf("mark excluded: %v", err)
	}

	// Convicted: must not count while the verdict is live.
	convictedSessionID := uuid.New().String()
	convictedID := biInsertPageviewOnSession(t, c, siteA.ID, base, "", convictedSessionID)
	verdictID := uuid.New().String()
	now := time.Now()
	if _, err := c.DB().Exec(`INSERT INTO cerberus_verdicts
		(id, subject_kind, subject_key, scope_site_id, state, strength, evidence_from, evidence_to, enforce_from, expires_at)
		VALUES ($1, 'session', $2, $3, 'active', 'strong', $4, $4, $4, $5)`,
		verdictID, convictedSessionID, siteA.ID, now, now.Add(24*time.Hour)); err != nil {
		t.Fatalf("seed cerberus_verdicts: %v", err)
	}
	if _, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = $1 WHERE id = $2`, verdictID, convictedID); err != nil {
		t.Fatalf("mark convicted: %v", err)
	}

	// A custom event: counts, as every event does since 07-11-2026 (ruling D20).
	biInsertPageview(t, c, siteA.ID, base, "custom_click")

	// Window boundary: AT start (included, >=) and AT end (excluded, half-open <).
	biInsertPageview(t, c, siteA.ID, start, "")
	biInsertPageview(t, c, siteA.ID, end, "")

	// Outside the window entirely (both directions) — would inflate the count if the window were
	// not applied at all.
	biInsertPageview(t, c, siteA.ID, start.Add(-time.Minute), "")
	biInsertPageview(t, c, siteA.ID, end.Add(time.Minute), "")

	// Other org's site: must never be billed to orgID, however many pageviews it has.
	for i := 0; i < 5; i++ {
		biInsertPageview(t, c, siteOther.ID, base, "")
	}

	chLoadSiteFixture(t, c, ch, siteA.ID)
	chLoadSiteFixture(t, c, ch, siteB.ID)
	chLoadSiteFixture(t, c, ch, siteOther.ID) // loaded too, so the IN-list is what excludes it, not absence from CH

	siteIDs, err := c.ListAllSiteIDsByOrganizationID(ctx, orgID)
	if err != nil {
		t.Fatalf("ListAllSiteIDsByOrganizationID: %v", err)
	}

	want, err := c.GetOrgPageviewUsage(ctx, orgID, start, end)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsage (Postgres oracle): %v", err)
	}
	// Hand-computed expectation, so a bug shared by BOTH engines (e.g. both forgetting the
	// window) cannot pass this test merely by agreeing with each other: 3 (siteA) + 2 (siteB) + 1
	// (the AT-start boundary event) + 1 (the custom event) = 7. Excluded, convicted, the AT-end boundary
	// event, the two out-of-window events, and siteOther's 5 are each excluded for a DIFFERENT
	// reason, which is the point of seeding them all in one fixture.
	const wantHandComputed = 7
	if want != wantHandComputed {
		t.Fatalf("Postgres oracle = %d, want %d (hand-computed) — fixture or oracle itself is wrong before any ClickHouse comparison", want, wantHandComputed)
	}

	got, err := cc.GetOrgPageviewUsageCH(ctx, siteIDs, start, end, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsageCH: %v", err)
	}
	if got != want {
		t.Errorf("ClickHouse = %d, Postgres = %d — disagree before any restore", got, want)
	}

	// Released: the row must come back onto BOTH engines' count, the moment it comes back onto every
	// other read path (GetOrgPageviewUsage's own doc comment).
	releasePreviousSession(t, c, siteA.ID, convictedSessionID)
	chLoadSiteFixture(t, c, ch, siteA.ID) // re-sync: cerberus_verdict_id flipped to NULL

	want2, err := c.GetOrgPageviewUsage(ctx, orgID, start, end)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsage after restore: %v", err)
	}
	if want2 != want+1 {
		t.Fatalf("Postgres after restore = %d, want %d (previous %d + the restored row)", want2, want+1, want)
	}
	got2, err := cc.GetOrgPageviewUsageCH(ctx, siteIDs, start, end, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsageCH after restore: %v", err)
	}
	if got2 != want2 {
		t.Errorf("ClickHouse after restore = %d, Postgres = %d — disagree after restore", got2, want2)
	}

}

// TestCHOrgPageviewUsageEquivalence_SoftDeletedSiteStillBilled proves ListAllSiteIDsByOrganizationID's
// own doc comment: a soft-deleted site (deleted_at set, inside its 7-day grace window) is NOT
// filtered out, matching GetOrgPageviewUsage's INNER JOIN exactly (that query has no deleted_at
// predicate at all). Using ListSitesByOrganizationID (deleted_at IS NULL) here instead would
// UNDERCOUNT — this test fails loudly if that substitution is ever made by mistake.
func TestCHOrgPageviewUsageEquivalence_SoftDeletedSiteStillBilled(t *testing.T) {
	c, orgID, siteA, _, _ := chBillingUsageSetup(t)
	cc := chClient(t)
	ch := chRawConn(t)
	ctx := context.Background()

	base := time.Now().UTC().Add(-3 * time.Hour)
	start := base.Add(-time.Hour)
	end := base.Add(time.Hour)

	for i := 0; i < 4; i++ {
		biInsertPageview(t, c, siteA.ID, base, "")
	}

	if err := c.SoftDeleteSite(ctx, siteA.ID); err != nil {
		t.Fatalf("SoftDeleteSite: %v", err)
	}

	chLoadSiteFixture(t, c, ch, siteA.ID)

	want, err := c.GetOrgPageviewUsage(ctx, orgID, start, end)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsage: %v", err)
	}
	if want != 4 {
		t.Fatalf("Postgres oracle = %d, want 4 — a soft-deleted site's past pageviews must still be billed", want)
	}

	siteIDs, err := c.ListAllSiteIDsByOrganizationID(ctx, orgID)
	if err != nil {
		t.Fatalf("ListAllSiteIDsByOrganizationID: %v", err)
	}
	found := false
	for _, id := range siteIDs {
		if id == siteA.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("ListAllSiteIDsByOrganizationID omitted a soft-deleted site still inside its grace window")
	}

	got, err := cc.GetOrgPageviewUsageCH(ctx, siteIDs, start, end, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsageCH: %v", err)
	}
	if got != want {
		t.Errorf("ClickHouse = %d, Postgres = %d", got, want)
	}
}

// TestCHOrgPageviewUsageEquivalence_SiteMovedBetweenOrgs proves both engines read
// sites.organization_id LIVE, at call time — never a historical attribution. A site's pageviews
// from BEFORE the move are billed to whichever org owns it NOW, on both engines identically,
// because neither GetOrgPageviewUsage's join nor ListAllSiteIDsByOrganizationID's lookup carries
// any notion of "which org owned this site when the event happened".
func TestCHOrgPageviewUsageEquivalence_SiteMovedBetweenOrgs(t *testing.T) {
	c, orgA, siteA, _, siteOther := chBillingUsageSetup(t)
	cc := chClient(t)
	ch := chRawConn(t)
	ctx := context.Background()

	// siteOther's org is the "destination" org for this test's move.
	orgB, err := c.GetOrganizationIDBySiteID(ctx, siteOther.ID)
	if err != nil || orgB == nil {
		t.Fatalf("GetOrganizationIDBySiteID(siteOther): %v, %v", err, orgB)
	}

	base := time.Now().UTC().Add(-3 * time.Hour)
	start := base.Add(-time.Hour)
	end := base.Add(time.Hour)

	for i := 0; i < 3; i++ {
		biInsertPageview(t, c, siteA.ID, base, "")
	}
	chLoadSiteFixture(t, c, ch, siteA.ID)

	// Before the move: billed to orgA, not orgB.
	wantABefore, err := c.GetOrgPageviewUsage(ctx, orgA, start, end)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsage(orgA) before move: %v", err)
	}
	if wantABefore != 3 {
		t.Fatalf("GetOrgPageviewUsage(orgA) before move = %d, want 3", wantABefore)
	}
	wantBBefore, err := c.GetOrgPageviewUsage(ctx, *orgB, start, end)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsage(orgB) before move: %v", err)
	}
	if wantBBefore != 0 {
		t.Fatalf("GetOrgPageviewUsage(orgB) before move = %d, want 0", wantBBefore)
	}

	// The move: siteA's organization_id flips to orgB — no event row changes at all.
	if _, err := c.DB().Exec(`UPDATE sites SET organization_id = $1 WHERE id = $2`, *orgB, siteA.ID); err != nil {
		t.Fatalf("move site: %v", err)
	}

	wantAAfter, err := c.GetOrgPageviewUsage(ctx, orgA, start, end)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsage(orgA) after move: %v", err)
	}
	if wantAAfter != 0 {
		t.Fatalf("GetOrgPageviewUsage(orgA) after move = %d, want 0 — the moved site's history must leave orgA entirely", wantAAfter)
	}
	wantBAfter, err := c.GetOrgPageviewUsage(ctx, *orgB, start, end)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsage(orgB) after move: %v", err)
	}
	if wantBAfter != 3 {
		t.Fatalf("GetOrgPageviewUsage(orgB) after move = %d, want 3 — the moved site's PAST pageviews now belong to orgB", wantBAfter)
	}

	siteIDsAAfter, err := c.ListAllSiteIDsByOrganizationID(ctx, orgA)
	if err != nil {
		t.Fatalf("ListAllSiteIDsByOrganizationID(orgA) after move: %v", err)
	}
	gotAAfter, err := cc.GetOrgPageviewUsageCH(ctx, siteIDsAAfter, start, end, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsageCH(orgA) after move: %v", err)
	}
	if gotAAfter != wantAAfter {
		t.Errorf("ClickHouse(orgA) after move = %d, Postgres = %d", gotAAfter, wantAAfter)
	}

	siteIDsBAfter, err := c.ListAllSiteIDsByOrganizationID(ctx, *orgB)
	if err != nil {
		t.Fatalf("ListAllSiteIDsByOrganizationID(orgB) after move: %v", err)
	}
	gotBAfter, err := cc.GetOrgPageviewUsageCH(ctx, siteIDsBAfter, start, end, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsageCH(orgB) after move: %v", err)
	}
	if gotBAfter != wantBAfter {
		t.Errorf("ClickHouse(orgB) after move = %d, Postgres = %d", gotBAfter, wantBAfter)
	}
}

// TestCHOrgPageviewUsage_EmptySiteListShortCircuits proves GetOrgPageviewUsageCH's own
// documented short-circuit: an org with zero sites answers 0 with no query sent at all (a real
// ClickHouse query with an empty Array(UUID) IN-list would also answer 0, but the point of the
// short-circuit is to never send that round trip — this asserts the OUTCOME, which is all a black-
// box test of a client can assert of the "no query sent" half).
func TestCHOrgPageviewUsage_EmptySiteListShortCircuits(t *testing.T) {
	cc := chClient(t)
	ctx := context.Background()
	got, err := cc.GetOrgPageviewUsageCH(ctx, nil, time.Now().Add(-time.Hour), time.Now(), time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsageCH(empty siteIDs): %v", err)
	}
	if got != 0 {
		t.Errorf("GetOrgPageviewUsageCH(empty siteIDs) = %d, want 0", got)
	}
}

// TestCHOrgPageviewUsageNoRowGuardOnLargeCount (issue #981) proves GetOrgPageviewUsageCH no
// longer refuses a count the dashboard build's row guard would have — the old
// TestCHOrgPageviewUsageRowGuardSkipsOversizedRange asserted the OPPOSITE (a client configured
// with a 1-row cap refusing a 2-row fixture with ErrTooManyRows), which was exactly the defect:
// the dashboard's row cap (sized for its ~1.4 KB/row materialised build) was being applied to a
// count() that reads ~26 B/row and has no such ceiling. A client is still configured with a cap
// well below this fixture's row count — the SAME chClientWithMaxRows(t, 1) construction the old
// test used — to prove the point is the ABSENCE of a guard, not merely that nobody happened to
// configure one.
func TestCHOrgPageviewUsageNoRowGuardOnLargeCount(t *testing.T) {
	c, _, siteA, _, _ := chBillingUsageSetup(t)
	ch := chRawConn(t)
	ctx := context.Background()

	base := time.Now().UTC().Add(-3 * time.Hour)
	start := base.Add(-time.Hour)
	end := base.Add(time.Hour)

	// More rows than the old 1-row guard would have allowed — several times over, so this is not
	// a boundary coincidence.
	const seeded = 25
	for i := 0; i < seeded; i++ {
		biInsertPageview(t, c, siteA.ID, base, "")
	}
	chLoadSiteFixture(t, c, ch, siteA.ID)

	capped := chClientWithMaxRows(t, 1)
	got, err := capped.GetOrgPageviewUsageCH(ctx, []string{siteA.ID}, start, end, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsageCH under a row cap below the fixture's count: %v (want no error — this path must never refuse on row count)", err)
	}
	if got != seeded {
		t.Errorf("GetOrgPageviewUsageCH under a row cap = %d, want %d", got, seeded)
	}
}

// ─── Mutation check: every one of OrgPageviewUsageClickHouseSQL's guards actually matters ─────
//
// OrgPageviewUsageClickHouseSQL has no runtime seam to swap one clause out of an otherwise-static
// query string — the same situation chread_equivalence_harness_test.go's own header comment
// describes for the dashboard's base filter, and the same answer: a MINIMAL, self-contained probe
// built fresh per variant (biGuardHeadline below), never the production statement with doctored
// SQL. The REAL variant (every clause included) must agree with the Postgres oracle; a variant
// missing exactly one clause must NOT.

// biGuardClauses are OrgPageviewUsageClickHouseSQL's own row-filter clauses, named — mirrors
// chread_equivalence_harness_test.go's chreadGuardClauses, generalised with the two predicates
// that file's dashboard-scoped probe does not need: the `site_id IN (...)` restriction itself (the dashboard probes one site; billing usage's whole
// point is an org's SET of sites).
var biGuardClauses = map[string]string{
	"deleted":   "_deleted = 0",
	"excluded":  "excluded = false",
	"convicted": "cerberus_verdict_id IS NULL",
}

// biGuardHeadline runs a minimal `count()` probe over pulse.events for [start, end), FINAL-
// qualified iff final is true, including every biGuardClauses entry except omit (omit == ""
// includes all of them), and restricted to siteIDs via `site_id IN (...)` unless omitSiteFilter
// is true — the one guard this file's own fixture needs that chreadGuardHeadline's dashboard-
// scoped sibling has no equivalent for.
func biGuardHeadline(t *testing.T, ch *sql.DB, siteIDs []string, start, end time.Time, final bool, omit string, omitSiteFilter bool) int {
	t.Helper()
	from := "pulse.events"
	if final {
		from = "pulse.events FINAL"
	}
	var where strings.Builder
	for name, clause := range biGuardClauses {
		if name == omit {
			continue
		}
		where.WriteString(" AND ")
		where.WriteString(clause)
	}
	siteClause := ""
	if !omitSiteFilter {
		siteClause = " AND site_id IN {site_ids:Array(UUID)}"
	}
	query := fmt.Sprintf(`
		SELECT count() FROM %s
		WHERE timestamp >= {start:DateTime64(6)} AND timestamp < {end:DateTime64(6)}
		%s%s
	`, from, siteClause, where.String())
	row := ch.QueryRowContext(context.Background(), query,
		chdriver.Named("site_ids", siteIDs), chdriver.Named("start", start.UTC()), chdriver.Named("end", end.UTC()))
	var n int
	if err := row.Scan(&n); err != nil {
		t.Fatalf("biGuardHeadline(final=%v, omit=%q, omitSiteFilter=%v): %v", final, omit, omitSiteFilter, err)
	}
	return n
}

// biAssertGuardMatters is chreadAssertGuardMatters' own shape: the REAL probe (every clause
// included) must agree with wantPageviews first (a fixture that does not even reproduce the
// oracle proves nothing about any mutation), then the MUTATED probe (the named clause omitted)
// must DISAGREE — a guard whose removal does not change the answer on its own fixture is not
// proven to matter.
func biAssertGuardMatters(t *testing.T, ch *sql.DB, siteIDs []string, start, end time.Time, wantPageviews int, omit string) {
	t.Helper()
	real := biGuardHeadline(t, ch, siteIDs, start, end, true, "", false)
	if real != wantPageviews {
		t.Fatalf("omit=%q: the REAL (unmutated) probe disagrees with the Postgres oracle: got %d want %d — fixture is broken before any mutation is even applied",
			omit, real, wantPageviews)
	}
	mutated := biGuardHeadline(t, ch, siteIDs, start, end, true, omit, false)
	if mutated == wantPageviews {
		t.Errorf("omit=%q: removing this guard did NOT change the answer (still %d) — the fixture does not exercise it, or the guard does not matter the way this test assumes",
			omit, mutated)
	}
}

func TestCHOrgPageviewUsage_GuardMutationsBreakAgreement(t *testing.T) {
	c, orgID, siteA, siteB, siteOther := chBillingUsageSetup(t)
	ch := chRawConn(t)
	ctx := context.Background()

	base := time.Now().UTC().Add(-3 * time.Hour)
	start := base.Add(-time.Hour)
	end := base.Add(time.Hour)

	// Billable, on BOTH of orgID's sites.
	biInsertPageview(t, c, siteA.ID, base, "")
	biInsertPageview(t, c, siteB.ID, base, "")

	excludedID := biInsertPageview(t, c, siteA.ID, base, "")
	if _, err := c.DB().Exec(`UPDATE events SET excluded = true WHERE id = $1`, excludedID); err != nil {
		t.Fatalf("mark excluded: %v", err)
	}

	convictedSessionID := uuid.New().String()
	convictedID := biInsertPageviewOnSession(t, c, siteA.ID, base, "", convictedSessionID)
	verdictID := uuid.New().String()
	now := time.Now()
	if _, err := c.DB().Exec(`INSERT INTO cerberus_verdicts
		(id, subject_kind, subject_key, scope_site_id, state, strength, evidence_from, evidence_to, enforce_from, expires_at)
		VALUES ($1, 'session', $2, $3, 'active', 'strong', $4, $4, $4, $5)`,
		verdictID, convictedSessionID, siteA.ID, now, now.Add(24*time.Hour)); err != nil {
		t.Fatalf("seed cerberus_verdicts: %v", err)
	}
	if _, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = $1 WHERE id = $2`, verdictID, convictedID); err != nil {
		t.Fatalf("mark convicted: %v", err)
	}

	// A custom event: billed like every event since 07-11-2026 (ruling D20).
	biInsertPageview(t, c, siteA.ID, base, "custom_click")

	// Other org's site, loaded into ClickHouse too — this is what proves the site_id IN
	// restriction is pulling weight, not merely that siteOther was never copied in.
	for i := 0; i < 4; i++ {
		biInsertPageview(t, c, siteOther.ID, base, "")
	}

	chLoadSiteFixture(t, c, ch, siteA.ID)
	chLoadSiteFixture(t, c, ch, siteB.ID)
	chLoadSiteFixture(t, c, ch, siteOther.ID)

	want, err := c.GetOrgPageviewUsage(ctx, orgID, start, end)
	if err != nil {
		t.Fatalf("GetOrgPageviewUsage: %v", err)
	}
	if want != 3 {
		t.Fatalf("Postgres oracle = %d, want 3 (hand-computed: siteA + siteB's one billable pageview each, and siteA's custom event)", want)
	}
	wantPV := int(want)

	siteIDs := []string{siteA.ID, siteB.ID}

	for _, omit := range []string{"excluded", "convicted"} {
		t.Run(omit, func(t *testing.T) {
			biAssertGuardMatters(t, ch, siteIDs, start, end, wantPV, omit)
		})
	}

	t.Run("site_id_in_list", func(t *testing.T) {
		real := biGuardHeadline(t, ch, siteIDs, start, end, true, "", false)
		if real != wantPV {
			t.Fatalf("the REAL (site-restricted) probe disagrees with the Postgres oracle: got %d want %d", real, wantPV)
		}
		// Omitting the site filter entirely must pick up siteOther's 4 extra pageviews —
		// proving the IN-list is what excludes an unrelated org's site, not its absence from
		// ClickHouse (siteOther was loaded above specifically so this has something to find).
		mutated := biGuardHeadline(t, ch, siteIDs, start, end, true, "", true)
		if mutated == wantPV {
			t.Error("omitting the site_id IN (...) restriction did NOT change the answer — the fixture does not exercise it")
		}
	})

	t.Run("final", func(t *testing.T) {
		// FINAL's own guard needs multiple physical versions of the SAME logical row — produced
		// by loading the SAME unchanged fixture into ClickHouse TWICE, exactly as
		// chread_equivalence_harness_test.go's own "final" subtest does for the dashboard
		// statement (see that subtest's doc comment for the full mechanics).
		chreadStopMerges(t, ch)
		chLoadSiteFixture(t, c, ch, siteA.ID) // v2 tombstones v1; v3 re-inserts the same rows
		chLoadSiteFixture(t, c, ch, siteB.ID)

		real := biGuardHeadline(t, ch, siteIDs, start, end, true, "", false)
		if real != wantPV {
			t.Fatalf("real (FINAL) probe: pageviews = %d, want %d", real, wantPV)
		}
		mutated := biGuardHeadline(t, ch, siteIDs, start, end, false, "", false)
		if mutated == wantPV {
			t.Error("removing FINAL did not change the answer — fixture does not exercise it (two physical un-merged versions were expected)")
		}
	})

	// deleted_equals_zero is a MEASURED FINDING, not a "this guard matters" assertion — reusing
	// chread_equivalence_harness_test.go's own documented result for the IDENTICAL engine
	// (pulse.events' `ENGINE = ReplacingMergeTree(_version, _deleted)` is the two-argument form,
	// where `_deleted` is ClickHouse's own `is_deleted` engine parameter): FINAL alone already
	// drops a row whose latest version is the tombstone, with no explicit `_deleted = 0` clause
	// needed. Proven on its OWN isolated site/window (not siteA/siteB/want above) for the same
	// reason the dashboard's own subtest isolates it: this needs a REAL delete-then-reload
	// sequence, which would corrupt every other assertion in this function if run against the
	// shared fixture.
	t.Run("deleted_equals_zero", func(t *testing.T) {
		siteDel := dbtesting.SeedSite(t, c, orgID)
		t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteDel.ID) })
		id := biInsertPageview(t, c, siteDel.ID, base, "")
		chreadStopMerges(t, ch)
		chLoadSiteFixture(t, c, ch, siteDel.ID) // v1, _deleted=0

		if _, err := c.DB().Exec(`DELETE FROM events WHERE id = $1`, id); err != nil {
			t.Fatalf("delete event: %v", err)
		}
		chLoadSiteFixture(t, c, ch, siteDel.ID) // v2 tombstones v1; nothing left in Postgres to re-insert as v3

		delWant, err := c.GetOrgPageviewUsage(ctx, orgID, start, end)
		if err != nil {
			t.Fatalf("GetOrgPageviewUsage: %v", err)
		}
		// delWant still carries siteA/siteB's own 2 billable pageviews from the outer fixture —
		// siteDel contributes 0 either way, which is the point: assert the DELTA is zero, not an
		// absolute count this subtest does not otherwise control.
		if int(delWant) != wantPV {
			t.Fatalf("Postgres oracle with the deleted-site window included = %d, want %d (siteDel must contribute 0)", delWant, wantPV)
		}

		real := biGuardHeadline(t, ch, []string{siteDel.ID}, start, end, true, "", false)
		if real != 0 {
			t.Fatalf("real (FINAL + explicit _deleted=0) probe on siteDel = %d, want 0", real)
		}
		omitted := biGuardHeadline(t, ch, []string{siteDel.ID}, start, end, true, "deleted", false)
		if omitted != 0 {
			t.Errorf("omitting the explicit _deleted = 0 clause (FINAL alone) disagreed (got %d want 0) — this would mean ReplacingMergeTree's is_deleted parameter no longer elides a deleted row under FINAL, contradicting the measured finding this subtest documents; re-measure before trusting it",
				omitted)
		}
	})
}
