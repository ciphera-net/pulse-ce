package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// ErrUserErased is the one reason a membership lookup miss can still be told
// apart from a plain "not a member": the person carries a tombstone
// (deleted_users, migration 167).
//
// 🔴 PULSE-94 Phase 7: ErrOrganizationDeleted is GONE, and so is the
// organization half of this file's own tombstone check. Migration 200 gave
// organization_members a foreign key to organizations (ON DELETE CASCADE), so
// a member row for a team that does not exist cannot exist either — there is
// no longer a distinguishable "the team was deleted" state to report, only
// "not a member" (§7 Phase 7, §12's 28-09-2026 log entry: "a team with no row
// is now NOT_A_MEMBER").
var ErrUserErased = errors.New("user has been erased")

// MembershipRefusal reports whether a membership miss for userID is an erased
// account — nil means it is a plain "not a member".
//
// ResolveTeam (PULSE-89, internal/api/team_resolution.go) is the caller:
// GetTeamMembership's found=false covers both "no row" and "an erased
// person's row was excluded" in one query — deliberately, so the hot path
// costs one round trip — and only on that miss does ResolveTeam ask this,
// once, to decide between ACCOUNT_DELETED and a plain NOT_A_MEMBER refusal.
func (c *Client) MembershipRefusal(ctx context.Context, userID string) error {
	erased, err := c.IsUserTombstoned(ctx, userID)
	if err != nil {
		return err
	}
	if erased {
		return ErrUserErased
	}
	return nil
}

// GetOrgMemberRoleSlug returns a member's CURRENT role slug, and whether the
// membership exists at all.
//
// 🔴 IT EXISTS SO A ROLE CHANGE CAN BE TOLD FROM A RE-SYNC, and that distinction
// is the whole difference between a useful notification and a nuisance.
// UpsertOrgMember's `inserted` flag says whether a ROW was created — it does NOT
// say the role moved. ciphera-id re-syncs a membership whenever anything about
// it is touched, and every one of those returns inserted=false with the SAME
// role. Producing team_role_changed on that flag alone would tell somebody their
// role changed every time the two services talked.
//
// So the caller reads the old slug BEFORE the upsert and compares. An extra
// SELECT on a path that already writes is a cheap price for not being wrong.
//
// 🔴 SAME TOMBSTONE GUARD AS IsOrgMember, FOR THE SAME REASON: a membership
// row can outlive an ERASED person (deleted_users), and this is the ONE
// lookup requireOrgMembership — the authorisation gate under every Phase 5
// session route — is built on. A team's own deletion no longer needs this
// guard: migration 200's foreign key means a member row cannot outlive its
// team at all (PULSE-94 Phase 7).
func (c *Client) GetOrgMemberRoleSlug(ctx context.Context, orgID, userID string) (slug string, exists bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	err = c.getDB().QueryRowContext(ctx, `
		SELECT COALESCE(r.slug, '')
		  FROM organization_members m
		  LEFT JOIN organization_roles r ON r.id = m.role_id
		 WHERE m.organization_id = $1 AND m.user_id = $2
		   AND NOT EXISTS (SELECT 1 FROM deleted_users u WHERE u.user_id = m.user_id)`, orgID, userID).Scan(&slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read member role slug: %w", err)
	}
	return slug, true, nil
}

