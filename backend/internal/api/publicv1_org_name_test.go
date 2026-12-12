package api

// PULSE-92 Phase 5 (§3): GET /api/public/v1/me's organization.name, now read
// from Pulse's own `organizations` table. DB-backed; self-skips without
// TEST_DATABASE_URL.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestAPIKeyMeHandler_OrganizationNameIsReadFromPulsesOwnTable(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Named Team", "named-team-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	key := &database.APIKey{
		ID:             "key-org-name",
		OrganizationID: org.ID,
		RoleID:         testRole,
		SiteIDs:        []string{testSiteA},
		ExpiresAt:      time.Now().Add(24 * time.Hour),
	}
	rec := callAuthed(t, publicV1Router(&mockAPIKeyStore{key: key}, "/me", APIKeyMeHandler(db)), "/api/public/v1/me")
	if rec.Code != 200 {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var env publicv1.MeEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Data.Organization.Name == nil || *env.Data.Organization.Name != "Named Team" {
		t.Errorf("organization.name = %v, want \"Named Team\"", env.Data.Organization.Name)
	}
}

// TestAPIKeyMeHandler_OrganizationNameIsNullWhenNotYetCopied pins the OTHER
// half: a key for an org id `organizations` has no row for yet (a brand-new
// team, or one TEAM_WRITES=id's poller has not caught up on within 60s) must
// answer null, never a fabricated or empty-string name.
func TestAPIKeyMeHandler_OrganizationNameIsNullWhenNotYetCopied(t *testing.T) {
	db := dbtesting.OpenDB(t)
	key := &database.APIKey{
		ID:             "key-no-org-row",
		OrganizationID: uuid.New().String(),
		RoleID:         testRole,
		SiteIDs:        []string{testSiteA},
		ExpiresAt:      time.Now().Add(24 * time.Hour),
	}
	rec := callAuthed(t, publicV1Router(&mockAPIKeyStore{key: key}, "/me", APIKeyMeHandler(db)), "/api/public/v1/me")
	if rec.Code != 200 {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var env publicv1.MeEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Data.Organization.Name != nil {
		t.Errorf("organization.name = %q, want nil for an org with no organizations row yet", *env.Data.Organization.Name)
	}
}
