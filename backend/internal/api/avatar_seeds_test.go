//go:build !community

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/avatars"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/identity"
)

// PUL-21 step 2: the person-bearing dashboard routes carry `avatar_seeds`,
// the stored seeds of exactly the people they already show.

// seedFor is a stand-in id-backend's answer: a deterministic 22-character seed.
func seedFor(id string) string { return strings.ReplaceAll(id, "-", "")[:22] }

// withFakeIDBackend installs a resolver over a real identity.Client talking to
// an httptest id-backend that has a seed for every id in `seeded`, and records
// which ids it was asked about.
func withFakeIDBackend(t *testing.T, seeded ...string) *[]string {
	t.Helper()
	asked := &[]string{}
	have := map[string]bool{}
	for _, id := range seeded {
		have[id] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/identity-read/v1/users/avatar-seeds" || r.Header.Get("X-Internal-Secret") != "read-key" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			UserIDs []string `json:"user_ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		*asked = append(*asked, body.UserIDs...)
		out := map[string]string{}
		for _, id := range body.UserIDs {
			if have[id] {
				out[id] = seedFor(id)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"avatar_seeds": out})
	}))
	t.Cleanup(srv.Close)
	SetAvatarResolver(avatars.New(identity.New(srv.URL, "read-key"), nil))
	t.Cleanup(func() { SetAvatarResolver(nil) })
	return asked
}

func decodeSeeds(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	var body struct {
		AvatarSeeds *map[string]string `json:"avatar_seeds"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	if body.AvatarSeeds == nil {
		t.Fatalf("no avatar_seeds object on the response: %s", w.Body.String())
	}
	return *body.AvatarSeeds
}

func TestListOrganizationMembersHandler_CarriesAvatarSeeds(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-avatars-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	member := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")
	path := "/api/v1/organizations/" + org.ID + "/members"

	// Without ciphera-id configured: an empty object, never null or absent.
	SetAvatarResolver(nil)
	w := orgMembersDo(t, orgMembersRouter(db, member), http.MethodGet, path)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"avatar_seeds":{}`) {
		t.Fatalf("no resolver: %d %s", w.Code, w.Body.String())
	}

	// The member generated one, the owner did not: only the member appears,
	// and id-backend was asked about exactly the two people on the roster.
	asked := withFakeIDBackend(t, member)
	w = orgMembersDo(t, orgMembersRouter(db, member), http.MethodGet, path)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	seeds := decodeSeeds(t, w)
	if len(seeds) != 1 || seeds[member] != seedFor(member) {
		t.Fatalf("avatar_seeds = %v, want only the member's", seeds)
	}
	if len(*asked) != 2 {
		t.Fatalf("asked id-backend about %v, want exactly the 2 members", *asked)
	}
}

// Ruling D2: past records keep the avatar a person chose, even after they
// leave. The audit route returns the seeds of the actors on the page; a system
// action has no actor and asks about nobody.
func TestListAuditLogHandlerCarriesAvatarSeeds(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-audit-av-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	departed := uuid.New().String() // acted, then left: not on the roster
	if err := db.InsertAuditLog(ctx, org.ID, &departed, nil, "site_created", "site", map[string]string{}); err != nil {
		t.Fatalf("seed audit: %v", err)
	}
	if err := db.InsertAuditLog(ctx, org.ID, nil, nil, "plan_changed", "billing", map[string]string{}); err != nil {
		t.Fatalf("seed system audit: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org.ID) })

	asked := withFakeIDBackend(t, departed)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/audit", func(c *gin.Context) { c.Set("organizationID", org.ID); c.Next() }, ListAuditLogHandler(db))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/audit", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	seeds := decodeSeeds(t, w)
	if len(seeds) != 1 || seeds[departed] != seedFor(departed) {
		t.Fatalf("avatar_seeds = %v, want the departed actor's", seeds)
	}
	if len(*asked) != 1 || (*asked)[0] != departed {
		t.Fatalf("asked id-backend about %v, want only the one actor", *asked)
	}
}

// MCP "Connected by" (D2): the grant owner's seed rides with the connection list.
func TestMCPOAuthConnectedAppsCarriesAvatarSeeds(t *testing.T) {
	e := newOAuthEnv(t)
	e.connect(t, `{"scope_all_sites":true}`)
	// Answer a seed for whoever connected it, without assuming which fixture
	// user that is.
	adminTok := e.session(t, e.admin, "admin")
	var first struct {
		Connections []connectedAppView `json:"connections"`
	}
	_ = json.Unmarshal(e.do(t, http.MethodGet, "/api/v1/connected-apps", adminTok, "", "", nil).Body.Bytes(), &first)
	if len(first.Connections) != 1 {
		t.Fatalf("want one connection, got %d", len(first.Connections))
	}
	grantOwner := first.Connections[0].UserID

	withFakeIDBackend(t, grantOwner)
	w := e.do(t, http.MethodGet, "/api/v1/connected-apps", adminTok, "", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if seeds := decodeSeeds(t, w); len(seeds) != 1 || seeds[grantOwner] != seedFor(grantOwner) {
		t.Fatalf("avatar_seeds = %v, want the grant owner's", seeds)
	}
}
