package database_test

// PULSE-92 Phase 5 (§5): the invite-link DB layer, ported from ciphera-id's
// AcceptInviteLink transaction (same SERIALIZABLE + FOR UPDATE shape) onto
// Pulse's role_id schema. DB-backed; self-skips without TEST_DATABASE_URL.
//
// 🔑 THE ONE TEST CIPHERA ID NEVER HAD (build spec §5, §9): all ten of
// id-backend's own invite-link tests run against a nil *database.Client and
// only exercise the pre-DB auth/validation branches — none of them proves the
// AcceptInviteLink transaction's own race-safety claim. This file's
// TestAcceptInviteLink_ConcurrentAcceptsOnMaxUsesOne is that missing test.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func inviteHMACKey() []byte { return []byte("0123456789abcdef0123456789abcdef")[:32] }
func inviteEncKey() []byte  { return []byte("fedcba9876543210fedcba9876543210")[:32] }

func cleanupInviteLink(t *testing.T, db *database.Client, id string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_invite_links WHERE id = $1`, id)
	})
}

func seedInviteLink(t *testing.T, db *database.Client, orgID, role string, maxUses *int) (rawCode string, link *database.InviteLink) {
	t.Helper()
	code, err := database.GenerateInviteCode()
	if err != nil {
		t.Fatalf("GenerateInviteCode: %v", err)
	}
	creator := uuid.New().String()
	l := &database.InviteLink{
		OrganizationID: orgID,
		Name:           "Test invite",
		Role:           role,
		MaxUses:        maxUses,
		ExpiresAt:      time.Now().Add(24 * time.Hour),
		CreatedBy:      &creator,
	}
	if err := db.CreateInviteLink(context.Background(), l, code, inviteHMACKey(), inviteEncKey()); err != nil {
		t.Fatalf("CreateInviteLink: %v", err)
	}
	cleanupInviteLink(t, db, l.ID)
	return code, l
}

// ── GenerateInviteCode ───────────────────────────────────────────────────────

func TestGenerateInviteCode_LengthAndAlphabet(t *testing.T) {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	code, err := database.GenerateInviteCode()
	if err != nil {
		t.Fatalf("GenerateInviteCode: %v", err)
	}
	if len(code) != 12 {
		t.Errorf("len(code) = %d, want 12", len(code))
	}
	for i, ch := range code {
		if !containsRune(alphabet, ch) {
			t.Errorf("code[%d] = %q is not a base62 character", i, ch)
		}
	}
}

func containsRune(s string, r rune) bool {
	for _, c := range s {
		if c == r {
			return true
		}
	}
	return false
}

func TestGenerateInviteCode_Uniqueness(t *testing.T) {
	a, err := database.GenerateInviteCode()
	if err != nil {
		t.Fatalf("first GenerateInviteCode: %v", err)
	}
	b, err := database.GenerateInviteCode()
	if err != nil {
		t.Fatalf("second GenerateInviteCode: %v", err)
	}
	if a == b {
		t.Errorf("two consecutive codes are identical (%q) — PRNG failure?", a)
	}
}

// ── CreateInviteLink / CountActiveInviteLinks ───────────────────────────────

func TestCreateInviteLink_PersistsAndHidesTheRawCode(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)

	_, link := seedInviteLink(t, db, org, "member", nil)

	if link.ID == "" || !link.IsActive || link.CreatedAt.IsZero() {
		t.Fatalf("link not fully populated after create: %+v", link)
	}

	var codeHash, codeEncrypted string
	if err := db.DB().QueryRow(
		`SELECT code_hash, code_encrypted FROM organization_invite_links WHERE id = $1`, link.ID,
	).Scan(&codeHash, &codeEncrypted); err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	if codeHash == "" || codeEncrypted == "" {
		t.Fatalf("code_hash and code_encrypted must both be set, got hash=%q encrypted=%q", codeHash, codeEncrypted)
	}
}

func TestCountActiveInviteLinks_CountsOnlyActiveLinksForThatOrg(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgA := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, orgA)
	orgB := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, orgB)

	_, l1 := seedInviteLink(t, db, orgA, "member", nil)
	_, l2 := seedInviteLink(t, db, orgA, "admin", nil)
	seedInviteLink(t, db, orgB, "member", nil) // a different org — must not count

	if n, err := db.CountActiveInviteLinks(ctx, orgA); err != nil || n != 2 {
		t.Fatalf("CountActiveInviteLinks(orgA) = (%d, %v), want (2, nil)", n, err)
	}

	if err := db.RevokeInviteLink(ctx, l1.ID, orgA); err != nil {
		t.Fatalf("revoke l1: %v", err)
	}
	if n, err := db.CountActiveInviteLinks(ctx, orgA); err != nil || n != 1 {
		t.Fatalf("after revoking one: CountActiveInviteLinks(orgA) = (%d, %v), want (1, nil)", n, err)
	}
	_ = l2
}

// ── GetInviteLinkByCode (public preview lookup) ─────────────────────────────

func TestGetInviteLinkByCode_UnknownCodeIsNotFound(t *testing.T) {
	db := dbtesting.OpenDB(t)
	if _, err := db.GetInviteLinkByCode(context.Background(), "NOSUCHCODE12", inviteHMACKey()); !errors.Is(err, database.ErrInviteLinkNotFound) {
		t.Fatalf("err = %v, want database.ErrInviteLinkNotFound", err)
	}
}

func TestGetInviteLinkByCode_WrongKeyIsAlsoNotFound(t *testing.T) {
	// The lookup hashes with the GIVEN key; a code stored under one key is
	// simply unfindable under another — there is no fallback, by design.
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	rawCode, _ := seedInviteLink(t, db, org, "member", nil)

	wrongKey := []byte("zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz")
	if _, err := db.GetInviteLinkByCode(context.Background(), rawCode, wrongKey); !errors.Is(err, database.ErrInviteLinkNotFound) {
		t.Fatalf("err = %v, want database.ErrInviteLinkNotFound", err)
	}
}

func TestGetInviteLinkByCode_FoundLinkCarriesTheOrganizationName(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	rawCode, link := seedInviteLink(t, db, org, "member", nil)

	found, err := db.GetInviteLinkByCode(context.Background(), rawCode, inviteHMACKey())
	if err != nil {
		t.Fatalf("GetInviteLinkByCode: %v", err)
	}
	if found.ID != link.ID {
		t.Errorf("ID = %q, want %q", found.ID, link.ID)
	}
	if found.OrganizationName != "Test Org" {
		t.Errorf("OrganizationName = %q, want %q", found.OrganizationName, "Test Org")
	}
}

// TestGetInviteLinkByCode_ExcludesADeletedOrganization pins migration 198's
// foreign key (organization_invite_links.organization_id → organizations(id)
// ON DELETE CASCADE, unchanged since Phase 5): deleting the team's row takes
// its invite links with it, so the code simply stops resolving — no
// separate tombstone filter needed (PULSE-94 Phase 7 deleted the tombstone
// this test used to write against).
func TestGetInviteLinkByCode_ExcludesADeletedOrganization(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	rawCode, _ := seedInviteLink(t, db, org, "member", nil)

	if _, err := db.DeleteOrganizationRow(ctx, org); err != nil {
		t.Fatalf("delete organization row: %v", err)
	}

	if _, err := db.GetInviteLinkByCode(ctx, rawCode, inviteHMACKey()); !errors.Is(err, database.ErrInviteLinkNotFound) {
		t.Fatalf("err = %v, want database.ErrInviteLinkNotFound for a deleted organization's link", err)
	}
}

// ── ListActiveInviteLinks ────────────────────────────────────────────────────

func TestListActiveInviteLinks_DecryptsTheCodeAndExcludesRevoked(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)

	rawCode, active := seedInviteLink(t, db, org, "member", nil)
	_, revoked := seedInviteLink(t, db, org, "admin", nil)
	if err := db.RevokeInviteLink(ctx, revoked.ID, org); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	links, decryptErrs := db.ListActiveInviteLinks(ctx, org, inviteEncKey())
	if len(decryptErrs) != 0 {
		t.Fatalf("decrypt errors = %v, want none", decryptErrs)
	}
	if len(links) != 1 {
		t.Fatalf("len(links) = %d, want 1 (the revoked link must be excluded)", len(links))
	}
	if links[0].ID != active.ID {
		t.Fatalf("listed link id = %q, want %q", links[0].ID, active.ID)
	}
	if links[0].Code != rawCode {
		t.Fatalf("decrypted code = %q, want %q", links[0].Code, rawCode)
	}
}

func TestListActiveInviteLinks_WrongKeyReportsADecryptErrorNotGarbage(t *testing.T) {
	// The build spec's map names ciphera-id's own Decrypt as a risk: it
	// returns tampered/wrong-key ciphertext UNCHANGED instead of failing,
	// which would surface as a garbage "code". This pins the opposite: a
	// list read under the wrong key reports the failure and leaves Code
	// empty, never a decoy value that looks like a real code.
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	seedInviteLink(t, db, org, "member", nil)

	wrongKey := []byte("zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz")
	links, decryptErrs := db.ListActiveInviteLinks(context.Background(), org, wrongKey)
	if len(decryptErrs) != 1 {
		t.Fatalf("decrypt errors = %d, want 1", len(decryptErrs))
	}
	if len(links) != 1 {
		t.Fatalf("len(links) = %d, want 1 (the row is still listed)", len(links))
	}
	if links[0].Code != "" {
		t.Errorf("Code = %q, want empty on a decrypt failure, never garbage", links[0].Code)
	}
}

// ── RevokeInviteLink ─────────────────────────────────────────────────────────

func TestRevokeInviteLink_StampsRevokedAtAndIsIdempotentlyNotFoundAfter(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	_, link := seedInviteLink(t, db, org, "member", nil)

	if err := db.RevokeInviteLink(ctx, link.ID, org); err != nil {
		t.Fatalf("first revoke: %v", err)
	}

	var isActive bool
	var revokedAt *time.Time
	if err := db.DB().QueryRow(
		`SELECT is_active, revoked_at FROM organization_invite_links WHERE id = $1`, link.ID,
	).Scan(&isActive, &revokedAt); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if isActive || revokedAt == nil {
		t.Fatalf("is_active=%v revoked_at=%v, want (false, non-nil)", isActive, revokedAt)
	}

	if err := db.RevokeInviteLink(ctx, link.ID, org); !errors.Is(err, database.ErrInviteLinkNotFound) {
		t.Fatalf("second revoke err = %v, want database.ErrInviteLinkNotFound (already revoked)", err)
	}
}

func TestRevokeInviteLink_ScopedToTheOwningOrganization(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgA := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, orgA)
	orgB := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, orgB)
	_, link := seedInviteLink(t, db, orgA, "member", nil)

	if err := db.RevokeInviteLink(ctx, link.ID, orgB); !errors.Is(err, database.ErrInviteLinkNotFound) {
		t.Fatalf("revoking orgA's link scoped to orgB: err = %v, want database.ErrInviteLinkNotFound", err)
	}
}

// ── UpdateInviteLink ─────────────────────────────────────────────────────────

func TestUpdateInviteLink_PartialUpdateLeavesUntouchedFieldsAlone(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	_, link := seedInviteLink(t, db, org, "member", nil)
	originalExpiry := link.ExpiresAt

	newMax := 5
	updated, err := db.UpdateInviteLink(ctx, link.ID, org, database.UpdateInviteLinkParams{
		MaxUses: &newMax, UpdateMaxUses: true,
	})
	if err != nil {
		t.Fatalf("UpdateInviteLink: %v", err)
	}
	if updated.MaxUses == nil || *updated.MaxUses != 5 {
		t.Errorf("MaxUses = %v, want 5", updated.MaxUses)
	}
	if updated.Name != link.Name {
		t.Errorf("Name changed to %q, want unchanged %q", updated.Name, link.Name)
	}
	if !updated.ExpiresAt.Equal(originalExpiry) {
		t.Errorf("ExpiresAt changed to %v, want unchanged %v", updated.ExpiresAt, originalExpiry)
	}
}

func TestUpdateInviteLink_UnknownIDIsNotFound(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)

	_, err := db.UpdateInviteLink(context.Background(), uuid.New().String(), org, database.UpdateInviteLinkParams{Name: "New name"})
	if !errors.Is(err, database.ErrInviteLinkNotFound) {
		t.Fatalf("err = %v, want database.ErrInviteLinkNotFound", err)
	}
}

// ── AcceptInviteLink ─────────────────────────────────────────────────────────

func TestAcceptInviteLink_AddsMemberAtTheLinksRoleAndIncrementsUseCount(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	rawCode, link := seedInviteLink(t, db, org, "admin", nil)
	userID := uuid.New().String()
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1 AND user_id = $2`, org, userID)
	})

	accepted, err := db.AcceptInviteLink(ctx, rawCode, userID, inviteHMACKey())
	if err != nil {
		t.Fatalf("AcceptInviteLink: %v", err)
	}
	if accepted.OrganizationID != org {
		t.Errorf("OrganizationID = %q, want %q", accepted.OrganizationID, org)
	}
	if accepted.UseCount != 1 {
		t.Errorf("UseCount = %d, want 1", accepted.UseCount)
	}

	slug, exists, err := db.GetOrgMemberRoleSlug(ctx, org, userID)
	if err != nil || !exists {
		t.Fatalf("member role lookup: slug=%q exists=%v err=%v", slug, exists, err)
	}
	if slug != "admin" {
		t.Errorf("granted role = %q, want %q (the link's own role)", slug, "admin")
	}

	var storedUseCount int
	if err := db.DB().QueryRow(`SELECT use_count FROM organization_invite_links WHERE id = $1`, link.ID).Scan(&storedUseCount); err != nil {
		t.Fatalf("read use_count: %v", err)
	}
	if storedUseCount != 1 {
		t.Errorf("stored use_count = %d, want 1", storedUseCount)
	}
}

