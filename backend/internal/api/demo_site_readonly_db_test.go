package api

// DemoSiteReadOnly (demo_site_readonly.go) in front of the real store: *database.Client against Postgres. The unit
// tests in demo_site_readonly_test.go fake the store, and the database tests exercise the store alone, so neither shows
// what the two do TOGETHER with an id as a request carries it: which spellings reach the demo site, that an id Postgres
// cannot read as a uuid still reaches its handler, and that a lookup that really fails refuses the write.
// DB-backed; self-skips without TEST_DATABASE_URL, and is selected in CI by
// ci/selectors/test/integration/internal/api/demo-fence-readonly.txt.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestDemoSiteReadOnlyAgainstPostgres(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, db)
	ordinary := dbtesting.SeedSite(t, db, orgID)
	demo := dbtesting.SeedDemoSite(t, db, orgID)
	r := demoReadOnlyRouter(db)

	// * Every spelling of the demo's id a request can carry is refused: Postgres reads the spellings it accepts, and the
	// * ones only uuid.Parse accepts (urn prefix) are looked up in their stored form.
	hex := strings.ReplaceAll(demo.ID, "-", "")
	for name, id := range map[string]string{
		"stored form":                     demo.ID,
		"upper case":                      strings.ToUpper(demo.ID),
		"braces":                          "{" + demo.ID + "}",
		"no hyphens":                      hex,
		"hyphens between groups of eight": hex[:8] + "-" + hex[8:16] + "-" + hex[16:24] + "-" + hex[24:],
		"a urn prefix":                    "urn:uuid:" + demo.ID,
		"surrounded by whitespace":        " \t" + demo.ID + " ",
	} {
		for _, method := range demoReadOnlyWrites {
			code, body := demoReadOnlyDo(r, method, demoReadOnlyPath("/sites/:id/reset", id))
			if code != http.StatusForbidden || body["code"] != "DEMO_SITE_READ_ONLY" {
				t.Errorf("%s with the demo's id as %s (%q): %d %v, want 403 DEMO_SITE_READ_ONLY", method, name, id, code, body)
			}
		}
	}

	// * Everything else reaches its handler, as it did before the fence: an ordinary site, a uuid no site has, and ids
	// * Postgres cannot read as a uuid at all (the lookup answers "not the demo site", it does not fail).
	for name, id := range map[string]string{
		"an ordinary site":      ordinary.ID,
		"an id no site has":     "00000000-0000-4000-8000-000000000000",
		"text":                  "not-a-uuid",
		"dots":                  "..",
		"a short number":        "123",
		"one digit too many":    demo.ID + "0",
		"a NUL byte":            demo.ID[:8] + "\x00" + demo.ID[8:],
		"bytes no encoding has": "\xff\xfe" + demo.ID,
		"a truncated demo id":   demo.ID[:23],
	} {
		for _, method := range demoReadOnlyWrites {
			code, body := demoReadOnlyDo(r, method, demoReadOnlyPath("/sites/:id/reset", id))
			if code != http.StatusOK || body["reached"] != true {
				t.Errorf("%s with the id %s (%q): %d %v, want it passed to the handler", method, name, id, code, body)
			}
		}
	}

	// * A soft-deleted demo row is still the demo's.
	if _, err := db.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, demo.ID); err != nil {
		t.Fatalf("soft-delete the demo site: %v", err)
	}
	if code, body := demoReadOnlyDo(r, http.MethodPost, demoReadOnlyPath("/sites/:id/reset", demo.ID)); code != http.StatusForbidden {
		t.Errorf("a write to the soft-deleted demo site: %d %v, want 403", code, body)
	}

	// * A lookup that really fails (the request's context is already cancelled, so Postgres is never asked) refuses the
	// * write with a 500 and never reaches the handler: for the demo's id and for an ordinary one alike.
	for _, id := range []string{demo.ID, ordinary.ID} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodDelete, demoReadOnlyPath("/sites/:id", id), nil).WithContext(ctx)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "reached") {
			t.Errorf("DELETE %s with a failing lookup: %d %s, want 500 and the handler never reached", id, w.Code, w.Body.String())
		}
	}
}
