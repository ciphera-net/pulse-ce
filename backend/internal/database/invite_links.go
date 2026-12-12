package database

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/encryption"
)

// PULSE-92 Phase 5 (an internal note
// §5): invite links, ported from ciphera-id's internal/database/invite_links.go
// (code generation, the hashing/encryption scheme, the accept transaction)
// onto Pulse's own schema. The table starts empty — the Q3 ruling
// (26-09-2026) is to remove all 5 and import none; ciphera-id's five live links
// simply stop working at cutover.
//
// 🔑 TWO DELIBERATE DEVIATIONS FROM CIPHERA ID, both named in the build spec:
//
//  1. Keys are passed as explicit parameters (hmacKey, encKey []byte), never a
//     package-global mutable var the way auth.SetEncryptionKey works in
//     id-backend. This is Pulse's own idiom already — see internal/encryption
//     and every bing/gsc/bunny syncer call site — and it means a test can use
//     a fresh key per case without fighting global state.
//
//  2. A decrypt failure is always an ERROR, never the ciphertext returned
//     unchanged. id-backend's auth.Decrypt treats a GCM-auth failure, bad
//     base64 or a too-short ciphertext as "probably pre-encryption plaintext"
//     and hands it straight back — which means a bit-flipped code_encrypted
//     value quietly becomes a garbage "code" on the list response instead of
//     a visible failure (the build spec's map names this as an ID risk).
//     decryptInviteCode below never does that.

// ErrSlugTaken is reused by nothing here; these are this file's own sentinels.
var (
	// ErrInviteLinkNotFound means no row matches the given code (or id, scoped
	// to an organization) — including a link whose organization has since
	// been tombstoned, which reads identically to "never existed".
	ErrInviteLinkNotFound = errors.New("invite link not found")
	// ErrInviteLinkRevoked, ErrInviteLinkExpired and ErrInviteLinkExhausted are
	// the three §3 "410 reasons" — a link that EXISTS but may no longer be
	// used, distinct from ErrInviteLinkNotFound so a handler can tell "there
	// was never anything here" from "there was, and it is spent".
	ErrInviteLinkRevoked   = errors.New("invite link has been revoked")
	ErrInviteLinkExpired   = errors.New("invite link has expired")
	ErrInviteLinkExhausted = errors.New("invite link has reached its use limit")
	// ErrAlreadyOrgMember means the accepting user already holds a membership
	// row in the link's organization — accepting again would be a no-op
	// dressed as a join, so it is refused rather than silently re-affirmed.
	ErrAlreadyOrgMember = errors.New("already a member of this team")
)

// inviteCodeAlphabet and inviteCodeLength are id-backend's own constants,
// unchanged: a 12-character base62 code carries ~71 bits of entropy.
const (
	inviteCodeAlphabet   = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	inviteCodeLength     = 12
	MaxInviteLinksPerOrg = 25
)

// InviteLink is one row of organization_invite_links, plus the two transient
// fields (Code, URL) that exist only on a response, never in storage.
//
// CreatedBy is a pointer — unlike id-backend's plain string, which the build
// spec's map names as a latent NULL-scan bug against its own nullable column
// (migration 056). Pulse's column is nullable from its first migration, and
// this type is honest about that from the start.
type InviteLink struct {
	ID               string           `json:"id"`
	OrganizationID   string           `json:"organization_id"`
	CodeHash         string           `json:"-"`
	CodeEncrypted    string           `json:"-"`
	Name             string           `json:"name"`
	Role             string           `json:"role"`
	Metadata         *json.RawMessage `json:"metadata,omitempty"`
	MaxUses          *int             `json:"max_uses"`
	UseCount         int              `json:"use_count"`
	ExpiresAt        time.Time        `json:"expires_at"`
	CreatedBy        *string          `json:"created_by"`
	IsActive         bool             `json:"is_active"`
	CreatedAt        time.Time        `json:"created_at"`
	RevokedAt        *time.Time       `json:"revoked_at,omitempty"`
	OrganizationName string           `json:"organization_name,omitempty"`

	// Code and URL are populated only on creation and on ListActiveInviteLinks
	// (where the code is decrypted back for the admin's copy-link button) —
	// never persisted, and cleared before ListInviteLinksHandler serializes a
	// list response a second time (§3: the raw code is surfaced once).
	Code string `json:"code,omitempty"`
	URL  string `json:"url,omitempty"`
}