func TestAcceptInviteLink_UnknownCodeIsNotFound(t *testing.T) {
	db := dbtesting.OpenDB(t)
	if _, err := db.AcceptInviteLink(context.Background(), "NOSUCHCODE12", uuid.New().String(), inviteHMACKey()); !errors.Is(err, database.ErrInviteLinkNotFound) {
		t.Fatalf("err = %v, want database.ErrInviteLinkNotFound", err)
	}
}

func TestAcceptInviteLink_RevokedLinkIsRefused(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	rawCode, link := seedInviteLink(t, db, org, "member", nil)
	if err := db.RevokeInviteLink(ctx, link.ID, org); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	if _, err := db.AcceptInviteLink(ctx, rawCode, uuid.New().String(), inviteHMACKey()); !errors.Is(err, database.ErrInviteLinkRevoked) {
		t.Fatalf("err = %v, want database.ErrInviteLinkRevoked", err)
	}
}

func TestAcceptInviteLink_ExpiredLinkIsRefused(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	rawCode, link := seedInviteLink(t, db, org, "member", nil)
	if _, err := db.DB().Exec(`UPDATE organization_invite_links SET expires_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, link.ID); err != nil {
		t.Fatalf("backdate expiry: %v", err)
	}

	if _, err := db.AcceptInviteLink(ctx, rawCode, uuid.New().String(), inviteHMACKey()); !errors.Is(err, database.ErrInviteLinkExpired) {
		t.Fatalf("err = %v, want database.ErrInviteLinkExpired", err)
	}
}

func TestAcceptInviteLink_ExhaustedLinkIsRefused(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	one := 1
	rawCode, link := seedInviteLink(t, db, org, "member", &one)
	firstUser := uuid.New().String()
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1 AND user_id = $2`, org, firstUser)
	})
	if _, err := db.AcceptInviteLink(ctx, rawCode, firstUser, inviteHMACKey()); err != nil {
		t.Fatalf("first accept (consumes the only use): %v", err)
	}

	if _, err := db.AcceptInviteLink(ctx, rawCode, uuid.New().String(), inviteHMACKey()); !errors.Is(err, database.ErrInviteLinkExhausted) {
		t.Fatalf("err = %v, want database.ErrInviteLinkExhausted", err)
	}
	_ = link
}

