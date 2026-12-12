package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

func TestAuthMiddleware_NoToken_AllowsNext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{JWTSecret: "test-secret"}
	router := gin.New()
	router.Use(AuthMiddleware(cfg, nil))
	router.GET("/", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
}

func TestAuthMiddleware_InvalidToken_Rejects(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{JWTSecret: "test-secret"}
	router := gin.New()
	router.Use(AuthMiddleware(cfg, nil))
	router.GET("/", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer invalid-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
}

// TestAuthMiddleware_ValidToken_SetsContext pins what AuthMiddleware sets
// from a valid session JWT — PULSE-94 Phase 7: the person's identity only.
// Ciphera ID stopped minting org_id/role claims in Phase 6, and ResolveTeam
// (team_resolution.go) is the only writer of organizationID/organizationRole
// now, so a token that still happened to carry org_id/role (it should not)
// must NOT have them copied into context either.
func TestAuthMiddleware_ValidToken_SetsContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "test-secret"
	cfg := &config.Config{JWTSecret: secret}
	router := gin.New()
	router.Use(AuthMiddleware(cfg, nil))
	router.GET("/", func(c *gin.Context) {
		userID, _ := c.Get("userID")
		if userID != "user-123" {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "userID not set"})
			return
		}
		if _, ok := c.Get("organizationID"); ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "organizationID must not be set by AuthMiddleware"})
			return
		}
		if _, ok := c.Get("organizationRole"); ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "organizationRole must not be set by AuthMiddleware"})
			return
		}
		c.Status(http.StatusOK)
	})

	claims := jwt.MapClaims{
		"sub":    "user-123",
		"org_id": "org-456",
		"role":   "owner",
		// * ciphera-id mints every access token with this exact audience shape.
		"aud": []string{"ciphera:id", "ciphera:pulse"},
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Unix(),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenString, err := token.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+tokenString)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequireAuth_NoUserID_Rejects(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(RequireAuth())
	router.GET("/", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
}

func TestRequireAuth_WithUserID_Allows(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", "user-1")
		c.Next()
	})
	router.Use(RequireAuth())
	router.GET("/", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
}

func TestRequireAuth_OPTIONS_Skips(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(RequireAuth())
	router.OPTIONS("/", func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodOptions, "/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected 204, got %d", w.Code)
	}
}

// 🔴 PULSE-94 Phase 7: TestRequireOrganization_NoOrgID_Rejects and
// TestRequireOrganization_WithOrgID_Allows used to sit here. RequireOrganization
// is deleted — every mount it had was redundant with RequireTeam
// (team_resolution.go), which already ran first on every group that carried
// both and is what production now relies on exclusively. RequireTeam's own
// "no team → 403 TEAM_REQUIRED" / "team resolved → allowed" behaviour is
// pinned by team_resolution_test.go.