// IsOrgMember reports whether userID holds a LIVE membership in orgID — a row
// in organization_members whose person has not been erased. A team's own
// deletion needs no check of its own any more: migration 200's foreign key
// means a member row cannot outlive its team (PULSE-94 Phase 7) — before
// that, TestMembershipTombstone_ReadersSkipDeletedOrganizations existed
// because a membership row COULD outlive its organization's deletion (the
// tombstone insert and the mirror cleanup were separate statements, and
// nothing stopped a caller from reading between them).
func (c *Client) IsOrgMember(ctx context.Context, orgID, userID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var isMember bool
	err := c.getDB().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM organization_members m
			 WHERE m.organization_id = $1 AND m.user_id = $2
		)
		AND NOT EXISTS (SELECT 1 FROM deleted_users u WHERE u.user_id = $2)`,
		orgID, userID).Scan(&isMember)
	if err != nil {
		return false, fmt.Errorf("is org member: %w", err)
	}
	return isMember, nil
}

// GetTeamMembership returns a member's role_id AND role slug for
// (orgID, userID) in one query — ResolveTeam's per-request membership check
// (PULSE-89, §6(b)): found=false covers both "no membership row" and "an
// erased person's row was excluded", exactly like IsOrgMember above.
// ResolveTeam asks MembershipRefusal separately, only on a miss, to tell an
// erased account apart from a plain non-member.
//
// role_id AND slug together, not two separate reads: RequirePermission Path 1
// needs the UUID and RequireTeam's context (organizationRole — the wording
// guard's only readable form of a role) needs the slug, and reading them as
// two queries would be two chances for the membership to change in between.
func (c *Client) GetTeamMembership(ctx context.Context, orgID, userID string) (roleID, slug string, found bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	err = c.getDB().QueryRowContext(ctx, `
		SELECT m.role_id, r.slug
		  FROM organization_members m
		  JOIN organization_roles r ON r.id = m.role_id
		 WHERE m.organization_id = $1 AND m.user_id = $2
		   AND NOT EXISTS (SELECT 1 FROM deleted_users u WHERE u.user_id = $2)`,
		orgID, userID).Scan(&roleID, &slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("get team membership: %w", err)
	}
	return roleID, slug, true, nil
}

// DeleteOrgMember removes an organization member from the local mirror.
func (c *Client) DeleteOrgMember(ctx context.Context, orgID, userID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `DELETE FROM organization_members WHERE organization_id = $1 AND user_id = $2`
	_, err := c.getDB().ExecContext(ctx, query, orgID, userID)
	if err != nil {
		return fmt.Errorf("delete org member: %w", err)
	}
	return nil
}

// TouchOrgMemberLastActive stamps a membership's last_active_at to now
// (PULSE-84 phase 1, §4.3). Called from ResolveTeam via touchLastActiveThrottled,
// throttled in-process to once per 5 minutes per (organization, user) per
// replica — see the throttle beside ResolveTeam in middleware.go. A miss (no
// row for this pair) is a silent no-op: nothing reads this column yet.
func (c *Client) TouchOrgMemberLastActive(ctx context.Context, orgID, userID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx,
		`UPDATE organization_members SET last_active_at = NOW() WHERE organization_id = $1 AND user_id = $2`,
		orgID, userID)
	if err != nil {
		return fmt.Errorf("touch org member last active: %w", err)
	}
	return nil
}

// ListActiveOrganizationIDs returns the distinct set of organization IDs that
// have at least one member. Used by the admin broadcast notification endpoint to
// enumerate all orgs when no explicit org_ids list is provided, and by the Iris
// membership sweep (iris.MemberSync.SyncAll) as its list of organizations.
//
// PULSE-94 Phase 7: a member row can no longer outlive its team (migration
// 200's foreign key), so there is nothing left to exclude here on that
// account — a row in organization_members names a team that still exists, by
// construction.
func (c *Client) ListActiveOrganizationIDs(ctx context.Context) ([]string, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT DISTINCT om.organization_id
		  FROM organization_members om
		 ORDER BY om.organization_id`)
	if err != nil {
		return nil, fmt.Errorf("list active organization ids: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list active organization ids: scan: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// OrgMember is one membership row, resolved to its role's human-readable name.
//
// 🔑 There is no person's NAME or EMAIL here, and that is not an omission.
// `organization_members` holds only (organization_id, user_id, role_id,
// joined_at) — pulse has never known who a user is, and ciphera-id is
// zero-knowledge, so its token introspection returns no email either. An
// operator surface can show the id and the role and link out to Identity; it
// cannot show a name, and inventing a placeholder for one would be worse than
// showing the id.
type OrgMember struct {
	UserID   string    `json:"user_id"`
	RoleID   string    `json:"role_id"`
	RoleSlug string    `json:"role_slug"`
	RoleName string    `json:"role_name"`
	JoinedAt time.Time `json:"joined_at"`
}

// ListOrgMembers returns every member of an organization with its role
// resolved. Ordered oldest-first so the owner, who joined when the org was
// created, reads first.
func (c *Client) ListOrgMembers(ctx context.Context, orgID string) ([]OrgMember, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// LEFT JOIN, not JOIN: a membership whose role row has gone missing is a
	// real (broken) state, and hiding the member would make an operator believe
	// the org has fewer people than it does.
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT m.user_id, m.role_id, COALESCE(r.slug, ''), COALESCE(r.name, ''), m.joined_at
		  FROM organization_members m
		  LEFT JOIN organization_roles r ON r.id = m.role_id
		 WHERE m.organization_id = $1
		 ORDER BY m.joined_at ASC, m.user_id ASC`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list org members: %w", err)
	}
	defer rows.Close()

	members := []OrgMember{}
	for rows.Next() {
		var m OrgMember
		if err := rows.Scan(&m.UserID, &m.RoleID, &m.RoleSlug, &m.RoleName, &m.JoinedAt); err != nil {
			return nil, fmt.Errorf("list org members: scan: %w", err)
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

// OrgMemberRoute is one row of GET /api/v1/organizations/:id/members (PULSE-92
// §3) — id-backend's own shape: organization_id, user_id, role, joined_at,
// last_active_at, and deliberately no name or email (§6 ruling 5: the roster
// stays id-only, matching what id-backend's own equivalent route has always
// returned — its SQL never selected an email, so the field was always the Go
// zero value; see database.OrgMember's own comment for the fuller story).
type OrgMemberRoute struct {
	OrganizationID string     `json:"organization_id"`
	UserID         string     `json:"user_id"`
	Role           string     `json:"role"`
	JoinedAt       time.Time  `json:"joined_at"`
	LastActiveAt   *time.Time `json:"last_active_at"`
}

// orgMemberRouteSelect is the one SELECT behind OrgMemberRoute: the members
// list and the role change's answer (ChangeMemberRoleGuarded) both read through
// it with scanOrgMemberRoute, so a changed member comes back in exactly the
// shape the list gives it. Callers append their own WHERE (and ORDER BY).
const orgMemberRouteSelect = `
		SELECT m.organization_id, m.user_id, COALESCE(r.slug, ''), m.joined_at, m.last_active_at
		  FROM organization_members m
		  LEFT JOIN organization_roles r ON r.id = m.role_id`

// scanOrgMemberRoute scans one orgMemberRouteSelect row.
func scanOrgMemberRoute(scan func(dest ...any) error) (OrgMemberRoute, error) {
	var m OrgMemberRoute
	var lastActive sql.NullTime
	if err := scan(&m.OrganizationID, &m.UserID, &m.Role, &m.JoinedAt, &lastActive); err != nil {
		return OrgMemberRoute{}, err
	}
	if lastActive.Valid {
		m.LastActiveAt = &lastActive.Time
	}
	return m, nil
}

// ListOrgMembersRoute answers GET /api/v1/organizations/:id/members. Ordered
// oldest-first, same as ListOrgMembers, so the owner (who joined when the
// team was created) reads first.
func (c *Client) ListOrgMembersRoute(ctx context.Context, orgID string) ([]OrgMemberRoute, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, orgMemberRouteSelect+`
		 WHERE m.organization_id = $1
		 ORDER BY m.joined_at ASC, m.user_id ASC`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list org members route: %w", err)
	}
	defer rows.Close()

	members := []OrgMemberRoute{}
	for rows.Next() {
		m, err := scanOrgMemberRoute(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("list org members route: scan: %w", err)
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

// BroadcastAudience is what a broadcast would actually reach, counted before
// anything is sent — BOTH of its legs: the organizations it fans out to, and
// the people the operator named one by one.
//
// Recipients and People are deliberately BOTH reported and are not the same
// number. A broadcast fans out per organization, so somebody who belongs to two
// of the selected orgs receives two notifications: Recipients is how many
// notifications get written, People is how many humans see one. Collapsing them
// into a single "people" figure would misstate one or the other, and this
// screen exists precisely so nobody sends to a number they misread.
//
// 🔑 Somebody who is BOTH in a counted organization and named directly is ONE
// person and TWO recipients, and that is not double counting — it is the send.
// The two legs are two events, so iris writes that person two receipts, and the
// composer's "one notification each" sentence is only honest if Recipients says
// two while People says one.
type BroadcastAudience struct {
	Organizations int `json:"organizations"`
	Recipients    int `json:"recipients"`
	People        int `json:"people"`
}

// BroadcastOrgScope names WHICH organizations the org leg covers.
//
// 🔴 It is a named value rather than a slice because there are THREE answers
// and a slice carries two. An empty org_ids list means "every active
// organization" on a plain broadcast and "no organizations at all" on one that
// names people — the send expands an empty list only when nobody was addressed
// directly. A nil-means-everyone sentinel would therefore report the whole
// estate's numbers for a send that will reach one person.
//
// The zero value is NONE, which is the reading that must never happen by
// accident.
type BroadcastOrgScope struct {
	// All counts every active organization and IGNORES IDs. It is the send's
	// "empty org_ids means everyone" rule, resolved by the CALLER, because the
	// condition that rule now carries is visible only in the raw request.
	All bool
	// IDs is the explicit list, read only when All is false.
	IDs []string
}

// CountBroadcastAudience counts what a broadcast to orgs, plus the people named
// in directUserIDs, would reach — in ONE query, over ONE snapshot of
// organization_members.
//
// 🔑 The single query is the point, not an optimisation. People is the DISTINCT
// UNION of the two legs and Recipients is their SUM, so a person on both sides
// has to be recognised as the same row by both numbers; counting the legs
// separately would let them disagree about that person and produce a People
// larger than the humans who exist.
//
// directUserIDs must already be validated members and canonical uuids — user_id
// is a uuid column, so Postgres refuses the whole ANY() comparison on one
// malformed value, and a single typo would cost every other id its answer.
// resolveDirectUsers in the api package is what does that filtering, and the
// send runs the same helper, so the preview cannot disagree with it.
func (c *Client) CountBroadcastAudience(ctx context.Context, orgs BroadcastOrgScope, directUserIDs []string) (BroadcastAudience, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// One pass, each membership row classified twice.
	//
	// "Everyone" is every row in organization_members, exactly as the send
	// expands it through ListActiveOrganizationIDs (PULSE-94 Phase 7: a
	// member row can no longer outlive its team — migration 200's foreign
	// key — so there is nothing left to filter on that account). Explicitly
	// named organizations are counted as named, exactly as the send uses
	// them.
	//
	// ⚠️ The WHERE is not a tidy-up of the FILTERs above it. Without it every
	// row in the table has to be read to decide `in_orgs`, so a preview scoped
	// to two organizations would cost a full scan; with it the planner can
	// reach the rows through the organization and user indexes and OR them.
	// The excluded rows are exactly the ones where both flags are false, which
	// contribute to none of the three aggregates.
	const q = `
		SELECT COUNT(DISTINCT organization_id) FILTER (WHERE in_orgs),
		       COUNT(*)                        FILTER (WHERE in_orgs)
		         + COUNT(DISTINCT user_id)     FILTER (WHERE is_direct),
		       COUNT(DISTINCT user_id)         FILTER (WHERE in_orgs OR is_direct)
		  FROM (
		    SELECT om.organization_id,
		           om.user_id,
		           ($1::boolean OR om.organization_id = ANY($2::uuid[])) AS in_orgs,
		           om.user_id = ANY($3::uuid[])                          AS is_direct
		      FROM organization_members om
		     WHERE $1::boolean
		        OR om.organization_id = ANY($2::uuid[])
		        OR om.user_id = ANY($3::uuid[])
		  ) m`

	// ⚠️ Both arrays are built non-nil on purpose. lib/pq sends a nil slice as
	// SQL NULL, and `x = ANY(NULL)` is NULL rather than false — which happens
	// to fall out right here, and would stop doing so the moment one of these
	// predicates is negated. An empty array is false, which is what the code
	// above reads as if.
	ids := []string{}
	if !orgs.All {
		ids = append(ids, orgs.IDs...)
	}
	direct := append([]string{}, directUserIDs...)

	var a BroadcastAudience
	if err := c.getDB().QueryRowContext(ctx, q, orgs.All, pq.Array(ids), pq.Array(direct)).
		Scan(&a.Organizations, &a.Recipients, &a.People); err != nil {
		return a, fmt.Errorf("count broadcast audience: %w", err)
	}
	return a, nil
}

// ListOrgMemberUserIDs returns the org's member user ids — the §9 mirror
// feed's read. Plain ids, no roles: Iris's mirror is a recipient set, and
// forwarding anything more would be data it has no use for.
func (c *Client) ListOrgMemberUserIDs(ctx context.Context, orgID string) ([]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx,
		`SELECT user_id FROM organization_members WHERE organization_id = $1 ORDER BY user_id`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list org member user ids: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListOrgIDsForUsers maps each of the given user ids to the organizations it
// belongs to, in ONE query. A user id with NO membership is absent from the
// map — absence is the "not a member of any organization" answer.
//
// 🔑 It answers both halves of the direct-targeting leg's job at once:
// existence (is this id a real member of anything?) and fan-out (which orgs'
// audit logs must record that one of their people was notified?). Splitting it
// into an EXISTS check and a later org lookup would be two reads of a table
// that can change between them, i.e. two chances to disagree about the same
// person.
//
// ⚠️ user_id is a UUID column, so every id must already be a canonical uuid
// before it reaches here: Postgres refuses the whole ANY() comparison on one
// malformed value, and a single typo would cost every other id its answer. The
// caller filters first (the same rule the org-id pre-filter follows).
func (c *Client) ListOrgIDsForUsers(ctx context.Context, userIDs []string) (map[string][]string, error) {
	byUser := map[string][]string{}
	if len(userIDs) == 0 {
		return byUser, nil
	}

	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT user_id, organization_id
		  FROM organization_members
		 WHERE user_id = ANY($1)
		 ORDER BY user_id, organization_id`, pq.Array(userIDs))
	if err != nil {
		return nil, fmt.Errorf("list org ids for users: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var userID, orgID string
		if err := rows.Scan(&userID, &orgID); err != nil {
			return nil, fmt.Errorf("list org ids for users: scan: %w", err)
		}
		byUser[userID] = append(byUser[userID], orgID)
	}
	return byUser, rows.Err()
}

// SiteLessOrg is one workspace that has no live site, with the owner to tell (ListSiteLessOrgOwners).
type SiteLessOrg struct {
	OrganizationID string
	OwnerUserID    string
	OwnerJoinedAt  time.Time
}

// UserMembership is one team membership seen from the person's side: which
// team, under what name, in which role. Warden's people list (OPS-16) reads the
// whole set at once, because since PULSE-94 Pulse is the only place teams live
// and Ciphera ID's directory no longer carries them.
type UserMembership struct {
	OrganizationID string `json:"organization_id"`
	Name           string `json:"name"`
	UserID         string `json:"user_id"`
	Role           string `json:"role"`
}

// ListAllMemberships returns every membership with its team name and role slug,
// in one query. LEFT JOINs, as in ListOrgMembers: a membership whose team or
// role row is missing is a real (broken) state and must not disappear from an
// operator's view. Ordered by user, then join time, so a person's teams read in
// the order they joined.
func (c *Client) ListAllMemberships(ctx context.Context) ([]UserMembership, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT m.organization_id, COALESCE(o.name, ''), m.user_id, COALESCE(r.slug, '')
		  FROM organization_members m
		  LEFT JOIN organizations o ON o.id = m.organization_id
		  LEFT JOIN organization_roles r ON r.id = m.role_id
		 ORDER BY m.user_id ASC, m.joined_at ASC, m.organization_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list all memberships: %w", err)
	}
	defer rows.Close()

	out := []UserMembership{}
	for rows.Next() {
		var m UserMembership
		if err := rows.Scan(&m.OrganizationID, &m.Name, &m.UserID, &m.Role); err != nil {
			return nil, fmt.Errorf("list all memberships: scan: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
