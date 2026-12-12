package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

const (
	testOrgA  = "aaaaaaaa-0000-0000-0000-000000000001"
	testOrgB  = "bbbbbbbb-0000-0000-0000-000000000002"
	testSiteA = "11111111-0000-0000-0000-000000000001"
	testSiteB = "22222222-0000-0000-0000-000000000002"
	testRole  = "99999999-0000-0000-0000-000000000009"
)

type mockAPIKeyStore struct {
	key      *database.APIKey
	lookupBy []byte
	touched  chan string
	err      error
}

func (m *mockAPIKeyStore) GetAPIKeyByHash(ctx context.Context, keyHash []byte) (*database.APIKey, error) {
	m.lookupBy = keyHash
	if m.err != nil {
		return nil, m.err
	}
	if m.key == nil {
		return nil, database.ErrAPIKeyNotFound
	}
	return m.key, nil
}

func (m *mockAPIKeyStore) TouchAPIKeyLastUsed(ctx context.Context, keyID string) error {
	if m.touched != nil {
		select {
		case m.touched <- keyID:
		default:
		}
	}
	return nil
}

type mockSiteStore struct{ site *database.Site }

func (m *mockSiteStore) GetSiteByID(ctx context.Context, siteID string) (*database.Site, error) {
	if m.site == nil || m.site.ID != siteID {
		return nil, nil
	}
	return m.site, nil
}

func liveKey() *database.APIKey {
	return &database.APIKey{
		ID:             "key-1",
		OrganizationID: testOrgA,
		RoleID:         testRole,
		SiteIDs:        []string{testSiteA},
		ExpiresAt:      time.Now().Add(24 * time.Hour),
	}
}

// * Builds the route shape main.go uses for the key surface.
func keyRouter(store APIKeyStore, handler gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/public/v1")
	g.Use(APIKeyAuthMiddleware(store))
	g.GET("/probe", handler)
	return r
}

func TestAPIKeyAuth_ValidKeyAuthenticates(t *testing.T) {
	token, hash, _, _ := apikey.Generate(apikey.PrefixLive)
	key := liveKey()
	store := &mockAPIKeyStore{key: key, touched: make(chan string, 1)}

	var gotKey *database.APIKey
	var gotMode, gotRole any
	r := keyRouter(store, func(c *gin.Context) {
		gotKey, _ = APIKeyFromContext(c)
		gotMode, _ = c.Get(ctxAuthMode)
		gotRole, _ = c.Get(ctxRoleID)
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/public/v1/probe", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200", w.Code)
	}
	if gotKey == nil || gotKey.ID != key.ID {
		t.Error("the authenticated key was not placed in the context")
	}
	if gotMode != AuthModeAPIKey {
		t.Errorf("authMode: got %v, want %q", gotMode, AuthModeAPIKey)
	}
	if gotRole != testRole {
		t.Errorf("roleID: got %v, want %q — RequirePermission Path 1 depends on this", gotRole, testRole)
	}
	if string(store.lookupBy) != string(hash) {
		t.Error("lookup did not use the SHA-256 digest of the presented token")
	}

	select {
	case id := <-store.touched:
		if id != key.ID {
			t.Errorf("last_used_at recorded for %q, want %q", id, key.ID)
		}
	case <-time.After(2 * time.Second):
		t.Error("last_used_at was never recorded")
	}
}

// * THE critical assertion. Populating any of these lets a key flow into
// * middleware written for a browser session: EnsureMembership would INSERT an
// * organization_members row from a GET, and RequirePermission Path 3 grants every
// * permission when organizationRole is "owner".
func TestAPIKeyAuth_NeverSetsSessionContextKeys(t *testing.T) {
	token, _, _, _ := apikey.Generate(apikey.PrefixLive)
	store := &mockAPIKeyStore{key: liveKey()}

	forbidden := []string{"userID", "organizationID", "organizationRole"}
	present := map[string]any{}
	r := keyRouter(store, func(c *gin.Context) {
		for _, k := range forbidden {
			if v, ok := c.Get(k); ok {
				present[k] = v
			}
		}
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/public/v1/probe", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	r.ServeHTTP(httptest.NewRecorder(), req)

	for _, k := range forbidden {
		if v, ok := present[k]; ok {
			t.Errorf("context key %q was set to %v — an API key must never carry a session identity", k, v)
		}
	}
}

// * Every authentication failure must be indistinguishable. Leaking which one it
// * was tells an attacker whether the format is right, whether a token was ever
// * real, and whether a stolen key has been revoked yet.
func TestAPIKeyAuth_RejectionsAreIndistinguishable(t *testing.T) {
	valid, _, _, _ := apikey.Generate(apikey.PrefixLive)

	revoked := liveKey()
	revokedAt := time.Now().Add(-time.Hour)
	revoked.RevokedAt = &revokedAt

	expired := liveKey()
	expired.ExpiresAt = time.Now().Add(-time.Minute)

	cases := []struct {
		name   string
		header string
		store  *mockAPIKeyStore
	}{
		{"no header", "", &mockAPIKeyStore{key: liveKey()}},
		{"wrong scheme", "Basic " + valid, &mockAPIKeyStore{key: liveKey()}},
		{"empty bearer", "Bearer ", &mockAPIKeyStore{key: liveKey()}},
		{"malformed token", "Bearer not-a-token", &mockAPIKeyStore{key: liveKey()}},
		{"bad checksum", "Bearer pulse_sk_live_aaaaaaaaaaaaaaaaaaaaaaaaaa_zzzzzz", &mockAPIKeyStore{key: liveKey()}},
		{"unknown token", "Bearer " + valid, &mockAPIKeyStore{key: nil}},
		{"revoked key", "Bearer " + valid, &mockAPIKeyStore{key: revoked}},
		{"expired key", "Bearer " + valid, &mockAPIKeyStore{key: expired}},
	}

	var bodies []string
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reached := false
			r := keyRouter(tc.store, func(c *gin.Context) { reached = true; c.Status(http.StatusOK) })

			req := httptest.NewRequest(http.MethodGet, "/api/public/v1/probe", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusUnauthorized {
				t.Errorf("status: got %d, want 401", w.Code)
			}
			if reached {
				t.Error("the handler ran despite failed authentication")
			}
			bodies = append(bodies, w.Body.String())
		})
	}

	for i, b := range bodies {
		if b != bodies[0] {
			t.Errorf("case %q returned a different body than the first case:\n  %s\n  %s", cases[i].name, b, bodies[0])
		}
	}
}