// * storeClientIPFor runs StoreClientIPMiddleware over a request carrying the
// * given headers and returns the IP it decided on.
func storeClientIPFor(t *testing.T, headers map[string]string) string {
	t.Helper()
	gin.SetMode(gin.TestMode)

	var got string
	router := gin.New()
	router.Use(StoreClientIPMiddleware())
	router.GET("/", func(c *gin.Context) {
		got = getClientIP(c)
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.1:12345"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	router.ServeHTTP(httptest.NewRecorder(), req)
	return got
}

func TestStoreClientIP_UsesForwardedForChain(t *testing.T) {
	// * Bunny sets X-Forwarded-For: <visitor>; Traefik appends the edge IP.
	got := storeClientIPFor(t, map[string]string{
		"X-Forwarded-For": "203.0.113.7, 89.187.165.194",
	})
	if got != "203.0.113.7" {
		t.Errorf("expected the visitor IP 203.0.113.7, got %q", got)
	}
}

// X-Bunny-Client-IP IS trusted, and takes precedence over X-Forwarded-For.
//
// ⚠️ THIS REVERSES AN EARLIER, DELIBERATE DECISION — read before changing it back. Two tests
// here previously asserted the opposite, on the reasoning that "the origin hostnames answer
// directly from the public internet", which made the custom header forgeable by anyone who
// found the origin. That premise ceased to be true on 01-08-2026, when origin lockdown went
// ENFORCING on all 11 `apps` Ingresses: `pulse-backend` carries
// `ingress-origin-auth-enforce`, so a request that did not pass Bunny is rejected at Traefik
// with 403 before this process sees it (verified live against the `-sks` hostname).
//
// Given that, the Bunny header is strictly BETTER than X-Forwarded-For[0]: Bunny SETS
// (overwrites) it at the edge, while XFF[0] is the client-controlled end of the chain.
//
// 🔻 IF `ingress-origin-auth-enforce` IS EVER REMOVED FROM THE pulse-backend INGRESS, REVERT
// THIS PREFERENCE — the header becomes forgeable again and a caller could hand themselves a
// fresh identity per request, defeating IP-keyed rate limiting and poisoning attribution.
func TestStoreClientIP_PrefersBunnyClientIPHeader(t *testing.T) {
	got := storeClientIPFor(t, map[string]string{
		"X-Bunny-Client-IP": "203.0.113.10",
		"X-Forwarded-For":   "198.51.100.99, 89.187.165.194",
	})
	if got != "203.0.113.10" {
		t.Fatalf("expected the Bunny-determined client IP to win, got %q", got)
	}
}

func TestStoreClientIP_UsesBunnyClientIPWhenAlone(t *testing.T) {
	got := storeClientIPFor(t, map[string]string{"X-Bunny-Client-IP": "203.0.113.10"})
	if got != "203.0.113.10" {
		t.Fatalf("expected the Bunny header to be used as the primary source, got %q", got)
	}
}

func TestStoreClientIP_FallsBackToRealIPThenPeer(t *testing.T) {
	if got := storeClientIPFor(t, map[string]string{"X-Real-Ip": "198.51.100.9"}); got != "198.51.100.9" {
		t.Errorf("expected X-Real-Ip 198.51.100.9, got %q", got)
	}
	if got := storeClientIPFor(t, nil); got != "10.0.0.1" {
		t.Errorf("expected the peer address 10.0.0.1, got %q", got)
	}
}

// TestStoreClientIP_PrefersBunnyHeader pins the client-IP source of truth.
//
// X-Bunny-Client-IP is preferred over X-Forwarded-For because Bunny's edge rule OVERWRITES it
// with its own determination of the client address, whereas XFF[0] is the client-controlled
// end of the chain. This is safe only because the Ingress enforces origin-auth
// (`ingress-origin-auth-enforce`), so nothing reaches this process without passing Bunny —
// if that annotation is ever removed from the pulse-backend Ingress, this preference must be
// revisited, because the header would become forgeable again.
func TestStoreClientIP_PrefersBunnyHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)

	run := func(headers map[string]string) string {
		r := gin.New()
		r.Use(StoreClientIPMiddleware())
		var got string
		r.GET("/", func(c *gin.Context) { got = getClientIP(c); c.Status(http.StatusOK) })
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		r.ServeHTTP(httptest.NewRecorder(), req)
		return got
	}

	if ip := run(map[string]string{
		"X-Bunny-Client-IP": "203.0.113.10",
		"X-Forwarded-For":   "198.51.100.99, 79.127.134.228",
	}); ip != "203.0.113.10" {
		t.Fatalf("Bunny header must win over XFF, got %q", ip)
	}

	// Absent Bunny header: fall back to the first XFF entry, as before.
	if ip := run(map[string]string{"X-Forwarded-For": "198.51.100.99, 79.127.134.228"}); ip != "198.51.100.99" {
		t.Fatalf("XFF fallback broken, got %q", ip)
	}

	// Neither present: X-Real-Ip.
	if ip := run(map[string]string{"X-Real-Ip": "198.51.100.7"}); ip != "198.51.100.7" {
		t.Fatalf("X-Real-Ip fallback broken, got %q", ip)
	}
}

