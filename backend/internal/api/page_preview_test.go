package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/gin-gonic/gin"
)

// The page-preview endpoint serves performance imagery of a member's own site
// to the dashboard's scroll-depth card. Two properties, each RED under the
// obvious mutation:
//
//   - member-strict: a foreign org gets 403 (switch the
//     handler to verifySiteAccess and the first test goes red — the same F3
//     class the go/ast share-allowlist test guards estate-wide);
//   - absence is 404, not 500 and not 200-with-zeros: a site whose checks
//     carry no capture yet (Performance disabled, or pre-148 history) renders
//     the card's fallback off this signal.
func TestPagePreviewIsMemberStrict(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	orgA := dbtesting.SeedOrg(t, db)
	orgB := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgA)

	// The exact exposure case: the victim site is PUBLIC. Without this, a
	// private site 403s a foreign org under EITHER access check and the
	// verifySiteAccess mutant survives — proven by running exactly that mutant.
	if _, err := db.DB().Exec(`UPDATE sites SET is_public = true WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("mark site public: %v", err)
	}

	router := gin.New()
	router.Use(setOrg(orgB))
	router.GET("/sites/:id/performance/page-preview", GetPagePreviewHandler(db))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/performance/page-preview", nil))
	if w.Code != http.StatusForbidden {
		t.Errorf("foreign org got %d, want 403 — another tenant must never reach this site's imagery", w.Code)
	}
}

func TestPagePreviewAbsenceIs404ForMember(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	orgA := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgA)

	router := gin.New()
	router.Use(setOrg(orgA))
	router.GET("/sites/:id/performance/page-preview", GetPagePreviewHandler(db))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/performance/page-preview", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("member with no capture got %d, want 404 — absence is a state the card renders, not an outage", w.Code)
	}
}

// The anonymous twin (02-09-2026, the share surface's scroll-depth catch-up).
// Paired: a PUBLIC site's preview is reachable with no session at all — the
// access check passes and the miss is the ordinary no-capture 404, proven by
// the handler's own sentence — while a PRIVATE site is refused without that
// sentence, so anonymity buys exactly the sites their owners published.
func TestPagePreviewPublicTwin(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	orgA := dbtesting.SeedOrg(t, db)
	publicSite := dbtesting.SeedSite(t, db, orgA)
	privateSite := dbtesting.SeedSite(t, db, orgA)
	if _, err := db.DB().Exec(`UPDATE sites SET is_public = true WHERE id = $1`, publicSite.ID); err != nil {
		t.Fatalf("mark site public: %v", err)
	}

	// No setOrg middleware: the caller is anonymous, like every share reader.
	router := gin.New()
	router.GET("/public/sites/:id/page-preview", PublicPagePreviewHandler(db))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/public/sites/"+publicSite.ID+"/page-preview", nil))
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "no page preview available") {
		t.Errorf("anonymous read of a PUBLIC site: got %d %q, want the no-capture 404 — access must pass, absence is the only miss",
			w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/public/sites/"+privateSite.ID+"/page-preview", nil))
	if w.Code == http.StatusOK || strings.Contains(w.Body.String(), "no page preview available") {
		t.Errorf("anonymous read of a PRIVATE site got %d %q — the access check let it through",
			w.Code, w.Body.String())
	}
}