// GenerateInviteCode returns a cryptographically random 12-character base62
// string — ported unchanged from ciphera-id (internal/database/invite_links.go),
// including its own test (TestGenerateInviteCode_Length/_Base62Chars/_Uniqueness
// in internal/api).
func GenerateInviteCode() (string, error) {
	alphabetSize := big.NewInt(int64(len(inviteCodeAlphabet)))
	code := make([]byte, inviteCodeLength)
	for i := range code {
		idx, err := rand.Int(rand.Reader, alphabetSize)
		if err != nil {
			return "", fmt.Errorf("generate invite code: %w", err)
		}
		code[i] = inviteCodeAlphabet[idx.Int64()]
	}
	return string(code), nil
}

// hashInviteCode is the deterministic lookup key for a raw code: HMAC-SHA256
// keyed with hmacKey — config.Load requires one at boot (PULSE-94 Phase 7) —
// else plain SHA-256 so a call with no key configured does not panic; that
// fallback path is unreachable in any deployed environment.
func hashInviteCode(hmacKey []byte, code string) string {
	if len(hmacKey) == 0 {
		h := sha256.Sum256([]byte(code))
		return hex.EncodeToString(h[:])
	}
	mac := hmac.New(sha256.New, hmacKey)
	mac.Write([]byte(code))
	return hex.EncodeToString(mac.Sum(nil))
}

// encryptInviteCode seals the raw code with AES-256-GCM (internal/encryption,
// Pulse's own primitive) and base64-encodes the result for TEXT storage.
func encryptInviteCode(encKey []byte, code string) (string, error) {
	ciphertext, err := encryption.Encrypt([]byte(code), encKey)
	if err != nil {
		return "", fmt.Errorf("encrypt invite code: %w", err)
	}
	return base64.StdEncoding.EncodeToString(ciphertext), nil
}

// decryptInviteCode recovers the raw code, or returns an error — NEVER the
// ciphertext unchanged (see this file's header comment). A bad base64
// payload, a wrong-length key or a failed GCM authentication all count as a
// failure; there is no "probably pre-encryption plaintext" fallback because
// this table never holds pre-encryption rows (it starts empty).
func decryptInviteCode(encKey []byte, encoded string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("decode invite code: %w", err)
	}
	plaintext, err := encryption.Decrypt(raw, encKey)
	if err != nil {
		return "", fmt.Errorf("decrypt invite code: %w", err)
	}
	return string(plaintext), nil
}

func inviteLinkMetadataBytes(m *json.RawMessage) interface{} {
	if m == nil || len(*m) == 0 {
		return nil
	}
	return []byte(*m)
}

// scanInviteLink is the one field list every SELECT below shares, so a column
// added to one query is never accidentally missing from another's Scan.
const inviteLinkColumns = `
	id, organization_id, code_hash, code_encrypted, name, role, metadata,
	max_uses, use_count, expires_at, created_by, is_active, created_at, revoked_at`

// inviteLinkColumnsAliased is inviteLinkColumns qualified with the "il" alias
// — needed the moment a query joins another table that also has an "id"
// column (organizations does), or the plain names are ambiguous.
const inviteLinkColumnsAliased = `
	il.id, il.organization_id, il.code_hash, il.code_encrypted, il.name, il.role, il.metadata,
	il.max_uses, il.use_count, il.expires_at, il.created_by, il.is_active, il.created_at, il.revoked_at`