// The wiper must still strip every IP-bearing header, plus the shared origin-auth token,
// so neither reaches a handler or a log sink.
func TestIPWiper_StripsIPAndTokenHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(StoreClientIPMiddleware())
	r.Use(IPWiperMiddleware())
	var leaked []string
	r.GET("/", func(c *gin.Context) {
		for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "X-Bunny-Client-IP", "X-Origin-Auth"} {
			if c.GetHeader(h) != "" {
				leaked = append(leaked, h)
			}
		}
		c.Status(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.1")
	req.Header.Set("X-Real-IP", "203.0.113.2")
	req.Header.Set("X-Bunny-Client-IP", "203.0.113.3")
	req.Header.Set("X-Origin-Auth", "shared-token")
	r.ServeHTTP(httptest.NewRecorder(), req)
	if len(leaked) > 0 {
		t.Fatalf("headers survived the wiper into the handler: %v", leaked)
	}
}

// TestLastActiveThrottle_AllowsOncePerIntervalPerKey pins PULSE-84 §4.3's
// rate directly, with an injected interval so the test needs no sleep longer
// than a few milliseconds and no database: the first touch for a key is
// allowed, an immediate repeat for the SAME key is refused, a DIFFERENT key
// is unaffected by the first key's cooldown, and once the interval has
// elapsed the same key is allowed again.
func TestLastActiveThrottle_AllowsOncePerIntervalPerKey(t *testing.T) {
	th := newLastActiveThrottle(20 * time.Millisecond)
	now := time.Now()

	if !th.allow("org1:user1", now) {
		t.Fatal("first touch for a key was refused, want allowed")
	}
	if th.allow("org1:user1", now.Add(5*time.Millisecond)) {
		t.Fatal("a touch 5ms after the last one was allowed, want refused (inside the interval)")
	}
	if !th.allow("org1:user2", now.Add(5*time.Millisecond)) {
		t.Fatal("a DIFFERENT (org, user) key was refused by the first key's cooldown")
	}
	if !th.allow("org1:user1", now.Add(21*time.Millisecond)) {
		t.Fatal("a touch after the interval elapsed was refused, want allowed")
	}
	// And the interval restarts from THAT touch, not the original one.
	if th.allow("org1:user1", now.Add(25*time.Millisecond)) {
		t.Fatal("a touch 4ms after the SECOND allowed touch was allowed, want refused")
	}
}

// 🔴 PULSE-94 Phase 7: TestAuthMiddleware_ClaimMode_AlsoSetsClaimKeys and
// TestAuthMiddleware_HeaderMode_SetsClaimKeysButNotTheActiveTeam used to sit
// here, pinning claim mode and header mode side by side. Claim mode — and
// the ctxClaimOrganizationID/ctxClaimOrganizationRole keys AuthMiddleware
// used to set for ResolveTeam's heal to read — are both deleted: header mode
// is the only mode now, and TestAuthMiddleware_ValidToken_SetsContext above
// pins that AuthMiddleware sets only the person's identity.

// PULSE-89 (§6(b), §12's build spec item "CORS and deploy order"): the
// dashboard's preflight must list X-Pulse-Team, or a frontend that starts
// sending the header fails every preflight before this API even sees it.
// The MCP-metadata branch is a separate, credential-free, any-origin surface
// with nothing to scope a team against — it must NOT gain this header.
func TestCORSMiddleware_PreflightListsXPulseTeam(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{CORSOrigin: "https://pulse.ciphera.net"}
	router := gin.New()
	router.Use(CORSMiddleware(cfg, features.Off()))
	router.OPTIONS("/api/v1/sites", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	req := httptest.NewRequest(http.MethodOptions, "/api/v1/sites", nil)
	req.Header.Set("Origin", "https://pulse.ciphera.net")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	got := w.Header().Get("Access-Control-Allow-Headers")
	if !strings.Contains(got, "X-Pulse-Team") {
		t.Errorf("Access-Control-Allow-Headers = %q, want it to contain X-Pulse-Team", got)
	}
}

func TestCORSMiddleware_MCPMetadataBranchDoesNotGainXPulseTeam(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{CORSOrigin: "https://pulse.ciphera.net"}
	router := gin.New()
	router.Use(CORSMiddleware(cfg, featurestest.New()))
	router.OPTIONS("/.well-known/oauth-protected-resource", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	req := httptest.NewRequest(http.MethodOptions, "/.well-known/oauth-protected-resource", nil)
	req.Header.Set("Origin", "https://some-mcp-client.example")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	got := w.Header().Get("Access-Control-Allow-Headers")
	if strings.Contains(got, "X-Pulse-Team") {
		t.Errorf("MCP-metadata branch's Access-Control-Allow-Headers = %q, must NOT contain X-Pulse-Team", got)
	}
	if got != "MCP-Protocol-Version, Accept" {
		t.Errorf("Access-Control-Allow-Headers = %q, want the fixed MCP-metadata set unchanged", got)
	}
}
