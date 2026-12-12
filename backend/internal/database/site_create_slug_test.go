package database_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestCreateSiteTwoAddressesWithOneSlug (R90, 10-12-2026): two addresses can make one plain slug (x.a-b.example and
// x-a.b.example both make x-a-b-example), and the slug is unique per person (idx_sites_user_slug), so the second
// creation answered 500. It now takes the slug of its own the address change uses (the plain slug, an underscore and
// the site's id); the first keeps the plain one, another person keeps the plain one too, a site in the bin still holds
// its slug and the twin is created beside it, and the same address twice is still refused.
//
// MUTATION CHECK: drop the fallback in CreateSite and the second creation fails on idx_sites_user_slug; fall back on any
// error and the same address is created twice (or answered with the wrong error).
func TestCreateSiteTwoAddressesWithOneSlug(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, db)
	userID := uuid.New().String()
	tag := "slug" + strings.ReplaceAll(uuid.New().String()[:8], "-", "")
	first, twin := tag+".a-b.example", tag+"-a.b.example"
	plain := tag + "-a-b-example"
	if database.SiteAddressSlug(first) != plain || database.SiteAddressSlug(twin) != plain {
		t.Fatalf("setup: %s and %s must make one plain slug %s", first, twin, plain)
	}

	create := func(user, domain string) *database.Site {
		t.Helper()
		s, err := db.CreateSite(ctx, user, &orgID, domain, domain, "UTC")
		if err != nil {
			t.Fatalf("create %s: %v", domain, err)
		}
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM sites WHERE id = $1`, s.ID) })
		return s
	}
	slugOf := func(id string) string {
		t.Helper()
		var slug string
		if err := db.DB().QueryRow(`SELECT slug FROM sites WHERE id = $1`, id).Scan(&slug); err != nil {
			t.Fatalf("read slug: %v", err)
		}
		return slug
	}

	a := create(userID, first)
	if got := slugOf(a.ID); got != plain {
		t.Errorf("the first address's slug = %q, want the plain %q", got, plain)
	}
	b := create(userID, twin)
	if got, want := slugOf(b.ID), plain+"_"+b.ID; got != want {
		t.Errorf("the twin address's slug = %q, want its own %q", got, want)
	}

	// Another person's twin keeps the plain slug: the rule is per person.
	other := create(uuid.New().String(), tag+"-a.b-other.example")
	if got := slugOf(other.ID); got != database.SiteAddressSlug(tag+"-a.b-other.example") {
		t.Errorf("another person's site took slug %q, want the plain one", got)
	}

	// A site in the bin still holds its slug, and the twin of its address is created beside it.
	binned := create(userID, tag+".c-d.example")
	if _, err := db.DB().Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, binned.ID); err != nil {
		t.Fatal(err)
	}
	c := create(userID, tag+"-c.d.example")
	if got, want := slugOf(c.ID), tag+"-c-d-example_"+c.ID; got != want {
		t.Errorf("the twin of a binned site's address: slug %q, want %q", got, want)
	}

	// The same address twice is still refused: the fallback is for the slug's rule alone.
	if s, err := db.CreateSite(ctx, userID, &orgID, first, first, "UTC"); err == nil {
		_, _ = db.DB().Exec(`DELETE FROM sites WHERE id = $1`, s.ID)
		t.Fatalf("the same address was created twice (%s)", s.ID)
	}
}
