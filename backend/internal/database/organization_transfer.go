package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// PULSE-92 Phase 5 (an internal note
// §4): the guarded ownership transfer both the customer route
// (POST /api/v1/organizations/:id/transfer-ownership) and the operator route
// (POST /internal/admin/orgs/:id/transfer-ownership, reached from Warden) use.
//
// 🔴 EVERY PRECONDITION IS CHECKED INSIDE ONE TRANSACTION, AND THE DECISIVE
// ONE IS IN THE SQL ITSELF — ported from ciphera-id's
// internal/database/organization_transfer.go, whose own comment records why:
// reading roles and then writing in a second statement is a TOCTOU race, and a
// membership sync (or a second concurrent transfer) can change a role between
// the read and the write. Every organization_members row for the team is
// locked FOR UPDATE first, so two concurrent transfers on the same team
// serialise rather than interleave, and the decisive UPDATE always carries its
// own role_id predicate rather than trusting the Go-side read.
//
// 🔑 SCHEMA DIFFERENCE FROM CIPHERA ID: id-backend's organization_members.role
// is a plain text column ('owner'/'admin'/'member') compared directly. Pulse's
// is role_id, a uuid FK into organization_roles — a table seeded PER
// ORGANIZATION (seedBuiltinRolesTx, at team creation). Every role compare
// here therefore resolves the org's own 'owner'/'admin'/'member' role ids
// from organization_roles first, INSIDE the same transaction, and compares
// role_id values — never role NAMES — from that point on.

var (
	// ErrOrgNotFound means the organization id does not exist (or is
	// tombstoned). Distinct from every refusal below, because "no such team"
	// and "I will not do that" must reach a caller as different answers.
	ErrOrgNotFound = errors.New("organization not found")

	// ErrTargetNotMember means the target holds no membership row in this
	// organization at all.
	ErrTargetNotMember = errors.New("target is not a member of this organization")

	// ErrTargetNotAdmin means the target is a member but not an admin —
	// the OPERATOR path only ever promotes an admin (design §4.2: an operator
	// handing ownership to an arbitrary member would be a trust decision on
	// the customer's behalf). Also covers the target already BEING the owner,
	// which is a no-op dressed as an action.
	ErrTargetNotAdmin = errors.New("target is not an admin of this organization")

	// ErrOrgHasAnotherOwner means the organization has more than one owner
	// row — a state that should not exist, but the demotion statement is
	// written `WHERE role_id = ownerRoleID`, which would otherwise silently
	// demote all of them. Refusing beats guessing which one was meant.
	ErrOrgHasAnotherOwner = errors.New("organization already has another owner")

	// ErrCallerNotOwner means the CUSTOMER path's caller no longer holds the
	// owner role by the time the guarded transaction runs it — the exact race
	// the lock exists to catch (the pre-transaction role check in the handler
	// is advisory; this is the enforcement).
	ErrCallerNotOwner = errors.New("caller is not the owner of this organization")
)

// OwnershipTransfer is what a guarded transfer actually did.
type OwnershipTransfer struct {
	OrganizationID string
	// FromUserID is the demoted owner. Empty when the organization had none —
	// see FilledVacancy (the operator path only).
	FromUserID string
	ToUserID   string
	// FilledVacancy is true only on the OPERATOR path, when the organization
	// had NO owner at all before the transfer (the signature of a previously
	// fixed sole-owner-blocker bug in ciphera-id — see PromoteAdminToOwner's
	// own comment). The customer path can never observe this: its caller must
	// already BE the owner to reach the guarded transaction at all.
	FilledVacancy bool
}

