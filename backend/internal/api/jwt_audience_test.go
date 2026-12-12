package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

// * audienceSessionRouter mirrors AuthMiddleware's real wiring: bearer or
// * cookie, userID read back out of context.
func audienceSessionRouter(cfg *config.Config) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(AuthMiddleware(cfg, nil))
	r.GET("/", func(c *gin.Context) {
		userID, _ := c.Get("userID")
		if userID == nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.Status(http.StatusOK)
	})
	return r
}

// * mintClaims signs an arbitrary MapClaims payload with the given secret —
// * a stand-in for whatever minted the token under test (ciphera-id, or one
// * of pulse's own mint sites).
func mintClaims(t *testing.T, secret string, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, err := tok.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return s
}

// * ciphera-id mints every access token with this claim shape (three mint
// * sites, all identical) — "aud": ["ciphera:id", "ciphera:pulse"].
func idBackendSessionClaims(sub string) jwt.MapClaims {
	return jwt.MapClaims{
		"sub":    sub,
		"org_id": "org-1",
		"role":   "owner",
		"aud":    []string{"ciphera:id", "ciphera:pulse"},
		"iat":    time.Now().Unix(),
		"exp":    time.Now().Add(time.Hour).Unix(),
	}
}

func TestAuthMiddleware_Audience_CookieWithCipheraIDAud_Allows(t *testing.T) {
	const secret = "aud-test-secret"
	cfg := &config.Config{JWTSecret: secret}
	r := audienceSessionRouter(cfg)

	tok := mintClaims(t, secret, idBackendSessionClaims("user-ok"))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: "access_token", Value: tok})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("a real ciphera-id session cookie must be accepted: got %d %s", w.Code, w.Body.String())
	}
}

func TestAuthMiddleware_Audience_BearerWithCipheraIDAud_Allows(t *testing.T) {
	const secret = "aud-test-secret"
	cfg := &config.Config{JWTSecret: secret}
	r := audienceSessionRouter(cfg)

	tok := mintClaims(t, secret, idBackendSessionClaims("user-ok"))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("a real ciphera-id session bearer must be accepted: got %d %s", w.Code, w.Body.String())
	}
}

func TestAuthMiddleware_Audience_CookieWithForeignAud_Rejects(t *testing.T) {
	const secret = "aud-test-secret"
	cfg := &config.Config{JWTSecret: secret}
	r := audienceSessionRouter(cfg)

	claims := idBackendSessionClaims("user-foreign")
	claims["aud"] = []string{"ciphera:warden"}
	tok := mintClaims(t, secret, claims)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: "access_token", Value: tok})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a token minted for a different audience (ciphera:warden) via cookie: got %d, want 401", w.Code)
	}
}

func TestAuthMiddleware_Audience_BearerWithForeignAud_Rejects(t *testing.T) {
	const secret = "aud-test-secret"
	cfg := &config.Config{JWTSecret: secret}
	r := audienceSessionRouter(cfg)

	claims := idBackendSessionClaims("user-foreign")
	claims["aud"] = []string{"ciphera:warden"}
	tok := mintClaims(t, secret, claims)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a token minted for a different audience (ciphera:warden) via bearer: got %d, want 401", w.Code)
	}
}

func TestAuthMiddleware_Audience_NoAudClaim_Rejects(t *testing.T) {
	const secret = "aud-test-secret"
	cfg := &config.Config{JWTSecret: secret}
	r := audienceSessionRouter(cfg)

	claims := idBackendSessionClaims("user-no-aud")
	delete(claims, "aud")
	tok := mintClaims(t, secret, claims)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a token with no aud claim at all: got %d, want 401", w.Code)
	}
}