func scanInviteLink(row interface{ Scan(...interface{}) error }, l *InviteLink) error {
	var metaBytes []byte
	var createdBy sql.NullString
	var revokedAt sql.NullTime
	if err := row.Scan(
		&l.ID, &l.OrganizationID, &l.CodeHash, &l.CodeEncrypted, &l.Name, &l.Role, &metaBytes,
		&l.MaxUses, &l.UseCount, &l.ExpiresAt, &createdBy, &l.IsActive, &l.CreatedAt, &revokedAt,
	); err != nil {
		return err
	}
	if len(metaBytes) > 0 {
		raw := json.RawMessage(metaBytes)
		l.Metadata = &raw
	}
	if createdBy.Valid {
		l.CreatedBy = &createdBy.String
	}
	if revokedAt.Valid {
		l.RevokedAt = &revokedAt.Time
	}
	return nil
}

// CreateInviteLink persists a new invite link. rawCode is hashed (hmacKey)
// for lookup and encrypted (encKey) for later recovery; the caller must
// surface rawCode (or the assembled URL) to the end user immediately — it
// cannot be recovered from code_hash, and recovering it from code_encrypted
// requires the very key this call was given.
func (c *Client) CreateInviteLink(ctx context.Context, link *InviteLink, rawCode string, hmacKey, encKey []byte) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	encCode, err := encryptInviteCode(encKey, rawCode)
	if err != nil {
		return fmt.Errorf("create invite link: %w", err)
	}

	var createdBy interface{}
	if link.CreatedBy != nil {
		createdBy = *link.CreatedBy
	}

	err = c.getDB().QueryRowContext(ctx, `
		INSERT INTO organization_invite_links
			(organization_id, code_hash, code_encrypted, name, role, metadata, max_uses, expires_at, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id, created_at, is_active, expires_at
	`,
		link.OrganizationID,
		hashInviteCode(hmacKey, rawCode),
		encCode,
		link.Name,
		link.Role,
		inviteLinkMetadataBytes(link.Metadata),
		link.MaxUses,
		link.ExpiresAt,
		createdBy,
	).Scan(&link.ID, &link.CreatedAt, &link.IsActive, &link.ExpiresAt)
	if err != nil {
		return fmt.Errorf("create invite link: %w", err)
	}
	return nil
}