// orgRoleIDsTx resolves an organization's builtin owner/admin/member role ids
// by slug, INSIDE the given transaction — both transfer paths below need this
// before they can compare a membership row's role_id against "is this the
// owner role", since role_id is per-organization, not a shared constant.
func orgRoleIDsTx(ctx context.Context, tx *sql.Tx, orgID string) (ownerID, adminID, memberID string, err error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT slug, id FROM organization_roles WHERE organization_id = $1 AND slug IN ('owner', 'admin', 'member')`,
		orgID)
	if err != nil {
		return "", "", "", fmt.Errorf("resolve org role ids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var slug, id string
		if err := rows.Scan(&slug, &id); err != nil {
			return "", "", "", fmt.Errorf("resolve org role ids: scan: %w", err)
		}
		switch slug {
		case "owner":
			ownerID = id
		case "admin":
			adminID = id
		case "member":
			memberID = id
		}
	}
	if err := rows.Err(); err != nil {
		return "", "", "", fmt.Errorf("resolve org role ids: %w", err)
	}
	if ownerID == "" || adminID == "" || memberID == "" {
		return "", "", "", fmt.Errorf("resolve org role ids: organization %s is missing a builtin role (owner=%q admin=%q member=%q)",
			orgID, ownerID, adminID, memberID)
	}
	return ownerID, adminID, memberID, nil
}

// orgMembershipRow is one locked organization_members row, read by both
// guarded transfers below.
type orgMembershipRow struct {
	userID string
	roleID string
}

// lockOrgMembershipsTx locks every membership row for orgID FOR UPDATE, so
// two concurrent transfers (or a transfer racing a member mutation) on the
// same team serialise rather than interleave.
func lockOrgMembershipsTx(ctx context.Context, tx *sql.Tx, orgID string) ([]orgMembershipRow, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT user_id, role_id FROM organization_members WHERE organization_id = $1 FOR UPDATE`, orgID)
	if err != nil {
		return nil, fmt.Errorf("lock memberships: %w", err)
	}
	defer rows.Close()
	var out []orgMembershipRow
	for rows.Next() {
		var m orgMembershipRow
		if err := rows.Scan(&m.userID, &m.roleID); err != nil {
			return nil, fmt.Errorf("lock memberships: scan: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// orgExistsTx checks the organization exists, BEFORE the membership lock, so
// an unknown id is never reported as "not a member" — which would send a
// caller looking for a person who was never the problem.
func orgExistsTx(ctx context.Context, tx *sql.Tx, orgID string) error {
	var exists string
	err := tx.QueryRowContext(ctx, `
		SELECT id FROM organizations WHERE id = $1`,
		orgID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrOrgNotFound
	}
	if err != nil {
		return fmt.Errorf("load organization: %w", err)
	}
	return nil
}

// TransferOwnershipGuarded is the CUSTOMER path (§3, §4): the caller — already
// checked to be the current owner before the transaction — hands ownership to
// TARGET, an existing member of any role. Every precondition is re-checked
// inside the transaction: the caller must STILL be the sole owner (a race
// loses to ErrCallerNotOwner) and the target must STILL be a member
// (ErrTargetNotMember). Ends with exactly one owner or the whole transaction
// is abandoned.
func (c *Client) TransferOwnershipGuarded(ctx context.Context, orgID, callerID, targetUserID string) (OwnershipTransfer, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	out := OwnershipTransfer{OrganizationID: orgID, ToUserID: targetUserID}

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return out, fmt.Errorf("transfer ownership: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := orgExistsTx(ctx, tx, orgID); err != nil {
		return out, err
	}
	ownerRoleID, _, memberRoleID, err := orgRoleIDsTx(ctx, tx, orgID)
	if err != nil {
		return out, err
	}
	memberships, err := lockOrgMembershipsTx(ctx, tx, orgID)
	if err != nil {
		return out, err
	}

	var owners []string
	targetFound := false
	for _, m := range memberships {
		if m.roleID == ownerRoleID {
			owners = append(owners, m.userID)
		}
		if m.userID == targetUserID {
			targetFound = true
		}
	}
	switch {
	case !targetFound:
		return out, ErrTargetNotMember
	case len(owners) != 1 || owners[0] != callerID:
		// The caller is no longer the sole owner — somebody else transferred,
		// left, or was promoted between the handler's own read and this
		// transaction. Refuse rather than guess.
		return out, ErrCallerNotOwner
	}
	out.FromUserID = callerID

	// The decisive demotion: `AND role_id = ownerRoleID` is the guard, not the
	// Go-side check above — affected rows must be exactly one.
	res, err := tx.ExecContext(ctx, `
		UPDATE organization_members SET role_id = $3
		 WHERE organization_id = $1 AND user_id = $2 AND role_id = $4`,
		orgID, callerID, memberRoleID, ownerRoleID)
	if err != nil {
		return out, fmt.Errorf("demote caller: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return out, fmt.Errorf("demote caller rows: %w", err)
	} else if n != 1 {
		return out, fmt.Errorf("%w: demote affected %d rows, expected exactly 1", ErrCallerNotOwner, n)
	}

	res, err = tx.ExecContext(ctx, `
		UPDATE organization_members SET role_id = $3
		 WHERE organization_id = $1 AND user_id = $2`,
		orgID, targetUserID, ownerRoleID)
	if err != nil {
		return out, fmt.Errorf("promote target: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return out, fmt.Errorf("promote target rows: %w", err)
	} else if n != 1 {
		return out, fmt.Errorf("%w: promote affected %d rows, expected exactly 1 — the target's "+
			"membership changed during the transfer; nothing was committed", ErrTargetNotMember, n)
	}

	if err := assertExactlyOneOwnerTx(ctx, tx, orgID, ownerRoleID); err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("transfer ownership: commit: %w", err)
	}
	return out, nil
}

// PromoteAdminToOwner is the OPERATOR path (§3, §4; ported from
// ciphera-id/internal/database/organization_transfer.go's PromoteAdminToOwner,
// same guard shape, resolved against Pulse's role_id schema): atomically makes
// an ADMIN the organization's owner, demoting the incumbent to 'member'. Never
// promotes a plain member — see ErrTargetNotAdmin's own doc for why.
func (c *Client) PromoteAdminToOwner(ctx context.Context, orgID, toUserID string) (OwnershipTransfer, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	out := OwnershipTransfer{OrganizationID: orgID, ToUserID: toUserID}

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return out, fmt.Errorf("promote admin to owner: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := orgExistsTx(ctx, tx, orgID); err != nil {
		return out, err
	}
	ownerRoleID, adminRoleID, memberRoleID, err := orgRoleIDsTx(ctx, tx, orgID)
	if err != nil {
		return out, err
	}
	memberships, err := lockOrgMembershipsTx(ctx, tx, orgID)
	if err != nil {
		return out, err
	}

	var owners []string
	targetFound := false
	targetRoleID := ""
	for _, m := range memberships {
		if m.roleID == ownerRoleID {
			owners = append(owners, m.userID)
		}
		if m.userID == toUserID {
			targetFound = true
			targetRoleID = m.roleID
		}
	}
	switch {
	case !targetFound:
		return out, ErrTargetNotMember
	case targetRoleID != adminRoleID:
		return out, ErrTargetNotAdmin
	case len(owners) > 1:
		return out, ErrOrgHasAnotherOwner
	}

	if len(owners) == 1 {
		out.FromUserID = owners[0]
		if _, err := tx.ExecContext(ctx, `
			UPDATE organization_members SET role_id = $3
			 WHERE organization_id = $1 AND user_id = $2 AND role_id = $4`,
			orgID, out.FromUserID, memberRoleID, ownerRoleID); err != nil {
			return out, fmt.Errorf("demote owner: %w", err)
		}
	} else {
		out.FilledVacancy = true
	}

	// 🔴 `AND role_id = adminRoleID` is the enforcement, not the Go-side check
	// above. Rows affected must be exactly one; anything else means the
	// target's role moved during the transfer and nothing is committed.
	res, err := tx.ExecContext(ctx, `
		UPDATE organization_members SET role_id = $3
		 WHERE organization_id = $1 AND user_id = $2 AND role_id = $4`,
		orgID, toUserID, ownerRoleID, adminRoleID)
	if err != nil {
		return out, fmt.Errorf("promote admin: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return out, fmt.Errorf("promote admin rows: %w", err)
	}
	if n != 1 {
		return out, fmt.Errorf("%w: promote affected %d rows, expected exactly 1 — the target's role "+
			"changed during the transfer; nothing was committed", ErrTargetNotAdmin, n)
	}

	if err := assertExactlyOneOwnerTx(ctx, tx, orgID, ownerRoleID); err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("promote admin to owner: commit: %w", err)
	}
	return out, nil
}

// assertExactlyOneOwnerTx is the belt-and-braces check both guarded transfers
// run before commit. Every branch above should already guarantee it — which
// is why this asserts rather than corrects.
func assertExactlyOneOwnerTx(ctx context.Context, tx *sql.Tx, orgID, ownerRoleID string) error {
	var ownerCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM organization_members WHERE organization_id = $1 AND role_id = $2`,
		orgID, ownerRoleID).Scan(&ownerCount); err != nil {
		return fmt.Errorf("verify owner count: %w", err)
	}
	if ownerCount != 1 {
		return fmt.Errorf("after the transfer the organization would have %d owners, "+
			"expected exactly 1 — nothing was committed", ownerCount)
	}
	return nil
}