func TestAPIKeyAuth_RejectsCredentialInQueryString(t *testing.T) {
	token, _, _, _ := apikey.Generate(apikey.PrefixLive)

	for _, param := range credentialQueryParams {
		t.Run(param, func(t *testing.T) {
			reached := false
			r := keyRouter(&mockAPIKeyStore{key: liveKey()},
				func(c *gin.Context) { reached = true; c.Status(http.StatusOK) })

			req := httptest.NewRequest(http.MethodGet, "/api/public/v1/probe?"+param+"="+token, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Errorf("status: got %d, want 400", w.Code)
			}
			if reached {
				t.Error("the handler ran despite a credential in the query string")
			}
		})
	}
}

func TestAPINoCORS(t *testing.T) {
	gin.SetMode(gin.TestMode)

	build := func() *gin.Engine {
		r := gin.New()
		// * Simulates the router-wide CORSMiddleware having already run.
		r.Use(func(c *gin.Context) {
			c.Header("Access-Control-Allow-Origin", "https://example.com")
			c.Header("Access-Control-Allow-Credentials", "true")
			c.Next()
		})
		g := r.Group("/api/public/v1")
		g.Use(APINoCORSMiddleware())
		g.GET("/probe", func(c *gin.Context) { c.Status(http.StatusOK) })
		return r
	}

	t.Run("strips CORS headers set upstream", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/public/v1/probe", nil)
		w := httptest.NewRecorder()
		build().ServeHTTP(w, req)

		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("Access-Control-Allow-Origin survived: %q — browser JS could read key responses", got)
		}
		if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Errorf("Access-Control-Allow-Credentials survived: %q", got)
		}
	})

	t.Run("rejects a request carrying an Origin", func(t *testing.T) {
		reached := false
		r := gin.New()
		g := r.Group("/api/public/v1")
		g.Use(APINoCORSMiddleware())
		g.GET("/probe", func(c *gin.Context) { reached = true; c.Status(http.StatusOK) })

		req := httptest.NewRequest(http.MethodGet, "/api/public/v1/probe", nil)
		req.Header.Set("Origin", "https://customer.example")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusBadRequest {
			t.Errorf("status: got %d, want 400", w.Code)
		}
		if reached {
			t.Error("the handler ran for a browser-originated request")
		}
		var body map[string]map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if body["error"]["code"] != "browser_origin_not_supported" {
			t.Errorf("error code: got %q", body["error"]["code"])
		}
	})
}

