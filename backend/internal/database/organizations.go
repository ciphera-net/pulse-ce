package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

// PULSE-84 phase 1 (an internal note
// §7): Pulse's own copy of ciphera-id's `organizations` table, filled by the
// 60s poller in internal/jobs and, for one column, by CreateSiteHandler.
//
// 🔁 Phase 3 (PULSE-90, design §7 Phase 3) gave this table its first reader:
// GetOrganizationsByIDs below, which the admin surface uses so Warden can
// show team names from HERE instead of merging ciphera-id's own directory at
// read time. It is still a MIRROR, not the record, until Phase 5 makes Pulse
// the writer — a row can lag a rename or a brand-new team by up to the
// poller's 60s.

// CompleteOrganizationOnboarding stamps onboarding_completed_at to now, but
// only when it is still null — the site-creation half of §7's rule (the
// poller's backfill on first insert is the other half). Called best-effort
// from CreateSiteHandler on every site creation; a miss (no row yet for this
// org, because the poller has not seen it in the last 60s) is a silent no-op,
// which is fine: nothing reads this column yet.
func (c *Client) CompleteOrganizationOnboarding(ctx context.Context, orgID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx,
		`UPDATE organizations SET onboarding_completed_at = NOW() WHERE id = $1 AND onboarding_completed_at IS NULL`,
		orgID)
	if err != nil {
		return fmt.Errorf("complete organization onboarding: %w", err)
	}
	return nil
}

// completeOrganizationSetupSQL records that a team passed the setup's plan step (organizations.setup_completed_at,
// migration 304, ruling R146): the first time only, so a repeat keeps the first stamp. One statement for both writers:
// the owner's choice on the plan step (CompleteOrganizationSetup) and a confirmed first payment, inside the transaction
// that changes the plan (ApplySubscriptionActivation).
const completeOrganizationSetupSQL = `UPDATE organizations SET setup_completed_at = COALESCE(setup_completed_at, NOW()) WHERE id = $1`

// completeOrganizationSetup runs completeOrganizationSetupSQL on q: the pool, or the transaction of a first payment.
func completeOrganizationSetup(ctx context.Context, q sqlExecer, orgID string) (sql.Result, error) {
	res, err := q.ExecContext(ctx, completeOrganizationSetupSQL, orgID)
	if err != nil {
		return nil, fmt.Errorf("complete organization setup: %w", err)
	}
	return res, nil
}

// CompleteOrganizationSetup records that the team passed the setup's plan step (POST
// /api/v1/organizations/:id/complete-setup), keeping the first stamp on a repeat. found is false when there is no such
// team. The caller checks the role.
func (c *Client) CompleteOrganizationSetup(ctx context.Context, orgID string) (found bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := completeOrganizationSetup(ctx, c.getDB(), orgID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("complete organization setup: rows affected: %w", err)
	}
	return n > 0, nil
}

// OrganizationDirectoryRow is the team-facing half of Pulse's own copy of a
// team — its name, slug, creation time and onboarding stamp — as the admin
// surface reads it (PULSE-90, design §7 Phase 3). It carries none of
// organization_billing's fields: the two are joined by the caller, not here,
// because a billing failure and a directory failure are different failures
// with different messages (see ListAdminOrgsHandler).
//
// OnboardingCompletedAt is a pointer because the column is genuinely
// nullable — a team that has never created a site — never an empty-string
// or zero-time sentinel.
type OrganizationDirectoryRow struct {
	Name                  string
	Slug                  string
	CreatedAt             time.Time
	OnboardingCompletedAt *time.Time
}

