package database_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestCreateSiteGeoDefaultMatchesTheColumnDefault pins the trap that made migration 181
// nearly a no-op.
//
// 🔴 THE COLUMN DEFAULT IS NOT WHAT DECIDES A NEW SITE'S GEO SETTING. `CreateSite`'s
// INSERT names `collect_geo_data` — and every other collection flag — as a LITERAL, so
// it never falls through to the schema. Migrations 070 and 088 both moved the default to
// 'country' and the literal happened to agree with them; when that decision was reversed
// on 10-09-2026 it would have been entirely possible to move the default to
// 'full', deploy, and have every new customer still created as 'country' with nothing
// anywhere reporting a problem.
//
// The two paths are exercised for real rather than compared by reading source:
//   - `CreateSite` is the production path and takes the literal;
//   - `dbtesting.SeedSite` inserts without the collection columns, so it takes the
//     column DEFAULT.
//
// Asserting they agree is what makes a future one-sided change fail here instead of in a
// customer's privacy settings.
//
// Runs in CI's db step via the TestCreateSiteGeo filter; self-skips without
// TEST_DATABASE_URL.
func TestCreateSiteGeoDefaultMatchesTheColumnDefault(t *testing.T) {
	const want = "full"

	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, db)

	// --- the production path: CreateSite's literal ---
	domain := "geo-" + uuid.New().String() + ".example.com"
	created, err := db.CreateSite(ctx, uuid.New().String(), &orgID, domain, "Geo default probe", "UTC")
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM sites WHERE id = $1`, created.ID) })

	if created.CollectGeoData != want {
		t.Errorf("a site created through CreateSite has collect_geo_data = %q, want %q.\n"+
			"This is the value a real new customer gets. It comes from the LITERAL in the "+
			"INSERT, not from the column default — moving the migration without moving the "+
			"literal changes nothing here.", created.CollectGeoData, want)
	}

	// --- the schema's own answer: the column DEFAULT ---
	seeded := dbtesting.SeedSite(t, db, orgID)
	fromDefault, err := db.GetSiteByID(ctx, seeded.ID)
	if err != nil || fromDefault == nil {
		t.Fatalf("read back the default-seeded site: %v", err)
	}
	if fromDefault.CollectGeoData != want {
		t.Errorf("an insert that falls through to the column default gives collect_geo_data = %q, "+
			"want %q (migration 181)", fromDefault.CollectGeoData, want)
	}

	// 🔑 THE PIN. Either value being wrong is caught above; the two DISAGREEING is the
	// failure this test exists for, because it is the one that produces two different
	// answers to "what is a new site's privacy setting" depending on which code path
	// made the row.
	if created.CollectGeoData != fromDefault.CollectGeoData {
		t.Errorf("CreateSite's literal (%q) and the column default (%q) disagree — "+
			"pulse-frontend's DEFAULT_GEO_DATA_LEVEL is a third copy of this same answer "+
			"and is now wrong too", created.CollectGeoData, fromDefault.CollectGeoData)
	}

	// Migration 181 also made the column NOT NULL, which is what makes the client's
	// `site.collect_geo_data || DEFAULT_GEO_DATA_LEVEL` coercion structurally
	// unreachable rather than merely unused. A nullable column would let an absent
	// privacy setting resolve to the most permissive one.
	var nullable string
	if err := db.DB().QueryRow(`
		SELECT is_nullable FROM information_schema.columns
		 WHERE table_name = 'sites' AND column_name = 'collect_geo_data'`).Scan(&nullable); err != nil {
		t.Fatalf("read column nullability: %v", err)
	}
	if nullable != "NO" {
		t.Errorf("sites.collect_geo_data is nullable (%s) — migration 181 sets NOT NULL so that "+
			"a site can never have no geographic-collection setting at all", nullable)
	}
}
