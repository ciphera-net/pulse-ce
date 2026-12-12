// Package dbtesting provides reusable test helpers for packages that need a
// live *database.Client in their tests. It is intentionally compiled only when
// running tests (imported exclusively from *_test.go files).
package dbtesting

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/plans"
)

// FixtureQueryBudget is the floor FixtureCtx puts under every query deadline of a fixture call.
const FixtureQueryBudget = 30 * time.Second

// FixtureCtx is the context for a FIXTURE call through a production *database.Client method (a
// funnel a test then reads, an import it then refuses): database.WithRelaxedDeadline(ctx,
// FixtureQueryBudget), so the method's own production deadline (CreateFunnel's FastQueryTimeout,
// 3 s) is raised for the fixture and for nothing else. The calls a test asserts on keep the
// production deadlines.
//
// WHY (11-10-2026): CI's Postgres is shared by several pipelines on one node and is CPU-starved at
// times; CreateFunnel's INSERT then ran past its 3 s and two tests failed in their SETUP with
// "create funnel: context deadline exceeded" (TestCHFunnelReadsThroughRouterEqualPostgres on PR
// pipeline 2699, TestReadFunnelTrendsMergedUsesConfirmedRollupLiveForTheRest on 2647) before
// reaching what they test. A shorter parent deadline still wins (withTimeout keeps the shorter).
//
// Since the same day every DB-backed test process also runs under DeadlineFloor (deadline_floor.go),
// which covers the calls nobody wrapped. FixtureCtx still matters in a test that turned that floor
// off with WithoutDeadlineFloor: its fixtures keep the relaxed budget while its assertions get
// production's.
func FixtureCtx(ctx context.Context) context.Context {
	return database.WithRelaxedDeadline(ctx, FixtureQueryBudget)
}

// OpenDB opens a *database.Client backed by TEST_DATABASE_URL, creates the
// schema stubs needed for notification tests, and registers cleanup via
// t.Cleanup. Skips the test if TEST_DATABASE_URL is not set.
//
// Expected DSN: postgres://postgres:postgres@localhost:5434/pulse?sslmode=disable
func OpenDB(t *testing.T) *database.Client {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("dbtesting.OpenDB: open: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("dbtesting.OpenDB: ping: %v", err)
	}

	// PULSE-84 phase 1 added name/slug/created_at/updated_at/
	// onboarding_completed_at to the REAL table (migration 196). They are
	// nullable here (unlike the real table's NOT NULL name/slug/created_at/
	// updated_at) purely so this stub stays a harmless no-op against a
	// migrated database — IF NOT EXISTS means the real table always wins
	// there, and every seed helper below supplies every column regardless.
	mustExec(t, db, `
		CREATE TABLE IF NOT EXISTS organizations (
			id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			name                    TEXT,
			slug                    TEXT UNIQUE,
			created_at              TIMESTAMPTZ,
			updated_at              TIMESTAMPTZ,
			onboarding_completed_at TIMESTAMPTZ
		)
	`)
	// 🔴 NO FOREIGN KEY on organization_id, and that is not an omission.
	//
	// This stub declared `REFERENCES organizations(id) ON DELETE CASCADE` until
	// 29-08-2026. The real schema does NOT — migration 092 says so explicitly:
	// "ciphera-id org_id (no cross-DB FK; org-delete cleanup is app-layer)".
	// Pulse's `organizations` is a MIRROR of ciphera-id, and neither production
	// nor staging even has that table (migration 019 dropped it on upgrade); the
	// stub above recreates a one-column stand-in purely so these fixtures have
	// something to insert into.
	//
	// The divergence cost a CI cycle. On a bare database this stub won and
	// brought the FK with it, so a test asserting "an unknown org id is rejected"
	// passed locally and failed in CI — where `cmd/migrate` runs first, the real
	// FK-less table wins, and an event for an unknown org inserts happily. CI was
	// right. Same defect class as the `role TEXT` note below, different column.
	mustExec(t, db, `
		CREATE TABLE IF NOT EXISTS notification_events (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			type            TEXT NOT NULL,
			payload         JSONB NOT NULL,
			link_url        TEXT,
			link_label_key  TEXT,
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			expires_at      TIMESTAMPTZ NOT NULL
		)
	`)
	// ⚠️ IF NOT EXISTS, so on a MIGRATED database this is a no-op and the real
	// table wins — which is the only case CI exercises, because the DB-backed
	// step runs `cmd/migrate` first. It matters anyway: on a bare database this
	// stub is what tests run against, so it must not contradict the real schema.
	// It used to declare `role TEXT NOT NULL`, a column migration 104 dropped.
	mustExec(t, db, `
		CREATE TABLE IF NOT EXISTS organization_members (
			user_id         UUID NOT NULL,
			organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
			role_id         UUID NOT NULL,
			joined_at       TIMESTAMPTZ DEFAULT NOW(),
			PRIMARY KEY (user_id, organization_id)
		)
	`)
	mustExec(t, db, `
		CREATE TABLE IF NOT EXISTS organization_roles (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			name            TEXT NOT NULL,
			slug            TEXT NOT NULL,
			is_builtin      BOOLEAN NOT NULL DEFAULT FALSE,
			color           TEXT,
			permissions     TEXT[] NOT NULL DEFAULT '{}',
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (organization_id, slug)
		)
	`)
	mustExec(t, db, `
		CREATE TABLE IF NOT EXISTS notification_receipts (
			user_id      UUID NOT NULL,
			event_id     UUID NOT NULL REFERENCES notification_events(id) ON DELETE CASCADE,
			delivered_at TIMESTAMPTZ,
			read_at      TIMESTAMPTZ,
			PRIMARY KEY (user_id, event_id)
		)
	`)

	c := database.NewClientFromDB(db)
	t.Cleanup(func() { _ = db.Close() })
	return c
}