// GetOrganizationsByIDs reads Pulse's own organizations copy for a batch of
// ids in ONE query (`WHERE id = ANY($1)`) rather than one round trip per row,
// so ListAdminOrgsHandler can enrich a whole admin list with a single extra
// query regardless of how many organisations it lists.
//
// The returned map is keyed by id and OMITS any id this call was made for
// that has no row in `organizations` yet — a team created in the last 60s,
// before the poller in internal/jobs has copied it (§7 Phase 1), or (until
// Phase 5) one ciphera-id has not pushed at all. That is "not copied yet",
// never an error: callers must read a missing key that way and must not
// synthesize an empty name for it.
func (c *Client) GetOrganizationsByIDs(ctx context.Context, ids []string) (map[string]OrganizationDirectoryRow, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	result := make(map[string]OrganizationDirectoryRow, len(ids))
	if len(ids) == 0 {
		// Nothing to look up — an empty billing list, or a caller that
		// resolved zero ids. Skip the round trip rather than send a query
		// whose WHERE can never match.
		return result, nil
	}

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id, name, slug, created_at, onboarding_completed_at
		FROM organizations
		WHERE id = ANY($1::uuid[])`, pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("get organizations by ids: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id string
		var row OrganizationDirectoryRow
		var onboarding sql.NullTime
		if err := rows.Scan(&id, &row.Name, &row.Slug, &row.CreatedAt, &onboarding); err != nil {
			return nil, fmt.Errorf("scan organization directory row: %w", err)
		}
		if onboarding.Valid {
			row.OnboardingCompletedAt = &onboarding.Time
		}
		result[id] = row
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get organizations by ids: %w", err)
	}
	return result, nil
}

// UserTeam is one team a person belongs to, resolved for GET /api/v1/me
// (PULSE-89, §7 Phase 2 item 7). It is the join of the record
// (organization_members, organization_roles) with the Phase 1 copy
// (organizations) — the same two-source shape §12's 27-09-2026 finding
// describes: names and onboarding state lag an ID-side rename or create by
// up to the 60s poll until Phase 5 makes this table the record instead.
type UserTeam struct {
	OrganizationID string
	// Name and Slug are nil when the Phase 1 poller has not yet copied this
	// team from Ciphera ID — up to 60s after a brand-new team is created.
	Name *string
	Slug *string
	// Role is the organization_roles slug, never nil: ListUserTeams JOINs
	// (not LEFT JOINs) organization_roles, because a membership row with no
	// resolvable role is not a state this response can represent honestly.
	Role                  string
	OnboardingCompletedAt *time.Time
	// SetupCompletedAt is when the team passed the setup's plan step (migration 304, ruling R146), nil until it did.
	// It is not onboarding_completed_at, which the team's first site stamps.
	SetupCompletedAt *time.Time
	// HeardFromOpen is true while the team's "How did you hear about Pulse?" has no outcome (migration 317:
	// heard_from_at IS NULL): no answer, no skip, and not a team older than the question. False when the team's row is
	// missing, so a row that cannot hold an answer is never asked for one.
	HeardFromOpen bool
	LastActiveAt  *time.Time
	JoinedAt      time.Time
}

// ListUserTeams returns every team userID belongs to — a member row cannot
// outlive its team (PULSE-94 Phase 7, migration 200's foreign key), so there
// is nothing left to exclude on that account — ordered the way DefaultTeamID
// expects to be handed it: most recently active first, then by join order.
//
// 🔑 ORDER BY is DefaultTeamID's OTHER half. DefaultTeamID (internal/api)
// picks the first ONBOARDED team in the slice it is given; this query decides
// what "first" means. token_issuance.go's own comment (re-homed as
// DefaultTeamID's doc) records why two definitions of "the default team"
// were the bug the last time this rule existed twice — keeping the ORDER BY
// here and the "first onboarded, else first" rule in DefaultTeamID, rather
// than folding the whole rule into one giant query, is deliberate: the SQL
// order is tested by this method's own DB test, the rule is tested as a pure
// function, and the two cannot drift into two different answers the way
// ciphera-id's primaryOrg and this table once did.
func (c *Client) ListUserTeams(ctx context.Context, userID string) ([]UserTeam, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT m.organization_id, o.name, o.slug, r.slug,
		       o.onboarding_completed_at, o.setup_completed_at, (o.id IS NOT NULL AND o.heard_from_at IS NULL),
		       m.last_active_at, m.joined_at
		  FROM organization_members m
		  JOIN organization_roles r ON r.id = m.role_id
		  LEFT JOIN organizations o ON o.id = m.organization_id
		 WHERE m.user_id = $1
		 ORDER BY m.last_active_at DESC NULLS LAST, m.joined_at ASC, m.organization_id ASC`,
		userID)
	if err != nil {
		return nil, fmt.Errorf("list user teams: %w", err)
	}
	defer rows.Close()

	teams := []UserTeam{}
	for rows.Next() {
		var (
			t          UserTeam
			name, slug sql.NullString
			onboarded  sql.NullTime
			setUp      sql.NullTime
			lastActive sql.NullTime
		)
		if err := rows.Scan(&t.OrganizationID, &name, &slug, &t.Role, &onboarded, &setUp, &t.HeardFromOpen, &lastActive, &t.JoinedAt); err != nil {
			return nil, fmt.Errorf("list user teams: scan: %w", err)
		}
		if name.Valid {
			t.Name = &name.String
		}
		if slug.Valid {
			t.Slug = &slug.String
		}
		if onboarded.Valid {
			t.OnboardingCompletedAt = &onboarded.Time
		}
		if setUp.Valid {
			t.SetupCompletedAt = &setUp.Time
		}
		if lastActive.Valid {
			t.LastActiveAt = &lastActive.Time
		}
		teams = append(teams, t)
	}
	return teams, rows.Err()
}