// CountActiveInviteLinks answers the §5/MaxInviteLinksPerOrg cap check.
func (c *Client) CountActiveInviteLinks(ctx context.Context, orgID string) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var count int
	err := c.getDB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM organization_invite_links WHERE organization_id = $1 AND is_active = TRUE`,
		orgID,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count active invite links: %w", err)
	}
	return count, nil
}

// GetInviteLinkByCode is the public preview's lookup: hash the raw code and
// join the team's own name. A link whose team has been deleted is already
// gone by the time this runs — organization_invite_links carries its own
// foreign key to organizations (ON DELETE CASCADE, migration 198), so
// deleting a team's row cascades to every invite link it ever issued.
func (c *Client) GetInviteLinkByCode(ctx context.Context, rawCode string, hmacKey []byte) (*InviteLink, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var l InviteLink
	var orgName sql.NullString
	row := c.getDB().QueryRowContext(ctx, `
		SELECT `+inviteLinkColumnsAliased+`, o.name
		  FROM organization_invite_links il
		  LEFT JOIN organizations o ON o.id = il.organization_id
		 WHERE il.code_hash = $1
	`, hashInviteCode(hmacKey, rawCode))

	if err := scanInviteLinkWithOrgName(row, &l, &orgName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInviteLinkNotFound
		}
		return nil, fmt.Errorf("get invite link by code: %w", err)
	}
	if orgName.Valid {
		l.OrganizationName = orgName.String
	}
	return &l, nil
}

// scanInviteLinkWithOrgName is scanInviteLink plus one trailing nullable
// column — the team's name, absent when the Phase 1 poller (or, post-cutover,
// nothing at all: Pulse is now the writer) has not yet copied it.
func scanInviteLinkWithOrgName(row *sql.Row, l *InviteLink, orgName *sql.NullString) error {
	var metaBytes []byte
	var createdBy sql.NullString
	var revokedAt sql.NullTime
	if err := row.Scan(
		&l.ID, &l.OrganizationID, &l.CodeHash, &l.CodeEncrypted, &l.Name, &l.Role, &metaBytes,
		&l.MaxUses, &l.UseCount, &l.ExpiresAt, &createdBy, &l.IsActive, &l.CreatedAt, &revokedAt,
		orgName,
	); err != nil {
		return err
	}
	if len(metaBytes) > 0 {
		raw := json.RawMessage(metaBytes)
		l.Metadata = &raw
	}
	if createdBy.Valid {
		l.CreatedBy = &createdBy.String
	}
	if revokedAt.Valid {
		l.RevokedAt = &revokedAt.Time
	}
	return nil
}

// ListActiveInviteLinks returns every active link for orgID, newest first,
// with Code decrypted back from code_encrypted so the admin list can rebuild
// each shareable URL. A link whose code fails to decrypt (a corrupted row) is
// still returned — an admin must be able to see and revoke it — but with Code
// left empty rather than a garbage string; the caller logs the failure.
func (c *Client) ListActiveInviteLinks(ctx context.Context, orgID string, encKey []byte) ([]InviteLink, []error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+inviteLinkColumns+`
		  FROM organization_invite_links
		 WHERE organization_id = $1 AND is_active = TRUE
		 ORDER BY created_at DESC
	`, orgID)
	if err != nil {
		return nil, []error{fmt.Errorf("list active invite links: %w", err)}
	}
	defer rows.Close()

	links := []InviteLink{}
	var decryptErrs []error
	for rows.Next() {
		var l InviteLink
		if err := scanInviteLink(rows, &l); err != nil {
			return nil, []error{fmt.Errorf("list active invite links: scan: %w", err)}
		}
		if decoded, err := decryptInviteCode(encKey, l.CodeEncrypted); err != nil {
			decryptErrs = append(decryptErrs, fmt.Errorf("invite link %s: %w", l.ID, err))
		} else {
			l.Code = decoded
		}
		links = append(links, l)
	}
	if err := rows.Err(); err != nil {
		return nil, []error{fmt.Errorf("list active invite links: %w", err)}
	}
	return links, decryptErrs
}

// RevokeInviteLink deactivates a link scoped to orgID (so an admin of one
// team can never revoke another's) and stamps revoked_at in the same
// statement. Returns ErrInviteLinkNotFound when the id is unknown, belongs to
// a different organization, or was already revoked — the same 404 ID's own
// RevokeInviteLinkHandler answers with for all three, on purpose: telling
// them apart would let a caller probe another team's link ids.
func (c *Client) RevokeInviteLink(ctx context.Context, id, orgID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	res, err := c.getDB().ExecContext(ctx, `
		UPDATE organization_invite_links
		   SET is_active = FALSE, revoked_at = NOW()
		 WHERE id = $1 AND organization_id = $2 AND is_active = TRUE
	`, id, orgID)
	if err != nil {
		return fmt.Errorf("revoke invite link: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("revoke invite link: rows affected: %w", err)
	}
	if affected == 0 {
		return ErrInviteLinkNotFound
	}
	return nil
}

// UpdateInviteLinkParams holds the optional fields UpdateInviteLink may
// change. A nil ExpiresAt means "don't touch the expiry"; UpdateMaxUses=false
// means "don't touch max_uses" — the same nullable-state-over-sentinel shape
// every other partial-update path in this codebase uses, so "unset" and
// "explicitly cleared" are never confused with each other.
type UpdateInviteLinkParams struct {
	Name          string
	MaxUses       *int
	UpdateMaxUses bool
	ExpiresAt     *time.Time
}

// UpdateInviteLink applies a partial update, scoped to orgID. Returns
// ErrInviteLinkNotFound when the id does not resolve within that
// organization — including an already-revoked link, which id-backend's own
// UpdateInviteLinkHandler does not special-case either.
func (c *Client) UpdateInviteLink(ctx context.Context, id, orgID string, p UpdateInviteLinkParams) (*InviteLink, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	row := c.getDB().QueryRowContext(ctx, `
		UPDATE organization_invite_links SET
			name       = CASE WHEN $3 != '' THEN $3 ELSE name END,
			max_uses   = CASE WHEN $4 THEN $5::integer ELSE max_uses END,
			expires_at = CASE WHEN $6::timestamptz IS NOT NULL THEN $6::timestamptz ELSE expires_at END
		WHERE id = $1 AND organization_id = $2
		RETURNING `+inviteLinkColumns+`
	`, id, orgID, p.Name, p.UpdateMaxUses, p.MaxUses, p.ExpiresAt)

	var l InviteLink
	if err := scanInviteLink(row, &l); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInviteLinkNotFound
		}
		return nil, fmt.Errorf("update invite link: %w", err)
	}
	return &l, nil
}

// acceptInviteLinkMaxAttempts bounds the SERIALIZABLE retry loop AcceptInviteLink
// runs below. PostgreSQL's own documentation for SERIALIZABLE is explicit that a
// client "must be prepared to retry transactions due to serialization
// failures" — FOR UPDATE alone only serializes the two concurrent accepts
// AGAINST EACH OTHER on the invite link's own row; it does not stop Postgres's
// stricter cross-table conflict detection (predicate locks over
// organization_members) from aborting the loser with SQLSTATE 40001 instead
// of letting it proceed to observe the winner's committed use_count and
// return a clean ErrInviteLinkExhausted. Measured directly: without this
// retry, TestAcceptInviteLink_ConcurrentAcceptsOnMaxUsesOne's loser surfaced
// a raw "could not serialize access due to concurrent update" instead of the
// 410 the API layer is supposed to answer with.
const acceptInviteLinkMaxAttempts = 3

// AcceptInviteLink atomically validates and consumes an invite link for
// userID — ported from id-backend's own AcceptInviteLink (same SERIALIZABLE +
// FOR UPDATE shape, same order of checks under the lock) and resolved against
// Pulse's role_id schema: id-backend compares a plain text role column,
// Pulse's organization_members.role_id is a per-organization UUID FK, so the
// link's text role is resolved to that organization's own role id INSIDE the
// same transaction (orgRoleIDsTx, shared with the ownership-transfer
// transactions in organization_transfer.go).
//
// Every check happens under the invite link row's own FOR UPDATE lock, so two
// concurrent accepts of the SAME link serialize rather than interleave — the
// decisive property TestAcceptInviteLink_ConcurrentAcceptsOnMaxUsesOne pins.
// A transaction aborted purely by Postgres's serialization machinery (never
// one refused by one of this function's own checks) is retried, bounded by
// acceptInviteLinkMaxAttempts.
func (c *Client) AcceptInviteLink(ctx context.Context, rawCode, userID string, hmacKey []byte) (*InviteLink, error) {
	var lastErr error
	for attempt := 0; attempt < acceptInviteLinkMaxAttempts; attempt++ {
		link, err := c.acceptInviteLinkAttempt(ctx, rawCode, userID, hmacKey)
		if err == nil {
			return link, nil
		}
		if !isSerializationFailure(err) {
			return nil, err
		}
		lastErr = err
	}
	return nil, fmt.Errorf("accept invite link: gave up after %d serialization conflicts: %w", acceptInviteLinkMaxAttempts, lastErr)
}

// acceptInviteLinkAttempt is ONE try at AcceptInviteLink's transaction — see
// the caller for the retry contract.
func (c *Client) acceptInviteLinkAttempt(ctx context.Context, rawCode, userID string, hmacKey []byte) (*InviteLink, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, fmt.Errorf("accept invite link: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := refuseErasedUserTx(ctx, tx, userID); err != nil {
		return nil, err
	}

	var l InviteLink
	lockRow := tx.QueryRowContext(ctx, `
		SELECT `+inviteLinkColumns+`
		  FROM organization_invite_links
		 WHERE code_hash = $1
		 FOR UPDATE
	`, hashInviteCode(hmacKey, rawCode))
	if err := scanInviteLink(lockRow, &l); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInviteLinkNotFound
		}
		return nil, fmt.Errorf("accept invite link: lock: %w", err)
	}

	// Every check below runs under the row lock just taken above, so a
	// concurrent accept of this SAME link cannot observe a state this one is
	// about to change out from under it.
	if !l.IsActive {
		return nil, ErrInviteLinkRevoked
	}
	if time.Now().After(l.ExpiresAt) {
		return nil, ErrInviteLinkExpired
	}
	if l.MaxUses != nil && l.UseCount >= *l.MaxUses {
		return nil, ErrInviteLinkExhausted
	}

	// The team itself is guaranteed to still exist here (PULSE-94 Phase 7):
	// organization_invite_links carries its own foreign key to organizations
	// (ON DELETE CASCADE, migration 198), so the row lock taken above would
	// already have missed — ErrInviteLinkNotFound — had the team been
	// deleted. Nothing left to check.

	var alreadyMember bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM organization_members WHERE organization_id = $1 AND user_id = $2)`,
		l.OrganizationID, userID,
	).Scan(&alreadyMember); err != nil {
		return nil, fmt.Errorf("accept invite link: check existing membership: %w", err)
	}
	if alreadyMember {
		return nil, ErrAlreadyOrgMember
	}

	roleID, err := resolveOrgRoleIDTx(ctx, tx, l.OrganizationID, l.Role)
	if err != nil {
		return nil, fmt.Errorf("accept invite link: resolve role: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO organization_members (organization_id, user_id, role_id, joined_at) VALUES ($1, $2, $3, NOW())`,
		l.OrganizationID, userID, roleID,
	); err != nil {
		return nil, fmt.Errorf("accept invite link: insert member: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE organization_invite_links SET use_count = use_count + 1 WHERE id = $1`,
		l.ID,
	); err != nil {
		return nil, fmt.Errorf("accept invite link: increment use_count: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("accept invite link: commit: %w", err)
	}

	l.UseCount++
	return &l, nil
}

// resolveOrgRoleIDTx resolves a single builtin role slug ('admin' or
// 'member' — an invite link never carries 'owner', see migration 199's own
// CHECK constraint) to its per-organization role_id, inside tx. Distinct from
// orgRoleIDsTx (organization_transfer.go), which resolves all three at once
// for the guarded transfer transactions; accept only ever needs one.
func resolveOrgRoleIDTx(ctx context.Context, tx *sql.Tx, orgID, slug string) (string, error) {
	var roleID string
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = $2`,
		orgID, slug,
	).Scan(&roleID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: organization %s has no builtin role %q", ErrRoleNotFound, orgID, slug)
	}
	if err != nil {
		return "", fmt.Errorf("resolve org role id: %w", err)
	}
	return roleID, nil
}

// isSerializationFailure reports whether err is PostgreSQL's SQLSTATE 40001
// ("could not serialize access due to concurrent update") — the error a
// SERIALIZABLE transaction can raise on commit (or on a later statement) when
// Postgres's predicate locking finds a conflict FOR UPDATE alone does not
// prevent. See acceptInviteLinkMaxAttempts's own comment for why this matters
// specifically for AcceptInviteLink.
func isSerializationFailure(err error) bool {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr.Code == "40001"
	}
	return false
}

// OrgHasUsableInviteLink reports whether the organization holds an invite link somebody could still join with:
// active, not expired and not used up, the same three conditions AcceptInviteLink refuses on. The Getting Started
// checklist ticks "Invite a teammate" on it, because a workspace that made a link has done the step even before
// anyone joins.
func (c *Client) OrgHasUsableInviteLink(ctx context.Context, orgID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var exists bool
	err := c.getDB().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			  FROM organization_invite_links
			 WHERE organization_id = $1
			   AND is_active = TRUE
			   AND expires_at > NOW()
			   AND (max_uses IS NULL OR use_count < max_uses)
		)`, orgID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("org has usable invite link: %w", err)
	}
	return exists, nil
}
