package database

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// R34 (an internal note §3c): the owner
// changes a member's role after they joined. Until this existed the only
// writes of organization_members.role_id were team creation, invite accept and
// the two ownership transfers (organization_transfer.go), so making an admin a
// member meant removing them and sending a member link.
//
// 🔴 SAME GUARD SHAPE AS TransferOwnershipGuarded, for the same reason: every
// precondition is checked INSIDE one transaction, after every membership row of
// the team is locked FOR UPDATE, and the decisive UPDATE carries its own
// role_id predicate. A change racing a transfer (or a second change) on the
// same team serialises behind that lock instead of interleaving with it: a
// transfer that made the target the owner is seen here as ErrTargetIsOwner,
// one that took ownership away from the caller as ErrCallerNotOwner. The
// handler's checks before the call are advisory; these are the enforcement.
//
// Roles are compared by role_id, never by name, exactly as the transfers do:
// role_id is per organization (organization_roles is seeded per team), so the
// team's own admin and member ids are resolved inside the transaction first.

var (
	// ErrTargetIsOwner means the target holds the owner role, or is the caller
	// (who must be the owner). Ownership moves only through a transfer, which
	// keeps exactly one owner; changing the owner's own role here would leave
	// the team with none.
	ErrTargetIsOwner = errors.New("target is the owner of this organization")

	// ErrRoleNotAssignable means the requested role is not one of this
	// organization's two assignable built-in roles, admin and member: another
	// organization's role, the owner role, or no role at all.
	ErrRoleNotAssignable = errors.New("role is not assignable to a member")
)

// MemberRoleChange is what ChangeMemberRoleGuarded found and did.
type MemberRoleChange struct {
	// FromRole and ToRole are role slugs; ToRole is admin or member.
	FromRole string
	ToRole   string
	// ToPermissions is the new role's permission set, as its row stores it.
	ToPermissions []string
	// Changed is false when the member already held the role: nothing was
	// written.
	Changed bool
	// Member is the target as GET /api/v1/organizations/:id/members lists
	// them (orgMemberRouteSelect), read inside the transaction after the write.
	Member OrgMemberRoute
}

// ChangeMemberRoleGuarded gives targetUserID, a member of orgID who is not its
// owner, the role roleID, which must be the organization's built-in admin or
// member role. callerID must hold the owner role when the transaction runs.
// Asking for the role the target already holds is a no-op (Changed=false).
//
// Errors: ErrOrgNotFound, ErrCallerNotOwner, ErrTargetNotMember,
// ErrTargetIsOwner and ErrRoleNotAssignable are refusals, checked in that
// order; anything else is a failure, and nothing is committed either way.
func (c *Client) ChangeMemberRoleGuarded(ctx context.Context, orgID, callerID, targetUserID, roleID string) (MemberRoleChange, error) {
	// The ids are compared in Go against what Postgres returns, which is the
	// canonical lower-case form, so they are put in that form first: an
	// upper-case id would otherwise match no row and read as "not a member".
	caller, okCaller := canonicalUUID(callerID)
	target, okTarget := canonicalUUID(targetUserID)
	role, okRole := canonicalUUID(roleID)

	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return MemberRoleChange{}, fmt.Errorf("change member role: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := orgExistsTx(ctx, tx, orgID); err != nil {
		return MemberRoleChange{}, err
	}
	ownerRoleID, adminRoleID, memberRoleID, err := orgRoleIDsTx(ctx, tx, orgID)
	if err != nil {
		return MemberRoleChange{}, err
	}
	memberships, err := lockOrgMembershipsTx(ctx, tx, orgID)
	if err != nil {
		return MemberRoleChange{}, err
	}

	callerRoleID, targetRoleID, targetFound := "", "", false
	for _, m := range memberships {
		if okCaller && m.userID == caller {
			callerRoleID = m.roleID
		}
		if okTarget && m.userID == target {
			targetRoleID, targetFound = m.roleID, true
		}
	}
	switch {
	case callerRoleID != ownerRoleID:
		return MemberRoleChange{}, ErrCallerNotOwner
	case !targetFound:
		return MemberRoleChange{}, ErrTargetNotMember
	case target == caller || targetRoleID == ownerRoleID:
		return MemberRoleChange{}, ErrTargetIsOwner
	case !okRole || (role != adminRoleID && role != memberRoleID):
		return MemberRoleChange{}, ErrRoleNotAssignable
	}

	var toRole string
	var toPermissions []string
	var toBuiltin bool
	if err := tx.QueryRowContext(ctx,
		`SELECT slug, is_builtin, permissions FROM organization_roles WHERE id = $1`, role,
	).Scan(&toRole, &toBuiltin, pq.Array(&toPermissions)); err != nil {
		return MemberRoleChange{}, fmt.Errorf("change member role: read the new role: %w", err)
	}
	// orgRoleIDsTx resolves by slug; a role a member may be GIVEN must also be
	// a built-in, not merely a row that happens to carry the slug.
	if !toBuiltin {
		return MemberRoleChange{}, ErrRoleNotAssignable
	}
	var fromRole string
	if err := tx.QueryRowContext(ctx,
		`SELECT slug FROM organization_roles WHERE id = $1`, targetRoleID,
	).Scan(&fromRole); err != nil {
		return MemberRoleChange{}, fmt.Errorf("change member role: read the current role: %w", err)
	}

	changed := false
	if targetRoleID != role {
		// `AND role_id = $4` is the guard: the row must still hold the role the
		// checks above were made against (it cannot be the owner's).
		res, err := tx.ExecContext(ctx, `
			UPDATE organization_members SET role_id = $3
			 WHERE organization_id = $1 AND user_id = $2 AND role_id = $4`,
			orgID, target, role, targetRoleID)
		if err != nil {
			return MemberRoleChange{}, fmt.Errorf("change member role: update: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return MemberRoleChange{}, fmt.Errorf("change member role: rows affected: %w", err)
		}
		if n != 1 {
			return MemberRoleChange{}, fmt.Errorf("change member role: the update affected %d rows, expected exactly 1; nothing was committed", n)
		}
		changed = true
	}

	member, err := scanOrgMemberRoute(tx.QueryRowContext(ctx, orgMemberRouteSelect+`
		 WHERE m.organization_id = $1 AND m.user_id = $2`, orgID, target).Scan)
	if err != nil {
		return MemberRoleChange{}, fmt.Errorf("change member role: read the member back: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return MemberRoleChange{}, fmt.Errorf("change member role: commit: %w", err)
	}
	return MemberRoleChange{
		FromRole:      fromRole,
		ToRole:        toRole,
		ToPermissions: toPermissions,
		Changed:       changed,
		Member:        member,
	}, nil
}

// canonicalUUID returns s in the canonical lower-case hyphenated form, and
// false when s is not a UUID at all.
func canonicalUUID(s string) (string, bool) {
	u, err := uuid.Parse(s)
	if err != nil {
		return "", false
	}
	return u.String(), true
}