// ListAllOrganizationIDs returns every team id Pulse holds — the PULSE-92
// (§3, design §4.5) truth-path enumeration for the Iris membership sweep.
// Unlike ListActiveOrganizationIDs (derived from organization_members), this
// reads `organizations` directly, so a team whose last member just left is
// still swept and still gets its mirror replaced with the empty set — closing
// the gap the old enumeration could not see.
func (c *Client) ListAllOrganizationIDs(ctx context.Context) ([]string, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id FROM organizations ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list all organization ids: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list all organization ids: scan: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DeleteOrganizationRow removes Pulse's copy of a team, for
// InternalDeleteOrganizationHandler's cascade. It is a copy, not the record,
// in Phase 1 — ciphera-id's own DELETE FROM organizations is what actually
// destroys the team; this only keeps Pulse's mirror from outliving it.
func (c *Client) DeleteOrganizationRow(ctx context.Context, orgID string) (int64, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `DELETE FROM organizations WHERE id = $1`, orgID)
	if err != nil {
		return 0, fmt.Errorf("delete organization row: %w", err)
	}
	return res.RowsAffected()
}

// ---------------------------------------------------------------------------
// PULSE-92 Phase 5 (an internal note
// §3): Pulse is the WRITER of `organizations` — the record, not a mirror.
// Everything below is reached only from a session route.
// ---------------------------------------------------------------------------

// ErrSlugTaken reports a slug unique-constraint violation on organizations —
// create and rename both attempt the write directly and read this back from
// it, rather than checking-then-inserting (the id-backend race the build spec
// §3 closes).
var ErrSlugTaken = errors.New("that address is already taken")

// Organization is the full row §3's create/get/rename/complete-onboarding
// routes answer with — id, name, slug and the two timestamps a customer
// route may read.
type Organization struct {
	ID                    string     `json:"id"`
	Name                  string     `json:"name"`
	Slug                  string     `json:"slug"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
	OnboardingCompletedAt *time.Time `json:"onboarding_completed_at"`
	// BetaFeaturesEnabled: the team switched beta features on (Settings → Team → Beta), so every
	// beta flag's opt-in strategy reaches it (internal/features.OptIns, migration 247).
	BetaFeaturesEnabled bool `json:"beta_features_enabled"`
}

// organizationColumns is every column an Organization is scanned from, in scanOrganization's order.
// Every read of a team (by id, by slug, after a rename or a beta-features switch) selects or returns
// exactly these, so a new column reaches all of them at once.
const organizationColumns = `id, name, slug, created_at, updated_at, onboarding_completed_at, beta_features_enabled`

// scanOrganization scans one row of organizationColumns. Scan's error comes back unwrapped, so a
// caller can still tell sql.ErrNoRows and a unique violation apart.
func scanOrganization(r rowScanner) (*Organization, error) {
	var org Organization
	var onboarding sql.NullTime
	if err := r.Scan(&org.ID, &org.Name, &org.Slug, &org.CreatedAt, &org.UpdatedAt, &onboarding, &org.BetaFeaturesEnabled); err != nil {
		return nil, err
	}
	if onboarding.Valid {
		org.OnboardingCompletedAt = &onboarding.Time
	}
	return &org, nil
}

// seedBuiltinRolesTx seeds the three built-in roles (owner, admin, member)
// for a brand-new team, inside an existing transaction — CreateOrganizationWithOwner
// needs the owner role's id back in the SAME transaction that inserts the
// owner's membership, so a plain insert on its own pooled connection followed
// by a second read would be two round trips a concurrent reader could observe
// half-done. Returns the newly seeded owner role's id.
func seedBuiltinRolesTx(ctx context.Context, tx *sql.Tx, orgID string) (ownerRoleID string, err error) {
	type builtinRole struct {
		slug  string
		name  string
		color string
		perms []permissions.Permission
	}
	builtins := []builtinRole{
		{slug: "owner", name: "Owner", color: "#7C3AED", perms: permissions.AllPermissions},
		{slug: "admin", name: "Admin", color: "#2563EB", perms: permissions.DefaultAdminPermissions},
		{slug: "member", name: "Member", color: "#16A34A", perms: permissions.DefaultMemberPermissions},
	}
	for _, b := range builtins {
		permStrings := make([]string, len(b.perms))
		for i, p := range b.perms {
			permStrings[i] = string(p)
		}
		id := uuid.New().String()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO organization_roles
				(id, organization_id, name, slug, is_builtin, color, permissions, created_at, updated_at)
			VALUES ($1, $2, $3, $4, TRUE, $5, $6, NOW(), NOW())`,
			id, orgID, b.name, b.slug, b.color, pq.Array(permStrings),
		); err != nil {
			return "", fmt.Errorf("seed builtin roles: insert %q: %w", b.slug, err)
		}
		if b.slug == "owner" {
			ownerRoleID = id
		}
	}
	return ownerRoleID, nil
}