// * A share-session token (pulse's own mint, aud ciphera:pulse:share) must
// * never be usable as a login-session bearer — it grants read access to one
// * password-protected public site, not an authenticated account.
func TestAuthMiddleware_Audience_ShareSessionTokenAsBearer_Rejects(t *testing.T) {
	const secret = "aud-test-secret"
	cfg := &config.Config{JWTSecret: secret}
	r := audienceSessionRouter(cfg)

	now := time.Now()
	tok := mintClaims(t, secret, jwt.MapClaims{
		"site_id": "site-1",
		"type":    "share_session",
		"aud":     AudienceShareSession,
		"iat":     now.Unix(),
		"exp":     now.Add(time.Hour).Unix(),
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a share-session token presented as a login bearer: got %d, want 401", w.Code)
	}
}

// * The internal admin surface (Warden's only path in) never leaned on the
// * JWT — InternalAuthMiddleware alone gates it. Proven both directions: a
// * foreign-audience bearer changes nothing when the secret is right, and it
// * grants nothing on its own when the secret is missing.
func TestInternalAuthMiddleware_NeverLeansOnTheJWT(t *testing.T) {
	const internalSecret = "internal-test-secret"
	const jwtSecret = "aud-test-secret"
	cfg := &config.Config{InternalSecretWarden: internalSecret, JWTSecret: jwtSecret}

	foreignBearer := mintClaims(t, jwtSecret, jwt.MapClaims{
		"sub": "someone", "aud": []string{"ciphera:warden"},
		"exp": time.Now().Add(time.Hour).Unix(),
	})

	t.Run("correct secret admits the request regardless of the JWT", func(t *testing.T) {
		reached := false
		r := routerWithInternalAuth(cfg, &reached)
		req := httptest.NewRequest(http.MethodPost, "/internal/thing", nil)
		req.Header.Set("X-Internal-Secret", internalSecret)
		req.Header.Set("Authorization", "Bearer "+foreignBearer)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !reached {
			t.Fatalf("a foreign-audience bearer must not block the internal secret: status=%d reached=%v", w.Code, reached)
		}
	})

	t.Run("a foreign-aud bearer with no secret is still refused", func(t *testing.T) {
		reached := false
		r := routerWithInternalAuth(cfg, &reached)
		req := httptest.NewRequest(http.MethodPost, "/internal/thing", nil)
		req.Header.Set("Authorization", "Bearer "+foreignBearer)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized || reached {
			t.Fatalf("a bearer JWT alone must not grant the internal surface: status=%d reached=%v", w.Code, reached)
		}
	})
}

// * validateShareSessionCookie must accept only a cookie minted with the share
// * audience, and reject one minted with no audience at all (the pre-D14
// * shape) and one minted with the session audience (cross-purpose reuse).
func TestValidateShareSessionCookie_Audience(t *testing.T) {
	const secret = "aud-test-secret"
	const siteID = "site-abc"

	mint := func(claims jwt.MapClaims) *gin.Context {
		gin.SetMode(gin.TestMode)
		tok := mintClaims(t, secret, claims)
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.AddCookie(&http.Cookie{Name: shareSessionCookieName, Value: tok})
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = req
		return c
	}

	now := time.Now()
	base := func() jwt.MapClaims {
		return jwt.MapClaims{
			"site_id": siteID,
			"type":    "share_session",
			"iat":     now.Unix(),
			"exp":     now.Add(time.Hour).Unix(),
		}
	}

	t.Run("minted with the share audience: accepted", func(t *testing.T) {
		claims := base()
		claims["aud"] = AudienceShareSession
		c := mint(claims)
		if !validateShareSessionCookie(c, secret, siteID) {
			t.Fatalf("a cookie minted with the share audience must validate")
		}
	})

	t.Run("minted with no audience: rejected", func(t *testing.T) {
		c := mint(base())
		if validateShareSessionCookie(c, secret, siteID) {
			t.Fatalf("a cookie minted with no audience must not validate")
		}
	})

	t.Run("minted with the session audience: rejected", func(t *testing.T) {
		claims := base()
		claims["aud"] = AudienceSession
		c := mint(claims)
		if validateShareSessionCookie(c, secret, siteID) {
			t.Fatalf("a session-audience cookie must not be usable as a share session")
		}
	})
}
