package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

// Per-app sessions S3: the frontend sends the access token as a Bearer, and its
// session cookies are host-only on pulse.ciphera.net — they never reach this
// host. Two things follow, and both are pinned here because both fail SILENTLY
// in the browser if they regress: a Bearer POST would 403 "CSRF token missing"
// on every mutation, and every Bearer GET would keep writing an apex csrf_token
// cookie that collides with id-backend's (design doc §3.1, §10.11).

func s3Token(t *testing.T, secret string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "user-s3", "org_id": "org-s3", "role": "owner",
		// * ciphera-id's real audience shape — see jwt_audience.go.
		"aud": []string{"ciphera:id", "ciphera:pulse"},
		"exp": time.Now().Add(10 * time.Minute).Unix(),
	})
	s, err := tok.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return s
}

func s3Router(cfg *config.Config) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(AuthMiddleware(cfg, nil))
	g := r.Group("")
	g.Use(RequireAuth())
	g.Use(CSRFMiddleware())
	g.GET("/read", func(c *gin.Context) { c.Status(http.StatusOK) })
	g.POST("/write", func(c *gin.Context) { c.Status(http.StatusOK) })
	return r
}

func setCookies(w *httptest.ResponseRecorder) []string {
	return w.Header().Values("Set-Cookie")
}

func TestBearer_SkipsCSRFOnMutation(t *testing.T) {
	cfg := &config.Config{JWTSecret: "test-secret", FrontendURL: "https://pulse.ciphera.net"}
	r := s3Router(cfg)

	req := httptest.NewRequest(http.MethodPost, "/write", nil)
	req.Header.Set("Authorization", "Bearer "+s3Token(t, cfg.JWTSecret))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("a Bearer-authenticated POST with no csrf pair must pass CSRF: got %d %s", w.Code, w.Body.String())
	}
}

func TestBearer_MintsNoCSRFCookie(t *testing.T) {
	cfg := &config.Config{JWTSecret: "test-secret", FrontendURL: "https://pulse.ciphera.net"}
	r := s3Router(cfg)

	req := httptest.NewRequest(http.MethodGet, "/read", nil)
	req.Header.Set("Authorization", "Bearer "+s3Token(t, cfg.JWTSecret))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("GET: %d", w.Code)
	}
	for _, c := range setCookies(w) {
		if strings.HasPrefix(c, "csrf_token=") {
			t.Fatalf("a Bearer session must not be handed an apex csrf_token cookie: %s", c)
		}
	}
}

// The controls: cookie-authenticated requests keep TODAY's behaviour exactly —
// the mint on read, and the double-submit check on write. Without these the
// two tests above could pass because CSRF was simply switched off.
func TestCookieAuth_StillMintsAndStillChecks(t *testing.T) {
	cfg := &config.Config{JWTSecret: "test-secret", FrontendURL: "https://pulse.ciphera.net"}
	r := s3Router(cfg)
	tok := s3Token(t, cfg.JWTSecret)

	get := httptest.NewRequest(http.MethodGet, "/read", nil)
	get.AddCookie(&http.Cookie{Name: "access_token", Value: tok})
	wg := httptest.NewRecorder()
	r.ServeHTTP(wg, get)
	minted := false
	for _, c := range setCookies(wg) {
		if strings.HasPrefix(c, "csrf_token=") {
			minted = true
		}
	}
	if wg.Code != http.StatusOK || !minted {
		t.Fatalf("a cookie session must still be minted a csrf_token: code=%d cookies=%v", wg.Code, setCookies(wg))
	}

	post := httptest.NewRequest(http.MethodPost, "/write", nil)
	post.AddCookie(&http.Cookie{Name: "access_token", Value: tok})
	wp := httptest.NewRecorder()
	r.ServeHTTP(wp, post)
	if wp.Code != http.StatusForbidden {
		t.Fatalf("a cookie-authenticated POST without the csrf pair must still be refused: got %d", wp.Code)
	}
}

// A request that carries BOTH a Bearer and an access_token cookie (the
// transition window: a returning browser still holds the apex cookie) is a
// Bearer request — the header wins in AuthMiddleware, so CSRF must not be
// demanded of it either.
func TestBearerAndCookieTogether_IsBearer(t *testing.T) {
	cfg := &config.Config{JWTSecret: "test-secret", FrontendURL: "https://pulse.ciphera.net"}
	r := s3Router(cfg)
	tok := s3Token(t, cfg.JWTSecret)

	post := httptest.NewRequest(http.MethodPost, "/write", nil)
	post.Header.Set("Authorization", "Bearer "+tok)
	post.AddCookie(&http.Cookie{Name: "access_token", Value: "stale-apex-token"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, post)
	if w.Code != http.StatusOK {
		t.Fatalf("Bearer + stale cookie must authenticate as Bearer and pass: got %d %s", w.Code, w.Body.String())
	}
}

// * ═══ THE SKIP IS KEYED ON THE VALIDATED FLAG, NEVER ON THE RAW HEADER ═══
// *
// * 🔴 Written because a mutation SURVIVED the four tests above: rewriting the
// * skip as `c.GetHeader("Authorization") != ""` keeps every one of them green.
// * The two are not equivalent. `ContextKeyAuthBearer` is set by AuthMiddleware
// * only AFTER the JWT validates, and only on the header branch, so it means
// * "this request proved itself with a Bearer". The raw header means only
// * "somebody sent a string", and a string is free.
// *
// * The difference bites wherever CSRFMiddleware is reachable without a
// * preceding, SUCCESSFUL AuthMiddleware — an optional-auth group, a reordered
// * chain, a future mount. There, a caller could append any Authorization header
// * to a request that is actually riding an ambient cookie and have the
// * double-submit check waived: exactly the "Bearer means authenticated by a
// * cookie" confusion ContextKeyAuthBearer's comment forbids.
// *
// * So this pins the negative case the others cannot: CSRF middleware alone, a
// * Bearer header present, no csrf pair — must still be REFUSED.
func TestCSRFSkip_IgnoresAnUnvalidatedAuthorizationHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	// * Deliberately NO AuthMiddleware: nothing has set ContextKeyAuthBearer.
	r.Use(CSRFMiddleware())
	r.POST("/write", func(c *gin.Context) { c.Status(http.StatusOK) })

	for _, header := range []string{"Bearer anything-at-all", "Bearer ", "Bearer", "not-even-a-bearer"} {
		req := httptest.NewRequest(http.MethodPost, "/write", nil)
		req.Header.Set("Authorization", header)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("an unvalidated Authorization header (%q) must NOT waive CSRF: got %d %s", header, w.Code, w.Body.String())
		}
	}
}
