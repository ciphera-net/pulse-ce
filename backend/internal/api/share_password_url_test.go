package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestSharePasswordInURLDoesNotAuthenticate pins the removal of the ?password=
// query fallback. A password in a URL outlives the request — browser history,
// Referer headers, proxy and access logs — so the ONLY grant for a
// password-protected share is the session cookie issued by
// POST /public/sites/:id/auth. The correct password in the query string must
// be worth exactly as much as no password at all, and the cookie path must
// still work (scoped to its own site). DB-backed: verifySiteAccess loads the
// real site row. MUST stay named in .woodpecker/test.yml's anchored
// ./internal/api -run list or CI never executes it.
func TestSharePasswordInURLDoesNotAuthenticate(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	const password = "correct-horse-battery"
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if _, err := db.DB().Exec(`UPDATE sites SET is_public = true, timezone = 'UTC', password_hash = $1 WHERE id = $2`, string(hash), site.ID); err != nil {
		t.Fatalf("protect site: %v", err)
	}

	const secret = "share-test-secret"
	prev := jwtSecretForAccess
	jwtSecretForAccess = secret
	t.Cleanup(func() { jwtSecretForAccess = prev })

	// Anonymous caller — no auth middleware, like a shared-link visitor.
	r := gin.New()
	r.GET("/sites/:id/stats", GetStatsHandler(db))

	get := func(path string, cookie string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: shareSessionCookieName, Value: cookie})
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// The CORRECT password in the URL must not authenticate.
	if w := get("/sites/"+site.ID+"/stats?period=30d&password="+password, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("correct ?password= got %d, want 401 — the query-param fallback is back", w.Code)
	}
	// No credentials at all: same 401, and it must carry the is_protected
	// marker the share page keys the password form on.
	w := get("/sites/"+site.ID+"/stats?period=30d", "")
	if w.Code != http.StatusUnauthorized {
		t.Errorf("no credentials got %d, want 401", w.Code)
	}
	if body := w.Body.String(); !strings.Contains(body, `"is_protected":true`) {
		t.Errorf("401 body lost the is_protected marker: %s", body)
	}

	mint := func(siteID string) string {
		now := time.Now()
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"site_id": siteID,
			"type":    "share_session",
			"aud":     AudienceShareSession,
			"iat":     now.Unix(),
			"exp":     now.Add(time.Hour).Unix(),
		})
		s, err := tok.SignedString([]byte(secret))
		if err != nil {
			t.Fatalf("mint cookie: %v", err)
		}
		return s
	}

	// The surviving grant: a valid session cookie for THIS site.
	if w := get("/sites/"+site.ID+"/stats?period=30d", mint(site.ID)); w.Code != http.StatusOK {
		t.Errorf("valid share cookie got %d, want 200: %s", w.Code, w.Body.String())
	}
	// A cookie minted for another site must not cross over.
	other := dbtesting.SeedSite(t, db, org)
	if w := get("/sites/"+site.ID+"/stats?period=30d", mint(other.ID)); w.Code != http.StatusUnauthorized {
		t.Errorf("foreign-site cookie got %d, want 401", w.Code)
	}
}