// CreateOrganizationWithOwner creates a brand-new team in ONE transaction —
// the organizations row, its three built-in roles and the caller's owner
// membership — so a failure partway through never leaves an orphaned team
// with no roles or no owner. A slug collision surfaces as ErrSlugTaken; every
// other failure rolls the whole transaction back.
func (c *Client) CreateOrganizationWithOwner(ctx context.Context, name, slug, ownerUserID string) (*Organization, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("create organization: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := refuseErasedUserTx(ctx, tx, ownerUserID); err != nil {
		return nil, err
	}
	org, err := insertOrganizationWithOwnerTx(ctx, tx, name, slug, ownerUserID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("create organization: commit: %w", err)
	}
	return org, nil
}

// CreateOrganizationWithOwnerFrom creates a team exactly as CreateOrganizationWithOwner does and,
// in the same transaction, gives it the beta switch of fromTeamID, the team its creator is in when
// they create it (ruling R68, 04-12-2026: a team made by someone whose team has beta features
// on starts with them on too). The switch is read only through the creator's own membership of
// fromTeamID: naming a team they are not in, or one that does not exist, copies nothing and the team
// starts with beta features off, as every new team did before. fromTeamID must be a canonical uuid
// (the handler parses it). The answer is the whole row as stored, beta_features_enabled included.
func (c *Client) CreateOrganizationWithOwnerFrom(ctx context.Context, name, slug, ownerUserID, fromTeamID string) (*Organization, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("create organization from team: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := refuseErasedUserTx(ctx, tx, ownerUserID); err != nil {
		return nil, err
	}
	var fromBeta bool
	err = tx.QueryRowContext(ctx, `
		SELECT o.beta_features_enabled
		  FROM organizations o
		  JOIN organization_members m ON m.organization_id = o.id
		 WHERE o.id = $1 AND m.user_id = $2`,
		fromTeamID, ownerUserID,
	).Scan(&fromBeta)
	if errors.Is(err, sql.ErrNoRows) {
		fromBeta = false
	} else if err != nil {
		return nil, fmt.Errorf("create organization from team: read the creator's team: %w", err)
	}
	created, err := insertOrganizationWithOwnerTx(ctx, tx, name, slug, ownerUserID)
	if err != nil {
		return nil, err
	}
	if fromBeta {
		if _, err := tx.ExecContext(ctx, `
			UPDATE organizations SET beta_features_enabled = TRUE, updated_at = NOW() WHERE id = $1`,
			created.ID,
		); err != nil {
			return nil, fmt.Errorf("create organization from team: copy the beta switch: %w", err)
		}
	}
	org, err := scanOrganization(tx.QueryRowContext(ctx, `SELECT `+organizationColumns+` FROM organizations WHERE id = $1`, created.ID))
	if err != nil {
		return nil, fmt.Errorf("create organization from team: read back: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("create organization from team: commit: %w", err)
	}
	return org, nil
}

// defaultTeamNameLockNamespace is the first key of the two-int32 advisory lock
// CreateDefaultOrganizationWithOwner holds (second key 0) while it reads which
// generated names are in use and inserts the team, so two people signing up at
// once cannot both draw the last free name. One lock for every new person: a
// default team is made once per person, and the lock lives for one short
// transaction. Distinct from orgProvisioningLockNamespace (4207),
// pageRulesReprocessLockNamespace (4208), the two users of 4209,
// siteEventsLockNamespace (4210) and the holds mirror's class (4211,
// internal/holdsmirror). It was 4211 for its first day (14-11-2026), sharing
// the mirror's class under a different second key, so no lock ever collided.
const defaultTeamNameLockNamespace = 4212

// CreateDefaultOrganizationWithOwner creates a person's first team, exactly as
// CreateOrganizationWithOwner does, under a generated name no other team holds
// (PickCalmTeamName; compared case-insensitively, typed names included) and a
// slug made from it. repeat is true only when every generated name was already
// held, so this one repeats another team's. A slug collision surfaces as
// ErrSlugTaken, for the caller to try again.
func (c *Client) CreateDefaultOrganizationWithOwner(ctx context.Context, ownerUserID string) (org *Organization, repeat bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("create default organization: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// The first statement, before any row is read: held until COMMIT or
	// ROLLBACK, so a failed or cancelled request can never strand it.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, 0)`, defaultTeamNameLockNamespace); err != nil {
		return nil, false, fmt.Errorf("create default organization: lock: %w", err)
	}
	if err := refuseErasedUserTx(ctx, tx, ownerUserID); err != nil {
		return nil, false, err
	}
	taken, err := takenCalmTeamNamesTx(ctx, tx)
	if err != nil {
		return nil, false, fmt.Errorf("create default organization: %w", err)
	}
	name, repeat, err := PickCalmTeamName(taken)
	if err != nil {
		return nil, false, fmt.Errorf("create default organization: name: %w", err)
	}
	slug, err := GenerateCalmTeamSlug(name)
	if err != nil {
		return nil, false, fmt.Errorf("create default organization: slug: %w", err)
	}
	org, err = insertOrganizationWithOwnerTx(ctx, tx, name, slug, ownerUserID)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("create default organization: commit: %w", err)
	}
	return org, repeat, nil
}

