//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The operator's API and MCP routes. No database: the view is apiusage.BuildOverview's, tested there, and the reads
// are tested against Postgres in internal/database; this pins the routes' answers, their auth, the revoke's operator
// rule and its audit row, and their mounts.

const (
	usageTeam     = "11111111-1111-4111-8111-111111111111"
	usageGrant    = "33333333-3333-4333-8333-333333333333"
	usageOperator = "44444444-4444-4444-8444-444444444444"
)

type usageSource struct{ fail bool }

func (s *usageSource) ListAllAPIKeys(context.Context) ([]*database.APIKey, error) {
	if s.fail {
		return nil, errors.New("database down")
	}
	return []*database.APIKey{{ID: "22222222-2222-4222-8222-222222222222", OrganizationID: usageTeam, Name: "Grafana",
		KeyPrefix: "pulse_sk_live", KeyLast4: "Zq9x", CreatedAt: time.Now().Add(-48 * time.Hour),
		ExpiresAt: time.Now().Add(48 * time.Hour)}}, nil
}
func (s *usageSource) ListAllMCPGrants(context.Context) ([]database.AdminMCPGrant, error) {
	kind := "cimd"
	return []database.AdminMCPGrant{{MCPGrant: database.MCPGrant{ID: usageGrant, OrganizationID: usageTeam,
		UserID: usageOperator, ClientName: "Claude", RedirectURI: "https://claude.ai/api/mcp/auth_callback",
		CreatedAt: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(24 * time.Hour)}, ClientKind: &kind}}, nil
}
func (s *usageSource) ListAPIUsageCounts(context.Context, time.Time) ([]database.APIUsageCount, error) {
	k := "22222222-2222-4222-8222-222222222222"
	return []database.APIUsageCount{{APIKeyID: &k, Endpoint: "/api/public/v1/sites", Status: 200, Count: 4}}, nil
}
func (s *usageSource) ListMCPTokenCounts(context.Context, time.Time) ([]database.MCPTokenCount, error) {
	return []database.MCPTokenCount{{GrantID: usageGrant, Kind: database.MCPTokenAccess, Count: 1}}, nil
}
func (s *usageSource) GetOrganizationsByIDs(context.Context, []string) (map[string]database.OrganizationDirectoryRow, error) {
	return map[string]database.OrganizationDirectoryRow{usageTeam: {Name: "Harbour Notes"}}, nil
}

// grantStore is the revoke's store: one connection, the audit rows written, and every call it was asked.
type grantStore struct {
	grant     *database.MCPGrant // nil: no connection has the id
	revokeErr error
	readErr   error
	calls     []string
	audits    []grantAuditRow
}

type grantAuditRow struct {
	org, action, resource string
	actor                 *string
	payload               map[string]any
}

func (s *grantStore) RevokeMCPGrant(_ context.Context, orgID, grantID, reason string) (*database.MCPGrant, error) {
	s.calls = append(s.calls, "revoke org="+orgID+" id="+grantID+" reason="+reason)
	if s.revokeErr != nil {
		return nil, s.revokeErr
	}
	if s.grant == nil || s.grant.ID != grantID || s.grant.RevokedAt != nil {
		return nil, database.ErrMCPGrantNotFound
	}
	now := time.Now()
	s.grant.RevokedAt, s.grant.RevokedReason = &now, &reason
	g := *s.grant
	return &g, nil
}
func (s *grantStore) GetMCPGrantByID(_ context.Context, grantID string) (*database.MCPGrant, error) {
	s.calls = append(s.calls, "read id="+grantID)
	if s.readErr != nil {
		return nil, s.readErr
	}
	if s.grant == nil || s.grant.ID != grantID {
		return nil, database.ErrMCPGrantNotFound
	}
	g := *s.grant
	return &g, nil
}
func (s *grantStore) InsertAuditLog(_ context.Context, orgID string, actorID *string, _ *string, action, resourceType string, payload interface{}) error {
	p, _ := payload.(map[string]any)
	s.audits = append(s.audits, grantAuditRow{org: orgID, action: action, resource: resourceType, actor: actorID, payload: p})
	return nil
}