func TestVerifyAPIKeySiteAccess(t *testing.T) {
	gin.SetMode(gin.TestMode)

	orgA := testOrgA
	orgB := testOrgB

	cases := []struct {
		name       string
		key        *database.APIKey
		site       *database.Site
		requestID  string
		wantStatus int
		wantSite   bool
	}{
		{
			name:      "site named on the key is readable",
			key:       liveKey(),
			site:      &database.Site{ID: testSiteA, OrganizationID: &orgA},
			requestID: testSiteA,
			wantSite:  true,
		},
		{
			// * The key is valid and the site exists — it is simply not on the key.
			// * 404 rather than 403 so the API never confirms the site exists.
			name:       "a site in the same org but not on the key is 404",
			key:        liveKey(),
			site:       &database.Site{ID: testSiteB, OrganizationID: &orgA},
			requestID:  testSiteB,
			wantStatus: http.StatusNotFound,
		},
		{
			name: "an org-wide key cannot reach another tenant's site",
			key: func() *database.APIKey {
				k := liveKey()
				k.ScopeAllSites = true
				k.SiteIDs = []string{}
				return k
			}(),
			site:       &database.Site{ID: testSiteB, OrganizationID: &orgB},
			requestID:  testSiteB,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "a site that has moved organizations stops being readable",
			key:        liveKey(),
			site:       &database.Site{ID: testSiteA, OrganizationID: &orgB},
			requestID:  testSiteA,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "unknown site is 404",
			key:        liveKey(),
			site:       nil,
			requestID:  testSiteA,
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got *database.Site
			r := gin.New()
			r.GET("/s/:id", func(c *gin.Context) {
				c.Set(ctxAPIKey, tc.key)
				got = verifyAPIKeySiteAccess(c, &mockSiteStore{site: tc.site}, c.Param("id"))
				if got != nil {
					c.Status(http.StatusOK)
				}
			})

			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/s/"+tc.requestID, nil))

			if tc.wantSite {
				if got == nil {
					t.Fatalf("expected the site to be returned, got nil (status %d)", w.Code)
				}
				return
			}
			if got != nil {
				t.Error("a site was returned for a request that should have been refused")
			}
			if w.Code != tc.wantStatus {
				t.Errorf("status: got %d, want %d", w.Code, tc.wantStatus)
			}
		})
	}
}

// * An org-wide key must still be scoped to its OWN organization — "all sites"
// * means all of the key's org, not all sites in the database.
func TestAPIKeyCanReadSite_ScopeSemantics(t *testing.T) {
	perSite := liveKey()
	if !perSite.CanReadSite(testSiteA) {
		t.Error("a key naming site A cannot read site A")
	}
	if perSite.CanReadSite(testSiteB) {
		t.Error("a key naming only site A can read site B — per-site scoping is not enforced")
	}

	orgWide := liveKey()
	orgWide.ScopeAllSites = true
	orgWide.SiteIDs = []string{}
	if !orgWide.CanReadSite(testSiteB) {
		t.Error("an org-wide key cannot read an arbitrary site in its org")
	}

	var nilKey *database.APIKey
	if nilKey.CanReadSite(testSiteA) {
		t.Error("a nil key granted access")
	}
}

func TestAPIKeyIsLive(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)

	if !liveKey().IsLive(now) {
		t.Error("a fresh key is not live")
	}

	revoked := liveKey()
	revoked.RevokedAt = &past
	if revoked.IsLive(now) {
		t.Error("a revoked key is still live")
	}

	expired := liveKey()
	expired.ExpiresAt = past
	if expired.IsLive(now) {
		t.Error("an expired key is still live")
	}

	// * Revocation must win even if the expiry is in the future.
	both := liveKey()
	both.RevokedAt = &past
	both.ExpiresAt = now.Add(time.Hour)
	if both.IsLive(now) {
		t.Error("a revoked key with a future expiry is still live")
	}

	var nilKey *database.APIKey
	if nilKey.IsLive(now) {
		t.Error("a nil key is live")
	}
}

// * The fuse. An API-key principal must resolve through RequirePermission's Path 1
// * or be refused — Paths 2 and 3 are for human sessions and both are dangerous
// * here: Path 2 lazily INSERTs an organization_members row (a read request
// * performing an RBAC write that outlives revocation), and Path 3 grants EVERY
// * permission when the role slug is "owner".
// *
// * The key middleware does not set those context keys, so this is defence in
// * depth — it stays correct even if someone later adds them for convenience.
func TestRequirePermission_APIKeyNeverFallsThroughToOwner(t *testing.T) {
	gin.SetMode(gin.TestMode)

	build := func(seed func(*gin.Context)) (*gin.Engine, *bool) {
		reached := false
		r := gin.New()
		r.GET("/billing/invoices", func(c *gin.Context) {
			seed(c)
			c.Next()
		}, RequirePermission(database.NewTestClient(), nil, "billing.view"),
			func(c *gin.Context) { reached = true; c.Status(http.StatusOK) })
		return r, &reached
	}

	t.Run("api-key principal carrying an owner slug is refused", func(t *testing.T) {
		r, reached := build(func(c *gin.Context) {
			c.Set(ctxAuthMode, AuthModeAPIKey)
			// * The escalation this guards: the obvious implementation copies the
			// * minting user's role slug across.
			c.Set("organizationRole", "owner")
			c.Set("organizationID", testOrgA)
			c.Set("userID", "some-user")
		})

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/billing/invoices", nil))

		if w.Code != http.StatusForbidden {
			t.Errorf("status: got %d, want 403 — an API key reached an owner-only route", w.Code)
		}
		if *reached {
			t.Error("the billing handler ran for an API-key principal carrying an owner slug")
		}
	})

	t.Run("api-key principal with no resolvable role is refused", func(t *testing.T) {
		r, reached := build(func(c *gin.Context) {
			c.Set(ctxAuthMode, AuthModeAPIKey)
		})

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/billing/invoices", nil))

		if w.Code != http.StatusForbidden {
			t.Errorf("status: got %d, want 403", w.Code)
		}
		if *reached {
			t.Error("the handler ran for an unresolvable API-key principal")
		}
	})
}