// takenCalmTeamNamesTx returns, lowercased, every generated name a team
// already holds. The comparison is case-insensitive so a typed "quiet forge"
// counts too. organizations.name has no index on lower(name), so this scans
// the table: one small read per new person (29 teams on 14-11-2026), and an
// expression index is the step if it ever shows up in a profile.
func takenCalmTeamNamesTx(ctx context.Context, tx *sql.Tx) (map[string]struct{}, error) {
	all := calmTeamNames()
	lowered := make([]string, len(all))
	for i, n := range all {
		lowered[i] = strings.ToLower(n)
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT DISTINCT lower(name) FROM organizations WHERE lower(name) = ANY($1)`, pq.Array(lowered))
	if err != nil {
		return nil, fmt.Errorf("taken team names: %w", err)
	}
	defer rows.Close()
	taken := make(map[string]struct{})
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("taken team names: scan: %w", err)
		}
		taken[n] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("taken team names: %w", err)
	}
	return taken, nil
}

// insertOrganizationWithOwnerTx writes, inside tx, the organizations row, its
// three built-in roles and the owner's membership. A slug collision surfaces
// as ErrSlugTaken; the caller rolls back on any error.
func insertOrganizationWithOwnerTx(ctx context.Context, tx *sql.Tx, name, slug, ownerUserID string) (*Organization, error) {
	org := &Organization{Name: name, Slug: slug}
	id := uuid.New().String()
	err := tx.QueryRowContext(ctx, `
		INSERT INTO organizations (id, name, slug, created_at, updated_at)
		VALUES ($1, $2, $3, NOW(), NOW())
		RETURNING id, created_at, updated_at`,
		id, name, slug,
	).Scan(&org.ID, &org.CreatedAt, &org.UpdatedAt)
	if isUniqueViolation(err) {
		return nil, ErrSlugTaken
	}
	if err != nil {
		return nil, fmt.Errorf("create organization: insert: %w", err)
	}

	ownerRoleID, err := seedBuiltinRolesTx(ctx, tx, org.ID)
	if err != nil {
		return nil, fmt.Errorf("create organization: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO organization_members (organization_id, user_id, role_id, joined_at)
		VALUES ($1, $2, $3, NOW())`,
		org.ID, ownerUserID, ownerRoleID,
	); err != nil {
		return nil, fmt.Errorf("create organization: seed owner membership: %w", err)
	}
	return org, nil
}

