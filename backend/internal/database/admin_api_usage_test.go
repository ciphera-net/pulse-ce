package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The reads behind the operator's API and MCP view (internal/apiusage) and the operator revoke's storage. Postgres
// holds what these pin: a GROUP BY, a LEFT JOIN, an expiry bound, migration 285's CHECK.

// usageKey creates an API key for the fixture's team on its admin role and removes it (and its usage rows, by cascade)
// when the test ends, before the team itself is removed.
func usageKey(t *testing.T, f *mcpFixture, name string) *database.APIKey {
	t.Helper()
	ctx := context.Background()
	var roleID string
	if err := f.db.DB().QueryRow(`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = 'owner'`, f.org).Scan(&roleID); err != nil {
		roleID = uuid.NewString()
		if _, err := f.db.DB().Exec(`INSERT INTO organization_roles (id, organization_id, name, slug, is_builtin, permissions)
			VALUES ($1, $2, 'Owner', 'owner', TRUE, '{}')`, roleID, f.org); err != nil {
			t.Fatalf("seed role: %v", err)
		}
	}
	_, hash, err := apikey.GenerateMCP(apikey.PrefixMCPAccess) // any 128-bit token: only its digest is stored
	if err != nil {
		t.Fatal(err)
	}
	k, err := f.db.CreateAPIKey(ctx, &database.APIKey{OrganizationID: f.org, CreatedByUserID: f.user, Name: name,
		KeyPrefix: "pulse_sk_test", KeyLast4: "abcd", RoleID: roleID, ScopeAllSites: true, SiteIDs: []string{},
		ExpiresAt: time.Now().Add(30 * 24 * time.Hour)}, hash)
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}
	t.Cleanup(func() { _, _ = f.db.DB().Exec(`DELETE FROM api_keys WHERE id = $1`, k.ID) })
	return k
}

// TestAdminAPIUsageListsEveryKeyAndConnection: every key of every team, revoked ones included, and every connection
// with its client's kind.
//
// MUST FAIL ON: a revoked key left out (a stopped key is part of the team's history); a key's revoked time lost; a
// connection left out or its client's kind not read; a revoked connection left out.
func TestAdminAPIUsageListsEveryKeyAndConnection(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	live := usageKey(t, f, "Grafana")
	gone := usageKey(t, f, "warehouse sync")
	if err := f.db.RevokeAPIKey(ctx, f.org, gone.ID); err != nil {
		t.Fatal(err)
	}
	g, _, _ := f.grant(t, true)

	keys, err := f.db.ListAllAPIKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]*database.APIKey{}
	for _, k := range keys {
		byID[k.ID] = k
	}
	if k := byID[live.ID]; k == nil || k.RevokedAt != nil || k.Name != "Grafana" || k.OrganizationID != f.org {
		t.Errorf("the live key: %+v", k)
	}
	if k := byID[gone.ID]; k == nil || k.RevokedAt == nil {
		t.Errorf("the revoked key must be listed with its revoked time: %+v", k)
	}

	grants, err := f.db.ListAllMCPGrants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found *database.AdminMCPGrant
	for i := range grants {
		if grants[i].ID == g.ID {
			found = &grants[i]
		}
	}
	if found == nil || found.ClientKind == nil || *found.ClientKind != database.MCPClientDCR || found.ClientName != "Weekly report bot" {
		t.Fatalf("the connection: %+v", found)
	}
	if _, err := f.db.RevokeMCPGrant(ctx, "", g.ID, database.MCPRevokedByUser); err != nil {
		t.Fatal(err)
	}
	grants, err = f.db.ListAllMCPGrants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	listed := false
	for _, x := range grants {
		if x.ID == g.ID {
			listed = x.RevokedAt != nil
		}
	}
	if !listed {
		t.Error("a revoked connection must still be listed, with its revoked time")
	}
}