func liveGrant() *database.MCPGrant {
	return &database.MCPGrant{ID: usageGrant, OrganizationID: usageTeam, UserID: "55555555-5555-4555-8555-555555555555",
		ClientName: "Claude", ClientVerified: true, ScopeAllSites: true, SiteIDs: []string{},
		CreatedAt: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(24 * time.Hour)}
}

func apiUsageRouter(src *usageSource, store *grantStore) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret, InternalSecretID: "the-id-service-secret"}
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin", RequireInternalCaller("admin", InternalCallerWarden))
	ga.GET("/api-usage", AdminAPIUsageHandler(src, 90))
	ga.POST("/mcp/grants/:id/revoke", AdminRevokeMCPGrantHandler(store))
	return r
}

func callAPIUsage(r *gin.Engine, method, path, secret, operator string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if secret != "" {
		req.Header.Set("X-Internal-Secret", secret)
	}
	if operator != "" {
		req.Header.Set(OperatorIDHeader, operator)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

const revokePath = "/internal/admin/mcp/grants/" + usageGrant + "/revoke"

// TestAdminAPIUsage_AnswersTheOverview: Warden's key reads every key and connection with the window and the headline,
// never a key's display fragments or a redirect URI; a failed read is a 500 with a sentence, never a partial view.
func TestAdminAPIUsage_AnswersTheOverview(t *testing.T) {
	w := callAPIUsage(apiUsageRouter(&usageSource{}, &grantStore{}), http.MethodGet, "/internal/admin/api-usage", testInternalSecret, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var got struct {
		WindowDays    int  `json:"window_days"`
		RetentionDays *int `json:"retention_days"`
		Counts        struct {
			LiveKeys            int `json:"live_keys"`
			Requests            int `json:"requests"`
			ConnectedAssistants int `json:"connected_assistants"`
		} `json:"counts"`
		APIKeys []struct {
			TeamName *string `json:"team_name"`
			Status   string  `json:"status"`
			Requests int     `json:"requests"`
		} `json:"api_keys"`
		MCPGrants []struct {
			ClientKind *string `json:"client_kind"`
			LiveTokens int     `json:"live_tokens"`
		} `json:"mcp_grants"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.WindowDays != 30 || got.RetentionDays == nil || *got.RetentionDays != 90 {
		t.Errorf("window %d retention %v; want 30 and the configured 90", got.WindowDays, got.RetentionDays)
	}
	if got.Counts.LiveKeys != 1 || got.Counts.Requests != 4 || got.Counts.ConnectedAssistants != 1 ||
		len(got.APIKeys) != 1 || len(got.MCPGrants) != 1 {
		t.Fatalf("answer %s", w.Body.String())
	}
	if k := got.APIKeys[0]; k.TeamName == nil || *k.TeamName != "Harbour Notes" || k.Status != "live" || k.Requests != 4 {
		t.Errorf("key %+v", k)
	}
	if g := got.MCPGrants[0]; g.ClientKind == nil || *g.ClientKind != "cimd" || g.LiveTokens != 1 {
		t.Errorf("connection %+v", g)
	}
	for _, banned := range []string{"pulse_sk_live", "Zq9x", "auth_callback", "key_last4"} {
		if strings.Contains(w.Body.String(), banned) {
			t.Errorf("the answer carries %q", banned)
		}
	}

	w = callAPIUsage(apiUsageRouter(&usageSource{fail: true}, &grantStore{}), http.MethodGet, "/internal/admin/api-usage", testInternalSecret, "")
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "could not be read") || strings.Contains(w.Body.String(), "database down") {
		t.Errorf("failure: %d %s; want a 500 with the route's sentence and not the cause", w.Code, w.Body.String())
	}
}

// TestAdminAPIUsage_IsWardensAlone: both routes. No key, 401; a wrong key, 401; another caller's key (ciphera-id's), 403;
// Warden's, through.
func TestAdminAPIUsage_IsWardensAlone(t *testing.T) {
	for _, route := range []struct{ method, path string }{{http.MethodGet, "/internal/admin/api-usage"}, {http.MethodPost, revokePath}} {
		for _, c := range []struct {
			name   string
			secret string
			want   int
		}{{"no key", "", http.StatusUnauthorized}, {"a wrong key", "not-a-key", http.StatusUnauthorized},
			{"another caller's key", "the-id-service-secret", http.StatusForbidden}, {"Warden's key", testInternalSecret, http.StatusOK}} {
			store := &grantStore{grant: liveGrant()}
			if w := callAPIUsage(apiUsageRouter(&usageSource{}, store), route.method, route.path, c.secret, usageOperator); w.Code != c.want {
				t.Errorf("%s %s, %s: %d, want %d", route.method, route.path, c.name, w.Code, c.want)
			}
			if c.want != http.StatusOK && len(store.calls) != 0 {
				t.Errorf("%s %s, %s: the store was asked %v", route.method, route.path, c.name, store.calls)
			}
		}
	}
}

// TestAdminRevokeMCPGrant_ResolvesTheOperatorBeforeAnything: no operator, a malformed one, or a malformed connection id
// is a 400, and the store is never asked: neither the revoke nor a read.
//
// MUST FAIL ON: the operator resolved after the revoke (an unattributable revoke would happen first, and the best-effort
// audit row could not name anyone); a malformed id reaching the database.
func TestAdminRevokeMCPGrant_ResolvesTheOperatorBeforeAnything(t *testing.T) {
	for _, c := range []struct {
		name, path, operator string
	}{
		{"no operator", revokePath, ""},
		{"an operator that is not a UUID", revokePath, "me"},
		{"a connection id that is not a UUID", "/internal/admin/mcp/grants/not-a-uuid/revoke", usageOperator},
	} {
		store := &grantStore{grant: liveGrant()}
		w := callAPIUsage(apiUsageRouter(&usageSource{}, store), http.MethodPost, c.path, testInternalSecret, c.operator)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400: %s", c.name, w.Code, w.Body.String())
		}
		if len(store.calls) != 0 || len(store.audits) != 0 || store.grant.RevokedAt != nil {
			t.Errorf("%s: the store was asked %v and wrote %d audit rows; a refused request must reach nothing", c.name, store.calls, len(store.audits))
		}
	}
}

// TestAdminRevokeMCPGrant_RevokesAsTheSettingsPageDoesAndAudits: a live connection is revoked through the shared revoke
// with reason "operator", in no team's scope, and the team's audit log gets one row naming the operator.
//
// MUST FAIL ON: a reason other than "operator" (the team's history would say the customer did it); the revoke scoped
// to a team (an operator reaches every team); no audit row, or one naming nobody or somebody else.
func TestAdminRevokeMCPGrant_RevokesAsTheSettingsPageDoesAndAudits(t *testing.T) {
	store := &grantStore{grant: liveGrant()}
	w := callAPIUsage(apiUsageRouter(&usageSource{}, store), http.MethodPost, revokePath, testInternalSecret, usageOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var got adminRevokeAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.AlreadyRevoked || got.GrantID != usageGrant || got.OrganizationID != usageTeam || got.RevokedReason == nil ||
		*got.RevokedReason != database.MCPRevokedByOperator || got.RevokedAt.IsZero() {
		t.Errorf("answer %+v", got)
	}
	if len(store.calls) != 1 || store.calls[0] != "revoke org= id="+usageGrant+" reason=operator" {
		t.Errorf("store calls %v; want one unscoped revoke with reason operator", store.calls)
	}
	if len(store.audits) != 1 {
		t.Fatalf("%d audit rows, want 1", len(store.audits))
	}
	a := store.audits[0]
	if a.org != usageTeam || a.action != "mcp_connection_revoked" || a.resource != "mcp_connection" || a.actor == nil ||
		*a.actor != usageOperator || a.payload["reason"] != "operator" || a.payload["connection_id"] != usageGrant {
		t.Errorf("audit row %+v (actor %v)", a, a.actor)
	}
}

// TestAdminRevokeMCPGrant_IsIdempotent: a connection that already stopped answers 200 with already_revoked, its FIRST
// revocation's time and reason, and nothing written.
//
// MUST FAIL ON: an already revoked connection answered as an error (a retried revoke would read as a failure); its
// reason overwritten with "operator"; a second audit row for a revoke that changed nothing.
func TestAdminRevokeMCPGrant_IsIdempotent(t *testing.T) {
	first := time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)
	g := liveGrant()
	g.RevokedAt, g.RevokedReason = &first, ptr(database.MCPRevokedByUser)
	store := &grantStore{grant: g}
	w := callAPIUsage(apiUsageRouter(&usageSource{}, store), http.MethodPost, revokePath, testInternalSecret, usageOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var got adminRevokeAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.AlreadyRevoked || !got.RevokedAt.Equal(first) || got.RevokedReason == nil || *got.RevokedReason != "user" {
		t.Errorf("answer %+v; want already revoked, on 2 November, by the user", got)
	}
	if len(store.audits) != 0 {
		t.Errorf("%d audit rows for a revoke that changed nothing", len(store.audits))
	}
}

// TestAdminRevokeMCPGrant_UnknownAndFailuresAreSaid: an id no connection has is a 404 with a sentence; a failed revoke
// or read is a 500 with a sentence and not the cause.
func TestAdminRevokeMCPGrant_UnknownAndFailuresAreSaid(t *testing.T) {
	store := &grantStore{}
	w := callAPIUsage(apiUsageRouter(&usageSource{}, store), http.MethodPost, revokePath, testInternalSecret, usageOperator)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "no connection with that id") || len(store.audits) != 0 {
		t.Errorf("unknown: %d %s", w.Code, w.Body.String())
	}
	for _, store := range []*grantStore{
		{grant: liveGrant(), revokeErr: errors.New("database down")},
		{grant: nil, readErr: errors.New("database down")},
	} {
		w := callAPIUsage(apiUsageRouter(&usageSource{}, store), http.MethodPost, revokePath, testInternalSecret, usageOperator)
		if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "database down") ||
			!strings.Contains(w.Body.String(), "could not be revoked") {
			t.Errorf("failure: %d %s; want a 500 with the route's sentence and not the cause", w.Code, w.Body.String())
		}
	}
}

// TestAdminAPIUsage_IsMountedOnlyOnTheInternalAdminSurface reads main.go: each handler mounted once, on internalAdmin,
// with its verb and path; a comment naming a handler does not count as a mount.
func TestAdminAPIUsage_IsMountedOnlyOnTheInternalAdminSurface(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	code := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(src), "")
	code = regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(code, "")
	for handler, want := range map[string]*regexp.Regexp{
		"AdminAPIUsageHandler":       regexp.MustCompile(`^internalAdmin\.GET\("/api-usage", api\.AdminAPIUsageHandler\(db, cfg\.APIKeyUsageRetentionDays\)\)$`),
		"AdminRevokeMCPGrantHandler": regexp.MustCompile(`^internalAdmin\.POST\("/mcp/grants/:id/revoke", api\.AdminRevokeMCPGrantHandler\(db\)\)$`),
	} {
		var mounts []string
		for _, line := range strings.Split(code, "\n") {
			if strings.Contains(line, handler+"(") {
				mounts = append(mounts, strings.TrimSpace(line))
			}
		}
		if len(mounts) != 1 {
			t.Errorf("%s must be mounted exactly once, found %d: %v", handler, len(mounts), mounts)
			continue
		}
		if !want.MatchString(mounts[0]) {
			t.Errorf("%s mounted outside internalAdmin, with the wrong verb or path, or without its arguments:\n  %s", handler, mounts[0])
		}
	}
}