func TestAcceptInviteLink_AlreadyMemberIsRefused(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	rawCode, _ := seedInviteLink(t, db, org, "member", nil)
	existingMember := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "member")

	if _, err := db.AcceptInviteLink(ctx, rawCode, existingMember, inviteHMACKey()); !errors.Is(err, database.ErrAlreadyOrgMember) {
		t.Fatalf("err = %v, want database.ErrAlreadyOrgMember", err)
	}
}

// TestAcceptInviteLink_ConcurrentAcceptsOnMaxUsesOne is the DB test that,
// per the build spec's own map (§9's "risks" section), ciphera-id never
// wrote: a max_uses=1 link accepted by two different users at once must let
// EXACTLY ONE of them in, never zero and never two — proving the SELECT …
// FOR UPDATE lock actually serializes the race, not merely that the code
// reads as if it should.
func TestAcceptInviteLink_ConcurrentAcceptsOnMaxUsesOne(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	one := 1
	rawCode, link := seedInviteLink(t, db, org, "member", &one)

	userA := uuid.New().String()
	userB := uuid.New().String()
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1 AND user_id IN ($2, $3)`, org, userA, userB)
	})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	users := []string{userA, userB}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = db.AcceptInviteLink(ctx, rawCode, users[i], inviteHMACKey())
		}(i)
	}
	wg.Wait()

	succeeded := 0
	for _, err := range errs {
		if err == nil {
			succeeded++
		} else if !errors.Is(err, database.ErrInviteLinkExhausted) {
			t.Errorf("a losing accept returned an unexpected error: %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("%d of 2 concurrent accepts on a max_uses=1 link succeeded, want exactly 1", succeeded)
	}

	var memberCount int
	if err := db.DB().QueryRow(
		`SELECT COUNT(*) FROM organization_members WHERE organization_id = $1 AND user_id IN ($2, $3)`,
		org, userA, userB,
	).Scan(&memberCount); err != nil {
		t.Fatalf("count members: %v", err)
	}
	if memberCount != 1 {
		t.Fatalf("%d members added by two concurrent accepts, want exactly 1", memberCount)
	}

	var storedUseCount int
	if err := db.DB().QueryRow(`SELECT use_count FROM organization_invite_links WHERE id = $1`, link.ID).Scan(&storedUseCount); err != nil {
		t.Fatalf("read use_count: %v", err)
	}
	if storedUseCount != 1 {
		t.Fatalf("use_count after two concurrent accepts = %d, want exactly 1", storedUseCount)
	}
}

// TestAcceptInviteLink_DeletedOrganizationIsNotFound is
// TestGetInviteLinkByCode_ExcludesADeletedOrganization's sibling for the
// accept path: deleting the organization row cascades its invite links away,
// so the row lock AcceptInviteLink takes first already misses.
func TestAcceptInviteLink_DeletedOrganizationIsNotFound(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	rawCode, _ := seedInviteLink(t, db, org, "member", nil)

	if _, err := db.DeleteOrganizationRow(ctx, org); err != nil {
		t.Fatalf("delete organization row: %v", err)
	}

	if _, err := db.AcceptInviteLink(ctx, rawCode, uuid.New().String(), inviteHMACKey()); !errors.Is(err, database.ErrInviteLinkNotFound) {
		t.Fatalf("err = %v, want database.ErrInviteLinkNotFound for a deleted organization", err)
	}
}
