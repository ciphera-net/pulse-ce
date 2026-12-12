package database_test

// 14-11-2026 (an internal note): a person's
// first team never gets a generated name another team holds while one is free,
// and people signing up at once cannot both take the last free name.
// DB-backed; self-skips without TEST_DATABASE_URL.

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// holdAllGeneratedNamesBut seeds a bare organizations row for every generated
// name no team holds yet, except keep, and deletes those rows when the test
// ends. Rows other tests left in the shared database count as held already, so
// exactly keep is free whatever else the database holds.
func holdAllGeneratedNamesBut(t *testing.T, db *database.Client, keep ...string) {
	t.Helper()
	held := map[string]bool{}
	rows, err := db.DB().Query(`SELECT DISTINCT lower(name) FROM organizations WHERE name IS NOT NULL`)
	if err != nil {
		t.Fatalf("read held names: %v", err)
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan held name: %v", err)
		}
		held[n] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read held names: %v", err)
	}
	_ = rows.Close()

	skip := map[string]bool{}
	for _, k := range keep {
		if held[strings.ToLower(k)] {
			t.Fatalf("%q is already held by a team in this database, so the test cannot keep it free", k)
		}
		skip[strings.ToLower(k)] = true
	}
	var names []string
	for _, n := range database.CalmTeamNamesForTest() {
		if l := strings.ToLower(n); !held[l] && !skip[l] {
			names = append(names, n)
		}
	}

	var ids []string
	prefix := "held-name-" + uuid.New().String()[:8]
	ins, err := db.DB().Query(`
		INSERT INTO organizations (id, name, slug, created_at, updated_at)
		SELECT gen_random_uuid(), t.n, $2 || '-' || t.i, NOW(), NOW()
		  FROM unnest($1::text[]) WITH ORDINALITY AS t(n, i)
		RETURNING id`, pq.Array(names), prefix)
	if err != nil {
		t.Fatalf("seed held names: %v", err)
	}
	for ins.Next() {
		var id string
		if err := ins.Scan(&id); err != nil {
			t.Fatalf("scan seeded id: %v", err)
		}
		ids = append(ids, id)
	}
	if err := ins.Err(); err != nil {
		t.Fatalf("seed held names: %v", err)
	}
	_ = ins.Close()
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organizations WHERE id = ANY($1::uuid[])`, pq.Array(ids))
	})
}

func TestCreateDefaultOrganizationWithOwner_DrawsOnlyAFreeName(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	free, typed := "Unhurried Lantern", "Watchful Almanac"
	holdAllGeneratedNamesBut(t, db, free, typed)

	// A typed name holds a generated one whatever its case.
	typedOrg, err := db.CreateOrganizationWithOwner(ctx, strings.ToLower(typed), "typed-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("create the typed team: %v", err)
	}
	cleanupCreatedOrg(t, db, typedOrg.ID)

	owner := uuid.New().String()
	org, repeat, err := db.CreateDefaultOrganizationWithOwner(ctx, owner)
	if err != nil {
		t.Fatalf("CreateDefaultOrganizationWithOwner: %v", err)
	}
	cleanupCreatedOrg(t, db, org.ID)
	if org.Name != free || repeat {
		t.Fatalf("got (%q, repeat=%v), want (%q, false): the one generated name no team holds", org.Name, repeat, free)
	}
	if !strings.HasPrefix(org.Slug, "unhurried-lantern-") {
		t.Errorf("slug = %q, want it made from the name (unhurried-lantern-xxxx)", org.Slug)
	}
	// The same team CreateOrganizationWithOwner makes: three roles and the owner's membership.
	var roleCount int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM organization_roles WHERE organization_id = $1`, org.ID).Scan(&roleCount); err != nil {
		t.Fatalf("count roles: %v", err)
	}
	if roleCount != 3 {
		t.Errorf("seeded %d roles, want 3 (owner, admin, member)", roleCount)
	}
	roleSlug, exists, err := db.GetOrgMemberRoleSlug(ctx, org.ID, owner)
	if err != nil {
		t.Fatalf("GetOrgMemberRoleSlug: %v", err)
	}
	if !exists || roleSlug != "owner" {
		t.Errorf("owner membership = (exists=%v, role=%q), want (true, owner)", exists, roleSlug)
	}

	// Every generated name is held now: the next person still gets a team, and the call says the name repeats.
	again, repeat, err := db.CreateDefaultOrganizationWithOwner(ctx, uuid.New().String())
	if err != nil {
		t.Fatalf("CreateDefaultOrganizationWithOwner with every name held: %v", err)
	}
	cleanupCreatedOrg(t, db, again.ID)
	if !repeat {
		t.Errorf("repeat = false with every generated name held, want true")
	}
}

func TestCreateDefaultOrganizationWithOwner_PeopleAtOnceCannotShareTheLastFreeName(t *testing.T) {
	db := dbtesting.OpenDB(t)
	last := "Faithful Observatory"
	holdAllGeneratedNamesBut(t, db, last)

	type result struct {
		org    *database.Organization
		repeat bool
		err    error
	}
	const people = 4
	results := make(chan result, people)
	start := make(chan struct{})
	for i := 0; i < people; i++ {
		go func() {
			<-start
			org, repeat, err := db.CreateDefaultOrganizationWithOwner(context.Background(), uuid.New().String())
			results <- result{org, repeat, err}
		}()
	}
	close(start)

	freeDraws := 0
	for i := 0; i < people; i++ {
		r := <-results
		if r.err != nil {
			t.Fatalf("CreateDefaultOrganizationWithOwner: %v", r.err)
		}
		cleanupCreatedOrg(t, db, r.org.ID)
		if !r.repeat {
			freeDraws++
			if r.org.Name != last {
				t.Errorf("a create reported a free name but drew %q, want %q", r.org.Name, last)
			}
		}
	}
	// The lock makes the read of the held names and the insert one step: without it, creates that overlap all read
	// the last name as free and take it.
	if freeDraws != 1 {
		t.Fatalf("%d of %d creates drew a free name, want exactly 1 (only %q was free)", freeDraws, people, last)
	}
}
