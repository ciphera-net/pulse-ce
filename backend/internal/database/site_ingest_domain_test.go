package database

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// * wwwTwin is the rule both directions of the ingest fallback rest on. Pure, so it runs in the unit lane.
// *
// * MUTATION CHECK: strip every "www." prefix instead of one, drop the dot guard, or forget the IP check, and a row
// * here goes red.
func TestWWWTwin(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"www.example.com", "example.com", true},
		{"example.com", "www.example.com", true},
		{"shop.example.com", "www.shop.example.com", true},
		{"www.shop.example.com", "shop.example.com", true},
		// * One leading "www." only, as the tracker's own replace(/^www\./, '') takes off.
		{"www.www.example.com", "www.example.com", true},
		{"xn--mller-kva.de", "www.xn--mller-kva.de", true},
		// * No registrable domain on the other side.
		{"www.com", "", false},
		{"localhost", "", false},
		{"www", "", false},
		{"www.", "", false},
		{"", "", false},
		// * An address has no www form.
		{"192.0.2.10", "", false},
		{"2001:db8::1", "", false},
		// * Only the label "www" counts: these are other hosts, not the www form of anything.
		{"www2.example.com", "www.www2.example.com", true},
		{"wwwexample.com", "www.wwwexample.com", true},
	} {
		got, ok := wwwTwin(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("wwwTwin(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// * seedSiteAt inserts a site registered under exactly `domain`, pending deletion when deleted is true, and returns
// * its id. The org is the caller's; the row is deleted in t.Cleanup.
func seedSiteAt(t *testing.T, c *Client, orgID, domain string, deleted bool) string {
	t.Helper()
	id := uuid.New().String()
	_, err := c.getDB().Exec(`
		INSERT INTO sites (id, user_id, organization_id, domain, name, slug, deleted_at)
		VALUES ($1, $2, $3, $4, $5, $6, CASE WHEN $7::boolean THEN NOW() END)`,
		id, uuid.New().String(), orgID, domain, "Test Site "+id, "test-"+id, deleted)
	if err != nil {
		t.Fatalf("seed site %s: %v", domain, err)
	}
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM sites WHERE id = $1`, id) })
	return id
}

// * The real query behind ingest's one site lookup (api.CreateEventHandler through api.WithSiteDomainCache). Every
// * handler test hands the handler a Site from a mock, so the exact-first order, the twin and the pending-deletion
// * rule are proven only here, against Postgres.
// *
// * MUTATION CHECK: drop `domain = $1 DESC` from the ORDER BY and "the exact match wins" goes red for one of its two
// * claims; filter deleted_at in the WHERE instead of reading it and "a deleted exact site refuses" goes red (the live
// * twin would answer); pass the claim twice instead of its twin and both twin cases go red.
func TestGetSiteForIngestDomain(t *testing.T) {
	c := testDB(t)
	orgID := seedOrg(t, c)
	ctx := context.Background()

	// * Every case gets its own base domain, so the rows of one case cannot answer another's claims.
	base := func() string { return "t" + uuid.New().String()[:8] + ".example.com" }

	expect := func(t *testing.T, claim, wantID string) {
		t.Helper()
		got, err := c.GetSiteForIngestDomain(ctx, claim)
		if err != nil {
			t.Fatalf("GetSiteForIngestDomain(%q): %v", claim, err)
		}
		switch {
		case wantID == "" && got != nil:
			t.Fatalf("GetSiteForIngestDomain(%q) = site %s (%s), want none", claim, got.ID, got.Domain)
		case wantID != "" && got == nil:
			t.Fatalf("GetSiteForIngestDomain(%q) = none, want site %s", claim, wantID)
		case wantID != "" && got.ID != wantID:
			t.Fatalf("GetSiteForIngestDomain(%q) = site %s (%s), want %s", claim, got.ID, got.Domain, wantID)
		}
	}

	t.Run("the exact match wins when both spellings are registered", func(t *testing.T) {
		d := base()
		apex := seedSiteAt(t, c, orgID, d, false)
		www := seedSiteAt(t, c, orgID, "www."+d, false)
		expect(t, d, apex)
		expect(t, "www."+d, www)
	})

	t.Run("a www claim reaches the site registered without it", func(t *testing.T) {
		d := base()
		apex := seedSiteAt(t, c, orgID, d, false)
		expect(t, "www."+d, apex)
		expect(t, d, apex)
	})

	t.Run("an apex claim reaches the site registered with www", func(t *testing.T) {
		d := base()
		www := seedSiteAt(t, c, orgID, "www."+d, false)
		expect(t, d, www)
		expect(t, "www."+d, www)
	})

	t.Run("neither spelling registered is no site", func(t *testing.T) {
		d := base()
		expect(t, d, "")
		expect(t, "www."+d, "")
	})

	t.Run("an exact site pending deletion refuses its claim even with a live twin", func(t *testing.T) {
		d := base()
		seedSiteAt(t, c, orgID, d, true)
		www := seedSiteAt(t, c, orgID, "www."+d, false)
		expect(t, d, "")
		expect(t, "www."+d, www)
	})

	t.Run("a twin pending deletion answers nothing", func(t *testing.T) {
		d := base()
		seedSiteAt(t, c, orgID, d, true)
		expect(t, "www."+d, "")
	})

	t.Run("a claim with no www form is looked up exactly", func(t *testing.T) {
		// * "localhost"-like single labels have no twin; the query is then the exact lookup it always was. A
		// * registered single-label domain is not possible through site creation, so the row is written directly.
		d := "t" + uuid.New().String()[:8]
		id := seedSiteAt(t, c, orgID, d, false)
		expect(t, d, id)
		expect(t, "www."+d, "")
	})
}