// GetOrganizationName returns a team's name, or "" when there is no such team.
// It serves the Iris member sync (iris.MembershipSource), which mirrors the name
// for the line above an email's heading that a person in two or more workspaces
// sees (PUL-41, options round 2 A).
func (c *Client) GetOrganizationName(ctx context.Context, id string) (string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var name string
	err := c.getDB().QueryRowContext(ctx, `SELECT name FROM organizations WHERE id = $1`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get organization name: %w", err)
	}
	return name, nil
}

// GetOrganizationByID reads one team by id, or nil, nil when there is none —
// PULSE-94 Phase 7: a deleted team's row is gone outright (DeleteTeamCascade's
// last step is deleting it), not merely tombstoned, so a plain lookup already
// cannot answer with a team that no longer exists.
func (c *Client) GetOrganizationByID(ctx context.Context, id string) (*Organization, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	org, err := scanOrganization(c.getDB().QueryRowContext(ctx, `
		SELECT `+organizationColumns+`
		  FROM organizations
		 WHERE id = $1`,
		id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get organization by id: %w", err)
	}
	return org, nil
}

// UpdateOrganization renames a team, and re-slugs it when slug is not nil (nil keeps the stored slug). Attempts the
// write directly rather than checking slug uniqueness first: another team's slug surfaces as ErrSlugTaken (the team's
// own current slug never collides); nil, nil means the team does not exist.
func (c *Client) UpdateOrganization(ctx context.Context, id, name string, slug *string) (*Organization, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	org, err := scanOrganization(c.getDB().QueryRowContext(ctx, `
		UPDATE organizations
		   SET name = $2, slug = COALESCE($3::text, slug), updated_at = NOW()
		 WHERE id = $1
		RETURNING `+organizationColumns,
		id, name, slug,
	))
	if isUniqueViolation(err) {
		return nil, ErrSlugTaken
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("update organization: %w", err)
	}
	return org, nil
}

// SetBetaFeatures switches a team's beta features on or off and returns the team as it now is, or
// nil when there is no such team. The caller checks the role (owner or admin) and writes the audit
// row.
func (c *Client) SetBetaFeatures(ctx context.Context, id string, enabled bool) (*Organization, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	org, err := scanOrganization(c.getDB().QueryRowContext(ctx, `
		UPDATE organizations
		   SET beta_features_enabled = $2, updated_at = NOW()
		 WHERE id = $1
		RETURNING `+organizationColumns,
		id, enabled,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("set beta features: %w", err)
	}
	return org, nil
}

// BetaFeatureTeamIDs lists the teams that switched beta features on: what every replica's
// internal/features.OptIns refreshes from.
func (c *Client) BetaFeatureTeamIDs(ctx context.Context) ([]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `SELECT id FROM organizations WHERE beta_features_enabled`)
	if err != nil {
		return nil, fmt.Errorf("list beta features teams: %w", err)
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan beta features team: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list beta features teams: %w", err)
	}
	return ids, nil
}

// TeamBetaRow is one team as the operator's view of the betas counts it (Warden's Switches and betas page): its id and
// whether it switched beta features on. Nothing else: no name, no address.
type TeamBetaRow struct {
	ID           string
	BetaFeatures bool
}

// ListTeamBetaRows lists every team for the betas view, in id order: one read of the organizations table (a deleted
// team's row is gone with it, so every row is a live team). The table holds a few hundred teams; the view then
// evaluates each beta for each team in memory, with no further query.
func (c *Client) ListTeamBetaRows(ctx context.Context) ([]TeamBetaRow, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `SELECT id, beta_features_enabled FROM organizations ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list teams for the betas view: %w", err)
	}
	defer rows.Close()
	out := []TeamBetaRow{}
	for rows.Next() {
		var r TeamBetaRow
		if err := rows.Scan(&r.ID, &r.BetaFeatures); err != nil {
			return nil, fmt.Errorf("scan a team for the betas view: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list teams for the betas view: %w", err)
	}
	return out, nil
}

// UserOrganizationRow is one row of GET /api/v1/organizations (§3) — the
// general switcher list, ordered `last_active_at DESC NULLS LAST, name ASC`
// (id-backend's own list order, kept unchanged so the frontend's switcher
// sees the same order it always has). Distinct from ListUserTeams, whose
// order instead serves DefaultTeamID's "where does this session land" rule —
// two different questions, kept as two queries rather than one re-sorted in
// Go, exactly as id-backend keeps GetUserOrganizations and primaryOrg apart.
type UserOrganizationRow struct {
	OrganizationID   string
	UserID           string
	Role             string
	JoinedAt         time.Time
	LastActiveAt     *time.Time
	OrganizationName *string
	OrganizationSlug *string
}

// ListUserOrganizations answers GET /api/v1/organizations: every team userID
// belongs to (a member row cannot outlive its team — PULSE-94 Phase 7,
// migration 200's foreign key), general-switcher order.
func (c *Client) ListUserOrganizations(ctx context.Context, userID string) ([]UserOrganizationRow, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT m.organization_id, m.user_id, r.slug, m.joined_at, m.last_active_at, o.name, o.slug
		  FROM organization_members m
		  JOIN organization_roles r ON r.id = m.role_id
		  LEFT JOIN organizations o ON o.id = m.organization_id
		 WHERE m.user_id = $1
		 ORDER BY m.last_active_at DESC NULLS LAST, o.name ASC NULLS LAST, m.organization_id ASC`,
		userID)
	if err != nil {
		return nil, fmt.Errorf("list user organizations: %w", err)
	}
	defer rows.Close()

	out := []UserOrganizationRow{}
	for rows.Next() {
		var (
			row        UserOrganizationRow
			lastActive sql.NullTime
			name, slug sql.NullString
		)
		row.UserID = userID
		if err := rows.Scan(&row.OrganizationID, &row.UserID, &row.Role, &row.JoinedAt, &lastActive, &name, &slug); err != nil {
			return nil, fmt.Errorf("list user organizations: scan: %w", err)
		}
		if lastActive.Valid {
			row.LastActiveAt = &lastActive.Time
		}
		if name.Valid {
			row.OrganizationName = &name.String
		}
		if slug.Valid {
			row.OrganizationSlug = &slug.String
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// OrgProvisioningLock holds a Postgres session-scoped advisory lock on a
// dedicated connection, taken by LockUserOrgProvisioning for ensure-default.
type OrgProvisioningLock struct {
	conn *sql.Conn
}

// orgProvisioningLockNamespace is id-backend's own advisory-lock namespace
// (`workspace_name.go`/`organization.go` §5), kept unchanged: two services
// only ever needed this lock for the same purpose, on the same class name.
const orgProvisioningLockNamespace = 4207

// LockUserOrgProvisioning takes a per-user Postgres advisory lock on a
// DEDICATED connection (pg_advisory_lock, not the _xact variant — the lock
// must outlive the read-then-maybe-write below, which is not itself one
// transaction), stopping two racing callers — two tabs, or two requests that
// both find "no team yet" before either commits — from both creating a team
// for the same person. Call Unlock when done; it releases every advisory lock
// held on the connection and returns it to the pool.
func (c *Client) LockUserOrgProvisioning(ctx context.Context, userID string) (*OrgProvisioningLock, error) {
	conn, err := c.getDB().Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("lock user org provisioning: acquire connection: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1, hashtext($2))`, orgProvisioningLockNamespace, userID); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("lock user org provisioning: %w", err)
	}
	return &OrgProvisioningLock{conn: conn}, nil
}

// Unlock releases every advisory lock held on this dedicated connection and
// returns it to the pool. Uses a background context so a caller's own
// (possibly already-canceled) request context cannot skip the release and
// strand the connection holding the lock — the same reasoning id-backend's
// own deferred unlock function documents.
func (l *OrgProvisioningLock) Unlock() {
	if l == nil || l.conn == nil {
		return
	}
	_, _ = l.conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock_all()`)
	_ = l.conn.Close()
}

// refuseErasedUserTx answers ErrUserErased when userID has been erased
// (deleted_users). The team writers that ADD a person (create, ensure-default,
// invite accept) run it inside their own transaction: an access token outlives
// the erasure by up to 15 minutes, and nothing else on those routes checks the
// tombstone, so without it an erased person could still create or join a team.
func refuseErasedUserTx(ctx context.Context, tx *sql.Tx, userID string) error {
	var erased bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM deleted_users WHERE user_id = $1)`, userID,
	).Scan(&erased); err != nil {
		return fmt.Errorf("erased-user check: %w", err)
	}
	if erased {
		return ErrUserErased
	}
	return nil
}