// TestAdminAPIUsageCountsByCredentialEndpointToolAndStatus: the usage trail counted since a moment, by credential,
// route, tool and status, a row before the moment left out.
//
// MUST FAIL ON: statuses merged (the refusal rule could not tell a 429 from a 200); a tool's rows merged with another
// tool's; a key's rows counted on the connection or the other way round; a row older than the window counted.
func TestAdminAPIUsageCountsByCredentialEndpointToolAndStatus(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	k := usageKey(t, f, "Grafana")
	g, _, _ := f.grant(t, true)
	insert := func(u database.APIKeyUsage, n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			if err := f.db.InsertAPIKeyUsage(ctx, &u); err != nil {
				t.Fatal(err)
			}
		}
	}
	stats, breakdown := "get_stats", "get_breakdown"
	insert(database.APIKeyUsage{APIKeyID: &k.ID, OrganizationID: f.org, Endpoint: "/api/public/v1/sites", Status: 200}, 2)
	insert(database.APIKeyUsage{APIKeyID: &k.ID, OrganizationID: f.org, Endpoint: "/mcp", Status: 429, Tool: &stats}, 1)
	insert(database.APIKeyUsage{MCPGrantID: &g.ID, OrganizationID: f.org, Endpoint: "/mcp", Status: 200, Tool: &stats}, 3)
	insert(database.APIKeyUsage{MCPGrantID: &g.ID, OrganizationID: f.org, Endpoint: "/mcp", Status: 429, Tool: &breakdown}, 1)
	if _, err := f.db.DB().Exec(`INSERT INTO api_key_usage (api_key_id, organization_id, endpoint, status, occurred_at)
		VALUES ($1, $2, '/api/public/v1/sites', 200, now() - interval '40 days')`, k.ID, f.org); err != nil {
		t.Fatal(err)
	}

	counts, err := f.db.ListAPIUsageCounts(ctx, time.Now().Add(-30*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		cred, endpoint, tool string
		status, n            int
	}
	got := map[row]bool{}
	for _, c := range counts {
		r := row{endpoint: c.Endpoint, status: c.Status, n: c.Count}
		switch {
		case c.APIKeyID != nil && *c.APIKeyID == k.ID:
			r.cred = "key"
		case c.MCPGrantID != nil && *c.MCPGrantID == g.ID:
			r.cred = "grant"
		default:
			continue // another test's rows
		}
		if c.Tool != nil {
			r.tool = *c.Tool
		}
		got[r] = true
	}
	want := []row{
		{"key", "/api/public/v1/sites", "", 200, 2},
		{"key", "/mcp", "get_stats", 429, 1},
		{"grant", "/mcp", "get_stats", 200, 3},
		{"grant", "/mcp", "get_breakdown", 429, 1},
	}
	if len(got) != len(want) {
		t.Errorf("%d groups for the fixture, want %d: %v", len(got), len(want), got)
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("missing group %+v in %v", w, got)
		}
	}
}

// TestAdminAPIUsageTokenCountsByKindAndState: a connection's unexpired tokens, by kind and by whether a rotation or a
// supersede retired them; an expired token left out; never a hash.
//
// MUST FAIL ON: a rotated refresh token read as not rotated (it would count as live); an expired token counted; a
// connection's tokens counted under another connection.
func TestAdminAPIUsageTokenCountsByKindAndState(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	g, _, rt := f.grant(t, true)
	now := time.Now()
	next, _, _ := mcpPair(t, now)
	if res, err := f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt), f.client, now, next, nil); err != nil || res.Outcome != database.MCPRefreshRotated {
		t.Fatalf("rotate: %+v %v", res, err)
	}
	if _, err := f.db.DB().Exec(`INSERT INTO mcp_tokens (token_hash, grant_id, kind, expires_at)
		VALUES ($1, $2, 'access', now() - interval '1 hour')`, apikey.Hash("pulse_at_long_expired"+uuid.NewString()), g.ID); err != nil {
		t.Fatal(err)
	}

	counts, err := f.db.ListMCPTokenCounts(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, c := range counts {
		if c.GrantID != g.ID {
			continue
		}
		state := c.Kind
		if c.Rotated {
			state += "+rotated"
		}
		if c.Revoked {
			state += "+revoked"
		}
		got[state] += c.Count
	}
	want := map[string]int{"access": 2, "refresh": 1, "refresh+rotated": 1}
	if len(got) != len(want) {
		t.Errorf("token groups %v, want %v", got, want)
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("%s: %d, want %d (all: %v)", k, got[k], n, got)
		}
	}
}

// TestAdminMCPGrantRevokedByOperator: migration 285 lets a connection be revoked with reason 'operator', the read by
// id finds it revoked, a second revoke changes nothing, an unknown id is not found, and the vocabulary still refuses a
// reason nobody added.
//
// MUST FAIL ON: the CHECK refusing 'operator' (every operator revoke would fail); a second revoke overwriting the first
// reason; an unknown id read as a connection; the CHECK dropped instead of widened.
func TestAdminMCPGrantRevokedByOperator(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	g, _, _ := f.grant(t, true)

	r, err := f.db.RevokeMCPGrant(ctx, "", g.ID, database.MCPRevokedByOperator)
	if err != nil || r.RevokedReason == nil || *r.RevokedReason != "operator" || r.RevokedAt == nil {
		t.Fatalf("operator revoke: %+v %v", r, err)
	}
	got, err := f.db.GetMCPGrantByID(ctx, g.ID)
	if err != nil || got.RevokedAt == nil || got.RevokedReason == nil || *got.RevokedReason != "operator" {
		t.Fatalf("read by id: %+v %v", got, err)
	}
	if _, err := f.db.RevokeMCPGrant(ctx, "", g.ID, database.MCPRevokedByUser); err != database.ErrMCPGrantNotFound {
		t.Errorf("second revoke: %v, want not found", err)
	}
	if again, _ := f.db.GetMCPGrantByID(ctx, g.ID); again == nil || *again.RevokedReason != "operator" || !again.RevokedAt.Equal(*got.RevokedAt) {
		t.Errorf("the first revocation must stand: %+v", again)
	}
	if _, err := f.db.GetMCPGrantByID(ctx, uuid.NewString()); err != database.ErrMCPGrantNotFound {
		t.Errorf("unknown id: %v, want not found", err)
	}

	other, _, _ := f.grant(t, false, f.sites[0].ID)
	if _, err := f.db.RevokeMCPGrant(ctx, "", other.ID, "warden"); err == nil {
		t.Error("a reason outside the vocabulary was accepted: the CHECK must still bind")
	}
}
