package database_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/plans"
	"github.com/google/uuid"
)

// * The MCP authorization server's storage (migration 192). Every property
// * here lives in SQL — a row lock, a CHECK, a trigger, a cascade — so only a
// * real Postgres can hold it. Threat model:
// * an internal note (T8–T12, T16, T26).

func mcpPair(t *testing.T, now time.Time) (database.MCPTokenPair, string, string) {
	t.Helper()
	at, ah, err := apikey.GenerateMCP(apikey.PrefixMCPAccess)
	if err != nil {
		t.Fatal(err)
	}
	rt, rh, err := apikey.GenerateMCP(apikey.PrefixMCPRefresh)
	if err != nil {
		t.Fatal(err)
	}
	return database.MCPTokenPair{AccessHash: ah, AccessExpiresAt: now.Add(time.Hour),
		RefreshHash: rh, RefreshExpiresAt: now.Add(30 * 24 * time.Hour)}, at, rt
}

type mcpFixture struct {
	db     *database.Client
	org    string
	user   string
	client string
	sites  []*database.Site
}

func newMCPFixture(t *testing.T, sites int) *mcpFixture {
	t.Helper()
	db := dbtesting.OpenDB(t)
	f := &mcpFixture{db: db, org: dbtesting.SeedOrg(t, db), user: uuid.NewString()}
	for i := 0; i < sites; i++ {
		f.sites = append(f.sites, dbtesting.SeedSite(t, db, f.org))
	}
	f.client = "dcr_" + uuid.NewString()
	if err := db.CreateMCPClient(context.Background(), &database.MCPClient{ClientID: f.client, Kind: database.MCPClientDCR,
		ClientName: "Weekly report bot", RedirectURIs: []string{"http://127.0.0.1/cb"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM mcp_grants WHERE organization_id = $1`, f.org)
		_, _ = db.DB().Exec(`DELETE FROM mcp_clients WHERE client_id = $1`, f.client)
		_, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, f.org)
	})
	return f
}

func (f *mcpFixture) grant(t *testing.T, all bool, siteIDs ...string) (*database.MCPGrant, string, string) {
	t.Helper()
	now := time.Now()
	pair, at, rt := mcpPair(t, now)
	if siteIDs == nil {
		siteIDs = []string{}
	}
	g, _, err := f.db.CreateMCPGrant(context.Background(), &database.MCPGrant{
		OrganizationID: f.org, UserID: f.user, ClientID: f.client, ClientName: "Weekly report bot",
		RedirectURI: "http://127.0.0.1:5173/cb", ScopeAllSites: all, SiteIDs: siteIDs,
	}, pair, plans.MaxMCPConnectionsPerMember)
	if err != nil {
		t.Fatal(err)
	}
	return g, at, rt
}

func TestMCPOAuthGrantAndAccessLookup(t *testing.T) {
	f := newMCPFixture(t, 2)
	ctx := context.Background()
	g, at, _ := f.grant(t, false, f.sites[0].ID)

	a, err := f.db.GetMCPAccessToken(ctx, apikey.Hash(at))
	if err != nil || a.Grant.ID != g.ID || a.TokenRevoked || !a.Grant.CanReadSite(f.sites[0].ID) || a.Grant.CanReadSite(f.sites[1].ID) {
		t.Fatalf("access lookup: %+v %v", a, err)
	}
	if a.Grant.LastUsedAt != nil {
		t.Error("a new connection must read as never used")
	}
	if _, err := f.db.GetMCPAccessToken(ctx, apikey.Hash("pulse_at_nope")); err != database.ErrMCPTokenNotFound {
		t.Errorf("unknown token: %v", err)
	}
	if n, _ := f.db.CountLiveMCPGrantsForMember(ctx, f.org, f.user); n != 1 {
		t.Errorf("live grants = %d", n)
	}

	// * Org-scoped revoke: another tenant's id revokes nothing.
	if _, err := f.db.RevokeMCPGrant(ctx, uuid.NewString(), g.ID, database.MCPRevokedByUser); err != database.ErrMCPGrantNotFound {
		t.Errorf("cross-org revoke: %v", err)
	}
	r, err := f.db.RevokeMCPGrant(ctx, f.org, g.ID, database.MCPRevokedByUser)
	if err != nil || r.RevokedReason == nil || *r.RevokedReason != "user" {
		t.Fatalf("revoke: %+v %v", r, err)
	}
	a, _ = f.db.GetMCPAccessToken(ctx, apikey.Hash(at))
	if a.Grant.IsLive(time.Now()) {
		t.Error("a revoked grant's access token still reads as live")
	}
	// * The first revocation's reason sticks.
	if _, err := f.db.RevokeMCPGrant(ctx, f.org, g.ID, database.MCPRevokedByClient); err != database.ErrMCPGrantNotFound {
		t.Errorf("second revoke: %v", err)
	}
}

func TestMCPOAuthRefreshRotatesAndDetectsReuse(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	g, _, rt1 := f.grant(t, true)
	now := time.Now()

	next, _, rt2 := mcpPair(t, now)
	cached := false
	res, err := f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt1), f.client, now, next, func(*database.MCPGrant) { cached = true })
	if err != nil || res.Outcome != database.MCPRefreshRotated || !cached {
		t.Fatalf("rotate: %+v %v cached=%v", res, err, cached)
	}

	// * Another client presenting the token: refused, nothing revoked.
	res, _ = f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt2), "someone-else", now, next, nil)
	if res.Outcome != database.MCPRefreshInvalid {
		t.Errorf("foreign client: %v", res.Outcome)
	}

	// * The retired token again within 30 s, successor unused: a retry.
	res, _ = f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt1), f.client, now.Add(5*time.Second), next, nil)
	if res.Outcome != database.MCPRefreshRetry || string(res.Successor) != string(apikey.Hash(rt2)) {
		t.Fatalf("retry: %+v", res)
	}
	// * …and after 31 s: reuse, and the connection is revoked.
	res, _ = f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt1), f.client, now.Add(31*time.Second), next, nil)
	if res.Outcome != database.MCPRefreshReuse {
		t.Fatalf("late replay: %v", res.Outcome)
	}
	var reason string
	_ = f.db.DB().QueryRow(`SELECT revoked_reason FROM mcp_grants WHERE id = $1`, g.ID).Scan(&reason)
	if reason != "refresh_reuse" {
		t.Errorf("grant not revoked on reuse: %q", reason)
	}
	// * The rotated token dies with the grant.
	res, _ = f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt2), f.client, now, next, nil)
	if res.Outcome != database.MCPRefreshInvalid {
		t.Errorf("successor after revoke: %v", res.Outcome)
	}
}

func TestMCPOAuthRefreshReuseAfterSuccessorWasUsed(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	_, _, rt1 := f.grant(t, true)
	now := time.Now()
	n2, _, rt2 := mcpPair(t, now)
	n3, _, _ := mcpPair(t, now)
	if r, _ := f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt1), f.client, now, n2, nil); r.Outcome != database.MCPRefreshRotated {
		t.Fatal(r.Outcome)
	}
	if r, _ := f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt2), f.client, now.Add(time.Second), n3, nil); r.Outcome != database.MCPRefreshRotated {
		t.Fatal(r.Outcome)
	}
	// * Inside the window, but the successor has moved on: theft, not a retry.
	if r, _ := f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt1), f.client, now.Add(2*time.Second), n3, nil); r.Outcome != database.MCPRefreshReuse {
		t.Errorf("replay after successor used: %v", r.Outcome)
	}
}

// * T9a: two concurrent refreshes with one token serialise on the row lock —
// * exactly one rotates and the other is answered as a retry, so the client
// * keeps a usable connection whichever response it keeps.
func TestMCPOAuthConcurrentRefreshSerialises(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	g, _, rt1 := f.grant(t, true)
	now := time.Now()

	var wg sync.WaitGroup
	outcomes := make([]database.MCPRefreshOutcome, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		next, _, _ := mcpPair(t, now)
		wg.Add(1)
		go func(i int, next database.MCPTokenPair) {
			defer wg.Done()
			r, err := f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt1), f.client, time.Now(), next,
				func(*database.MCPGrant) { time.Sleep(200 * time.Millisecond) })
			errs[i] = err
			if r != nil {
				outcomes[i] = r.Outcome
			}
		}(i, next)
	}
	wg.Wait()
	rotated, retried := 0, 0
	for i, o := range outcomes {
		if errs[i] != nil {
			t.Fatalf("refresh %d: %v", i, errs[i])
		}
		switch o {
		case database.MCPRefreshRotated:
			rotated++
		case database.MCPRefreshRetry:
			retried++
		}
	}
	if rotated != 1 || retried != 1 {
		t.Fatalf("outcomes = %v, want one rotation and one retry", outcomes)
	}
	var revoked *time.Time
	_ = f.db.DB().QueryRow(`SELECT revoked_at FROM mcp_grants WHERE id = $1`, g.ID).Scan(&revoked)
	if revoked != nil {
		t.Error("a concurrent refresh revoked the connection")
	}
}

// * The retry path when the encrypted retry cache is gone: the unused
// * successor pair is retired and a new one issued; presenting the retired
// * successor afterwards is reuse.
func TestMCPOAuthSupersedeRetiresTheUnusedSuccessor(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	_, _, rt1 := f.grant(t, true)
	now := time.Now()
	n2, at2, rt2 := mcpPair(t, now)
	n3, at3, rt3 := mcpPair(t, now)
	if r, _ := f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt1), f.client, now, n2, nil); r.Outcome != database.MCPRefreshRotated {
		t.Fatal(r.Outcome)
	}
	ok, err := f.db.SupersedeMCPRefreshSuccessor(ctx, apikey.Hash(rt1), now.Add(3*time.Second), n3)
	if err != nil || !ok {
		t.Fatalf("supersede: %v %v", ok, err)
	}
	if a, _ := f.db.GetMCPAccessToken(ctx, apikey.Hash(at2)); !a.TokenRevoked {
		t.Error("the superseded access token still works")
	}
	if a, _ := f.db.GetMCPAccessToken(ctx, apikey.Hash(at3)); a.TokenRevoked {
		t.Error("the new access token is revoked")
	}
	// * A retry again inside the window finds the NEW successor.
	if r, _ := f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt1), f.client, now.Add(4*time.Second), n3, nil); r.Outcome != database.MCPRefreshRetry || string(r.Successor) != string(apikey.Hash(rt3)) {
		t.Errorf("retry after supersede: %+v", r)
	}
	// * Outside the window supersede refuses.
	n4, _, _ := mcpPair(t, now)
	if ok, _ := f.db.SupersedeMCPRefreshSuccessor(ctx, apikey.Hash(rt1), now.Add(40*time.Second), n4); ok {
		t.Error("supersede outside the window")
	}
	// * The superseded successor presented later: reuse, connection revoked.
	if r, _ := f.db.RotateMCPRefreshToken(ctx, apikey.Hash(rt2), f.client, now.Add(5*time.Second), n4, nil); r.Outcome != database.MCPRefreshReuse {
		t.Errorf("superseded successor: %v", r.Outcome)
	}
}

func TestMCPOAuthReconnectReplacesThePriorGrant(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	g1, _, _ := f.grant(t, true)
	now := time.Now()
	pair, _, _ := mcpPair(t, now)
	g2, replaced, err := f.db.CreateMCPGrant(ctx, &database.MCPGrant{OrganizationID: f.org, UserID: f.user, ClientID: f.client,
		ClientName: "Weekly report bot", RedirectURI: "http://127.0.0.1/cb", ScopeAllSites: true, SiteIDs: []string{}}, pair, plans.MaxMCPConnectionsPerMember)
	if err != nil || len(replaced) != 1 || replaced[0] != g1.ID || g2.ID == g1.ID {
		t.Fatalf("reconnect: %v %v", replaced, err)
	}
	if n, _ := f.db.CountLiveMCPGrantsForMember(ctx, f.org, f.user); n != 1 {
		t.Errorf("a reconnection took a second slot: %d live", n)
	}
}

// * The sites-delete trigger: a deleted site leaves every grant naming it; a
// * list emptied that way revokes the grant and writes an audit row.
func TestMCPOAuthDeletedSiteLeavesGrants(t *testing.T) {
	f := newMCPFixture(t, 2)
	g, _, _ := f.grant(t, false, f.sites[0].ID, f.sites[1].ID)
	all, _, _ := func() (*database.MCPGrant, string, string) {
		// * an all-sites grant from another user is untouched
		f.user = uuid.NewString()
		return f.grant(t, true)
	}()

	if _, err := f.db.DB().Exec(`DELETE FROM sites WHERE id = $1`, f.sites[0].ID); err != nil {
		t.Fatal(err)
	}
	var left []byte
	var revoked *time.Time
	_ = f.db.DB().QueryRow(`SELECT array_to_string(site_ids, ','), revoked_at FROM mcp_grants WHERE id = $1`, g.ID).Scan(&left, &revoked)
	if string(left) != f.sites[1].ID || revoked != nil {
		t.Fatalf("after first delete: %s %v", left, revoked)
	}
	if _, err := f.db.DB().Exec(`DELETE FROM sites WHERE id = $1`, f.sites[1].ID); err != nil {
		t.Fatal(err)
	}
	var reason *string
	_ = f.db.DB().QueryRow(`SELECT revoked_reason FROM mcp_grants WHERE id = $1`, g.ID).Scan(&reason)
	if reason == nil || *reason != "sites_deleted" {
		t.Fatalf("emptied grant not revoked: %v", reason)
	}
	var audits int
	_ = f.db.DB().QueryRow(`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action = 'mcp_connection_revoked'
		AND payload->>'connection_id' = $2 AND payload->>'reason' = 'sites_deleted'`, f.org, g.ID).Scan(&audits)
	if audits != 1 {
		t.Errorf("audit rows = %d", audits)
	}
	var allRevoked *time.Time
	_ = f.db.DB().QueryRow(`SELECT revoked_at FROM mcp_grants WHERE id = $1`, all.ID).Scan(&allRevoked)
	if allRevoked != nil {
		t.Error("an all-sites grant was revoked by a site delete")
	}
}

func TestMCPOAuthUsageRowCarriesExactlyOneCredential(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	g, _, _ := f.grant(t, true)
	tool := "get_stats"
	if err := f.db.InsertAPIKeyUsage(ctx, &database.APIKeyUsage{MCPGrantID: &g.ID, OrganizationID: f.org,
		Endpoint: "/mcp", Status: 200, Tool: &tool}); err != nil {
		t.Fatalf("grant usage row: %v", err)
	}
	if err := f.db.InsertAPIKeyUsage(ctx, &database.APIKeyUsage{OrganizationID: f.org, Endpoint: "/mcp", Status: 200}); err == nil {
		t.Error("a usage row with no credential was accepted")
	}
	// * Erasing the user takes the connection's usage rows with it.
	if n, err := f.db.DeleteMCPGrantsByUserID(ctx, f.user); err != nil || n != 1 {
		t.Fatalf("erase: %d %v", n, err)
	}
	var rows int
	_ = f.db.DB().QueryRow(`SELECT COUNT(*) FROM api_key_usage WHERE mcp_grant_id = $1`, g.ID).Scan(&rows)
	if rows != 0 {
		t.Errorf("usage rows survived erasure: %d", rows)
	}
}

func TestMCPOAuthMemberRemovalRevokesOnlyThatMember(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	mine, _, _ := f.grant(t, true)
	me := f.user
	f.user = uuid.NewString()
	theirs, _, _ := f.grant(t, true)

	got, err := f.db.RevokeMCPGrantsForMember(ctx, f.org, me, database.MCPRevokedMemberRemoved)
	if err != nil || len(got) != 1 || got[0].ID != mine.ID {
		t.Fatalf("member revoke: %v %v", got, err)
	}
	var revoked *time.Time
	_ = f.db.DB().QueryRow(`SELECT revoked_at FROM mcp_grants WHERE id = $1`, theirs.ID).Scan(&revoked)
	if revoked != nil {
		t.Error("another member's connection was revoked")
	}
	if n, err := f.db.DeleteMCPGrantsByOrganizationID(ctx, f.org); err != nil || n != 2 {
		t.Errorf("org delete: %d %v", n, err)
	}
}

func TestMCPOAuthPurgeKeepsWhatStillMatters(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	g, at, rt := f.grant(t, true)
	_, _ = f.db.DB().Exec(`UPDATE mcp_tokens SET expires_at = NOW() - INTERVAL '2 days' WHERE token_hash = $1`, apikey.Hash(at))
	stale := "dcr_" + uuid.NewString()
	_ = f.db.CreateMCPClient(ctx, &database.MCPClient{ClientID: stale, Kind: database.MCPClientDCR, ClientName: "x", RedirectURIs: []string{"https://x.example/cb"}})
	_, _ = f.db.DB().Exec(`UPDATE mcp_clients SET created_at = NOW() - INTERVAL '31 days' WHERE client_id IN ($1, $2)`, stale, f.client)

	if _, err := f.db.PurgeMCPExpired(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.GetMCPAccessToken(ctx, apikey.Hash(at)); err != database.ErrMCPTokenNotFound {
		t.Error("a long-expired access token survived")
	}
	if _, _, err := f.db.GetMCPGrantByTokenHash(ctx, apikey.Hash(rt)); err != nil {
		t.Error("a live refresh token was purged")
	}
	if _, err := f.db.GetMCPClient(ctx, stale); err != database.ErrMCPClientNotFound {
		t.Error("an unused 31-day-old DCR registration survived")
	}
	if _, err := f.db.GetMCPClient(ctx, f.client); err != nil {
		t.Error("a DCR client with a connection was purged")
	}
	_ = g
}

// * Two tabs approved at once: two codes, redeemed concurrently. Exactly one
// * connection may stay live (the rest are 'replaced'), and no redemption may
// * fail. Without CreateMCPGrant's advisory lock the unique index makes the
// * losers ERROR; without both, two grants stay live (M3 review, 24-09-2026).
func TestMCPOAuthConcurrentRedemptionsLeaveOneLiveGrant(t *testing.T) {
	f := newMCPFixture(t, 1)
	const n = 8
	pairs := make([]database.MCPTokenPair, n)
	for i := range pairs {
		pairs[i], _, _ = mcpPair(t, time.Now())
	}
	start := make(chan struct{})
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(p database.MCPTokenPair) {
			defer wg.Done()
			<-start
			_, _, err := f.db.CreateMCPGrant(context.Background(), &database.MCPGrant{
				OrganizationID: f.org, UserID: f.user, ClientID: f.client, ClientName: "Weekly report bot",
				RedirectURI: "http://127.0.0.1:5173/cb", ScopeAllSites: true, SiteIDs: []string{},
			}, p, plans.MaxMCPConnectionsPerMember)
			errs <- err
		}(pairs[i])
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("a concurrent redemption failed: %v", err)
		}
	}
	var live, replaced int
	if err := f.db.DB().QueryRow(`SELECT count(*) FILTER (WHERE revoked_at IS NULL),
		count(*) FILTER (WHERE revoked_reason = 'replaced') FROM mcp_grants WHERE organization_id = $1`, f.org).
		Scan(&live, &replaced); err != nil {
		t.Fatal(err)
	}
	if live != 1 || replaced != n-1 {
		t.Errorf("live=%d replaced=%d, want 1 and %d", live, replaced, n-1)
	}
}

// * The invariant under the lock: a second live grant for the same person,
// * app and organisation cannot be written by any path.
func TestMCPOAuthOneLiveGrantPerUserAndClient(t *testing.T) {
	f := newMCPFixture(t, 0)
	g, _, _ := f.grant(t, true)
	_, err := f.db.DB().Exec(`INSERT INTO mcp_grants (organization_id, user_id, client_id, client_name, client_verified,
		redirect_uri, scope_all_sites, site_ids, expires_at) VALUES ($1, $2, $3, 'x', false, 'http://127.0.0.1/cb', true, '{}', NOW() + INTERVAL '1 day')`,
		f.org, f.user, f.client)
	if err == nil || !strings.Contains(err.Error(), "uq_mcp_grants_live_per_user_client") {
		t.Errorf("a second live grant was written (err=%v)", err)
	}
	_ = g
}

// * A connection leaves 90 days after it was revoked OR lapsed — not before,
// * and never while it is live.
func TestMCPOAuthPurgeRemovesOnlyOldConnections(t *testing.T) {
	f := newMCPFixture(t, 0)
	ctx := context.Background()
	mk := func(revokedDaysAgo, expiresInDays int) string {
		var id string
		revoked := sql.NullTime{}
		reason := sql.NullString{}
		if revokedDaysAgo >= 0 {
			revoked = sql.NullTime{Time: time.Now().Add(-time.Duration(revokedDaysAgo) * 24 * time.Hour), Valid: true}
			reason = sql.NullString{String: "user", Valid: true}
		}
		if err := f.db.DB().QueryRow(`INSERT INTO mcp_grants (organization_id, user_id, client_id, client_name, client_verified,
			redirect_uri, scope_all_sites, site_ids, expires_at, revoked_at, revoked_reason)
			VALUES ($1, $2, $3, 'x', false, 'http://127.0.0.1/cb', true, '{}', NOW() + make_interval(days => $4), $5, $6)
			RETURNING id`, f.org, uuid.NewString(), f.client, expiresInDays, revoked, reason).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	oldRevoked, newRevoked := mk(91, 30), mk(10, 30)
	oldLapsed, newLapsed, live := mk(-1, -91), mk(-1, -10), mk(-1, 30)
	if _, err := f.db.PurgeMCPExpired(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	exists := func(id string) bool {
		var ok bool
		_ = f.db.DB().QueryRow(`SELECT EXISTS (SELECT 1 FROM mcp_grants WHERE id = $1)`, id).Scan(&ok)
		return ok
	}
	for id, want := range map[string]bool{oldRevoked: false, newRevoked: true, oldLapsed: false, newLapsed: true, live: true} {
		if exists(id) != want {
			t.Errorf("grant %s: exists=%v, want %v", id, !want, want)
		}
	}
}

// * The daily purge must be able to use idx_mcp_grants_purge. With sequential
// * scans disabled, a predicate the index cannot serve still plans a Seq Scan
// * (at a huge cost), so the index name in the plan is the proof.
func TestMCPOAuthPurgeUsesItsIndex(t *testing.T) {
	db := dbtesting.OpenDB(t)
	tx, err := db.DB().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(`EXPLAIN `+database.PurgeMCPGrantsQuery, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		_ = rows.Scan(&line)
		plan.WriteString(line + "\n")
	}
	if !strings.Contains(plan.String(), "idx_mcp_grants_purge") {
		t.Errorf("the grant purge cannot use its index:\n%s", plan.String())
	}
}

// * Migrations 193 and 194 each scan api_key_usage, which every public-API and
// * /mcp call writes. Run as the first statements of their own transaction they
// * must take a lock that lets reads through — never ACCESS EXCLUSIVE, which is
// * what they ran under while they sat in 192 (M3 review, 24-09-2026). Each file
// * is run for real, inside a transaction, and pg_locks is read before commit.
func TestMCPOAuthUsageMigrationsScanUnderWeakLocks(t *testing.T) {
	db := dbtesting.OpenDB(t)
	read := func(name string) string {
		b, err := os.ReadFile("../../migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	held := func(tx *sql.Tx) map[string]bool {
		rows, err := tx.Query(`SELECT mode FROM pg_locks WHERE pid = pg_backend_pid() AND relation = 'api_key_usage'::regclass`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		m := map[string]bool{}
		for rows.Next() {
			var mode string
			_ = rows.Scan(&mode)
			m[mode] = true
		}
		return m
	}
	runIn := func(file, want string) {
		t.Helper()
		tx, err := db.DB().Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.Exec(read(file)); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		modes := held(tx)
		if modes["AccessExclusiveLock"] || !modes[want] {
			t.Errorf("%s holds %v on api_key_usage, want %s and never AccessExclusiveLock", file, modes, want)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		_, _ = db.DB().Exec(`RESET lock_timeout`)
	}
	// * 193 has real work only on constraints that are NOT VALID: re-arm them.
	if _, err := db.DB().Exec(`
		ALTER TABLE api_key_usage DROP CONSTRAINT api_key_usage_one_credential;
		ALTER TABLE api_key_usage ADD CONSTRAINT api_key_usage_one_credential CHECK (num_nonnulls(api_key_id, mcp_grant_id) = 1) NOT VALID;
		ALTER TABLE api_key_usage DROP CONSTRAINT api_key_usage_mcp_grant_fk;
		ALTER TABLE api_key_usage ADD CONSTRAINT api_key_usage_mcp_grant_fk FOREIGN KEY (mcp_grant_id) REFERENCES mcp_grants (id) ON DELETE CASCADE NOT VALID;`); err != nil {
		t.Fatal(err)
	}
	runIn("193_mcp_oauth_validate.sql", "ShareUpdateExclusiveLock")
	var unvalidated int
	_ = db.DB().QueryRow(`SELECT count(*) FROM pg_constraint WHERE conrelid = 'api_key_usage'::regclass AND NOT convalidated`).Scan(&unvalidated)
	if unvalidated != 0 {
		t.Errorf("%d api_key_usage constraints still NOT VALID after 193", unvalidated)
	}
	// * 194 builds only when the index is missing.
	if _, err := db.DB().Exec(`DROP INDEX IF EXISTS idx_api_key_usage_grant`); err != nil {
		t.Fatal(err)
	}
	runIn("194_mcp_oauth_usage_index.sql", "ShareLock")
}

// * addClient registers one more DCR app for a test that needs several.
func (f *mcpFixture) addClient(t *testing.T, id string) string {
	t.Helper()
	if err := f.db.CreateMCPClient(context.Background(), &database.MCPClient{ClientID: id, Kind: database.MCPClientDCR,
		ClientName: "App " + id, RedirectURIs: []string{"http://127.0.0.1/cb"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.db.DB().Exec(`DELETE FROM mcp_grants WHERE client_id = $1`, id)
		_, _ = f.db.DB().Exec(`DELETE FROM mcp_clients WHERE client_id = $1`, id)
	})
	return id
}

// * PULSE-52: one person holds at most plans.MaxMCPConnectionsPerMember live
// * connections in an organisation, counted after a same-app replacement. A
// * lapsed connection does not count, and another person has their own bound.
func TestMCPOAuthGrantBoundIsPerPerson(t *testing.T) {
	f := newMCPFixture(t, 1)
	ctx := context.Background()
	max := plans.MaxMCPConnectionsPerMember
	create := func(user, client string) error {
		t.Helper()
		pair, _, _ := mcpPair(t, time.Now())
		_, _, err := f.db.CreateMCPGrant(ctx, &database.MCPGrant{OrganizationID: f.org, UserID: user, ClientID: client,
			ClientName: "App " + client, RedirectURI: "http://127.0.0.1/cb", ScopeAllSites: true, SiteIDs: []string{}}, pair, max)
		return err
	}
	sfx := uuid.NewString()[:8]
	name := func(s string) string { return "dcr_bound_" + s + "_" + sfx }
	for i := 0; i <= max; i++ {
		f.addClient(t, name(fmt.Sprint(i)))
	}
	f.addClient(t, name("over"))
	for i := 0; i < max; i++ {
		if err := create(f.user, name(fmt.Sprint(i))); err != nil {
			t.Fatalf("connection %d: %v", i+1, err)
		}
	}
	if err := create(f.user, name("over")); !errors.Is(err, database.ErrMCPConnectionLimit) {
		t.Fatalf("connection %d: %v, want ErrMCPConnectionLimit", max+1, err)
	}
	var written int
	_ = f.db.DB().QueryRow(`SELECT count(*) FROM mcp_grants WHERE client_id = $1`, name("over")).Scan(&written)
	if written != 0 {
		t.Errorf("a refused connection left %d rows", written)
	}
	// * reconnecting an app already held replaces it: allowed at the bound
	if err := create(f.user, name("0")); err != nil {
		t.Errorf("a reconnection at the bound was refused: %v", err)
	}
	if n, _ := f.db.CountLiveMCPGrantsForMember(ctx, f.org, f.user); n != max {
		t.Errorf("live = %d, want %d", n, max)
	}
	// * another person in the same organisation has their own bound
	if err := create(uuid.NewString(), name("0")); err != nil {
		t.Errorf("another person was refused: %v", err)
	}
	// * a lapsed connection frees its slot
	_, _ = f.db.DB().Exec(`UPDATE mcp_grants SET expires_at = NOW() - INTERVAL '1 minute'
		WHERE organization_id = $1 AND user_id = $2 AND client_id = $3`, f.org, f.user, name("1"))
	if err := create(f.user, name("over")); err != nil {
		t.Errorf("a lapsed connection still counted: %v", err)
	}
}

// * The bound holds when DIFFERENT apps are redeemed at once. Under a lock
// * per person-and-app, each transaction counts the others' uncommitted
// * grants as absent and all of them pass; the lock is per person (PULSE-52).
func TestMCPOAuthConcurrentRedemptionsKeepThePersonBound(t *testing.T) {
	f := newMCPFixture(t, 1)
	max := plans.MaxMCPConnectionsPerMember
	const n = 12
	pairs := make([]database.MCPTokenPair, n)
	clients := make([]string, n)
	sfx := uuid.NewString()[:8]
	for i := range pairs {
		pairs[i], _, _ = mcpPair(t, time.Now())
		clients[i] = f.addClient(t, fmt.Sprintf("dcr_race_%d_%s", i, sfx))
	}
	start := make(chan struct{})
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, _, err := f.db.CreateMCPGrant(context.Background(), &database.MCPGrant{
				OrganizationID: f.org, UserID: f.user, ClientID: clients[i], ClientName: "Race",
				RedirectURI: "http://127.0.0.1/cb", ScopeAllSites: true, SiteIDs: []string{},
			}, pairs[i], max)
			errs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	refused := 0
	for err := range errs {
		switch {
		case errors.Is(err, database.ErrMCPConnectionLimit):
			refused++
		case err != nil:
			t.Errorf("a concurrent redemption failed: %v", err)
		}
	}
	live, _ := f.db.CountLiveMCPGrantsForMember(context.Background(), f.org, f.user)
	if live != max || refused != n-max {
		t.Errorf("live=%d refused=%d, want %d and %d", live, refused, max, n-max)
	}
}