// SeedOrg inserts a minimal organizations row and returns its UUID string.
// A t.Cleanup is registered to delete the row (and its cascaded children).
//
// 🔴 FIXED 26-09-2026 (PULSE-84 phase 1) — this wrote only `id`, which
// migration 196's REAL table refuses: name/slug/created_at/updated_at are
// NOT NULL there. slug is set to the org's own id, which is trivially unique
// against the UNIQUE constraint without minting a second random value.
func SeedOrg(t *testing.T, c *database.Client) string {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO organizations (id, name, slug, created_at, updated_at)
		VALUES ($1, 'Test Org', $2, NOW(), NOW())`, id, id)
	if err != nil {
		t.Fatalf("dbtesting.SeedOrg: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM organizations WHERE id = $1`, id)
	})
	return id
}

// SeedOrgMember inserts a row into organization_members and returns the new
// user UUID string. roleSlug is resolved to a role_id within the org, and the
// role row is created if the org has no built-in roles seeded.
//
// 🔴 FIXED 27-08-2026 — this wrote the pre-104 `role TEXT` column, which
// migration 104 DROPPED. Against any migrated database it failed outright, so
// it had no working callers: billing_org_delete_test.go and
// roles_drop_custom_test.go each carry a comment saying so and seed the row by
// hand instead. Two authors paid for the same trap rather than one of them
// fixing it, which is why it is fixed here before a third does.
func SeedOrgMember(t *testing.T, c *database.Client, orgID, roleSlug string) string {
	t.Helper()
	return SeedOrgMemberAs(t, c, orgID, uuid.New().String(), roleSlug)
}

// SeedOrgMemberAs is SeedOrgMember for a CHOSEN user id, which the caller needs
// whenever the SAME person has to exist in two organizations — the case the
// mint-a-new-id helper structurally cannot express, and the one the broadcast
// audience and direct-targeting rules are defined by.
func SeedOrgMemberAs(t *testing.T, c *database.Client, orgID, userID, roleSlug string) string {
	t.Helper()

	// Resolve, or create, the role this membership points at. organization_roles
	// is normally seeded per-org at team creation; a bare test org has none.
	var roleID string
	err := c.DB().QueryRow(
		`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = $2`,
		orgID, roleSlug,
	).Scan(&roleID)
	if err != nil {
		roleID = uuid.New().String()
		if _, insErr := c.DB().Exec(`
			INSERT INTO organization_roles (id, organization_id, name, slug, is_builtin, permissions)
			VALUES ($1, $2, $3, $4, TRUE, '{}')
			ON CONFLICT (organization_id, slug) DO NOTHING`,
			roleID, orgID, roleSlug, roleSlug,
		); insErr != nil {
			t.Fatalf("dbtesting.SeedOrgMemberAs: seed role %q: %v", roleSlug, insErr)
		}
		// DO NOTHING means somebody else won the race; re-read the winner.
		if reErr := c.DB().QueryRow(
			`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = $2`,
			orgID, roleSlug,
		).Scan(&roleID); reErr != nil {
			t.Fatalf("dbtesting.SeedOrgMemberAs: resolve role %q: %v", roleSlug, reErr)
		}
	}

	_, err = c.DB().Exec(
		`INSERT INTO organization_members (user_id, organization_id, role_id, joined_at)
		 VALUES ($1, $2, $3, NOW())`,
		userID, orgID, roleID,
	)
	if err != nil {
		t.Fatalf("dbtesting.SeedOrgMemberAs: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(
			`DELETE FROM organization_members WHERE user_id = $1 AND organization_id = $2`,
			userID, orgID,
		)
	})
	return userID
}

// SeedBuiltinRoles seeds the three built-in roles (owner, admin, member) for
// orgID with their real default permissions. PULSE-94 Phase 7 deleted the
// production SeedBuiltinRoles this ported from — its only caller,
// UpsertOrgMemberBySlug (the ciphera-id membership-sync self-heal), is
// deleted in the same phase, since Pulse has been the sole writer of team
// membership since Phase 5 and every org is now seeded all three roles
// atomically at creation (CreateOrganizationWithOwner). Tests that need all
// three up front — rather than SeedOrgMemberAs's own lazier "create just this
// one slug with no permissions" behaviour — call this.
func SeedBuiltinRoles(t *testing.T, c *database.Client, orgID string) {
	t.Helper()
	builtins := []struct {
		slug  string
		name  string
		perms []permissions.Permission
	}{
		{"owner", "Owner", permissions.AllPermissions},
		{"admin", "Admin", permissions.DefaultAdminPermissions},
		{"member", "Member", permissions.DefaultMemberPermissions},
	}
	for _, b := range builtins {
		perms := make([]string, len(b.perms))
		for i, p := range b.perms {
			perms[i] = string(p)
		}
		if _, err := c.DB().Exec(`
			INSERT INTO organization_roles (id, organization_id, name, slug, is_builtin, permissions, created_at, updated_at)
			VALUES (gen_random_uuid(), $1, $2, $3, TRUE, $4, NOW(), NOW())
			ON CONFLICT (organization_id, slug) DO NOTHING`,
			orgID, b.name, b.slug, pq.Array(perms)); err != nil {
			t.Fatalf("dbtesting.SeedBuiltinRoles: insert %q: %v", b.slug, err)
		}
	}
}

// SeedSite inserts a minimal sites row belonging to the given org and returns
// the created Site (only ID and OrganizationID are guaranteed populated).
func SeedSite(t *testing.T, c *database.Client, orgID string) *database.Site {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO sites (id, user_id, organization_id, domain, name, slug)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		id,
		uuid.New().String(), // user_id — not FK-constrained in test DB
		orgID,
		"test-"+id+".example.com",
		"Test Site "+id,
		"test-"+id, // slug — NOT NULL since migration 109
	)
	if err != nil {
		t.Fatalf("dbtesting.SeedSite: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM sites WHERE id = $1`, id)
	})
	return &database.Site{ID: id, OrganizationID: &orgID, Domain: "test-" + id + ".example.com"}
}

// SetOrgPlan puts orgID on planID: it inserts the team's organization_billing row (an empty, never
// subscribed status and the free pageview limit, so ingestion entitlement stays the free tier's) or
// replaces its plan_id.
// A site's retention is its team's plan's (plans.SiteRetentionMonths), so a fixture that needs a site
// to keep more than the free tier's 6 months, or one plan's months, sets the plan here; writing
// sites.data_retention_months changes nothing a reader sees. The row is deleted at cleanup, as
// organization_billing has no foreign key to organizations.
func SetOrgPlan(t *testing.T, c *database.Client, orgID, planID string) {
	t.Helper()
	if _, err := c.DB().Exec(`
		INSERT INTO organization_billing (organization_id, plan_id, pageview_limit, subscription_status)
		VALUES ($1, $2, 5000, '')
		ON CONFLICT (organization_id) DO UPDATE SET plan_id = EXCLUDED.plan_id`, orgID, planID); err != nil {
		t.Fatalf("dbtesting.SetOrgPlan: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
	})
}

// SetSiteRetention makes siteID keep `months` months of data, by putting its team on the plan that
// keeps that long: 6 (free), 12 (solo) or 24 (business). Any other value fails the test: no plan keeps
// it, and since 06-11-2026 no site keeps everything.
func SetSiteRetention(t *testing.T, c *database.Client, siteID string, months int) {
	t.Helper()
	for _, planID := range []string{"free", "solo", "business"} {
		if plans.SiteRetentionMonths(planID) == months {
			SetSitePlan(t, c, siteID, planID)
			return
		}
	}
	t.Fatalf("dbtesting.SetSiteRetention: no plan keeps %d months (a site keeps its team's plan's: 6, 12 or 24)", months)
}

// SetSitePlan is SetOrgPlan for the team that owns siteID, which must have one.
func SetSitePlan(t *testing.T, c *database.Client, siteID, planID string) {
	t.Helper()
	var orgID sql.NullString
	if err := c.DB().QueryRow(`SELECT organization_id::text FROM sites WHERE id = $1`, siteID).Scan(&orgID); err != nil {
		t.Fatalf("dbtesting.SetSitePlan: %v", err)
	}
	if !orgID.Valid {
		t.Fatalf("dbtesting.SetSitePlan: site %s has no team, so no plan to set", siteID)
	}
	SetOrgPlan(t, c, orgID.String, planID)
}

func mustExec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatalf("dbtesting.mustExec: %v", err)
	}
}
