package database

import (
	"context"
	"fmt"

	"github.com/lib/pq"
)

// PULSE-91 (design §7 Phase 4, 27-09-2026 log entry): the sole-owner rule
// moves from ciphera-id to Pulse, because the teams it reasons about live
// here now (Phase 1). ListSoleOwnerTeams mirrors ciphera-id's own
// GetSoleOwnerOrganizationsForUser (internal/database/organization.go there,
// ~420-495), adapted to Pulse's role_id → organization_roles.slug model —
// ciphera-id has a plain `role TEXT` column on organization_members; Pulse
// resolves a member's role through organization_roles.slug instead, so every
// predicate below joins that table rather than comparing a column directly.

// SoleOwnerTeam is one team where userID is the ONLY owner — so erasing them
// would leave the team with nobody who can administer it. The caller (see
// internal/api/erase_blockers.go) turns OtherAdmins into the "transfer
// ownership if possible, otherwise delete the team" remedy; this method only
// reads what is true today.
type SoleOwnerTeam struct {
	ID   string
	Name string
	Slug string
	// MemberCount is every member of the team, this user included.
	MemberCount int
	// OtherAdmins is members with role slug 'admin' OTHER than this user.
	OtherAdmins int
	// PromotableAdmins is WHO those admins are (their user ids), oldest
	// membership first — the SAME predicate as OtherAdmins, so the count and
	// the list can never disagree. Never nil: '{}' scans to an empty slice.
	PromotableAdmins []string
}

// ListSoleOwnerTeams returns every team where userID holds the 'owner' role
// and no OTHER member holds 'owner' too.
//
// 🔴 THE ROW FILTER AND THE OtherAdmins PREDICATE ARE DELIBERATELY DIFFERENT
// QUERIES, THE SAME WAY ciphera-id's ORIGINAL DID BEFORE ITS 28-08-2026 FIX
// (and the reason to copy that shape rather than something simpler). The row
// filter asks "is there another OWNER?" (NOT EXISTS, role slug 'owner'); the
// OtherAdmins count and the PromotableAdmins list both ask "is there an ADMIN
// who could be promoted?" (COUNT/array_agg, role slug 'admin'). ciphera-id
// once wrote the row filter and the count with the CHARACTER-FOR-CHARACTER
// SAME predicate — excluding any team that had another owner OR admin. That
// made `OtherAdmins > 0` structurally unreachable (a NOT EXISTS(P) row
// survives only when COUNT(P) = 0 in the same snapshot), so the
// "transfer_ownership" branch was dead code and every refusal said "delete
// your team" even when a live admin could have taken over — AND it let a
// sole owner whose team had only an admin (no second owner) erase their
// account and leave that team with zero owners, unrecoverable, because
// nothing else can ever promote or delete it from the outside. Keeping the
// two predicates asking two different questions is what keeps that bug from
// coming back by two authors independently "simplifying" them back together.
//
// A deleted team cannot appear here at all (PULSE-94 Phase 7: a member row
// cannot outlive its team, migration 200's foreign key) — an owner is never
// blocked by a team Pulse has already destroyed, because there is no row left
// to find one by. Ordered by the team's own creation time, falling back to
// this user's own joined_at on that team, then by id for a stable tie-break.
func (c *Client) ListSoleOwnerTeams(ctx context.Context, userID string) ([]SoleOwnerTeam, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	const q = `
		SELECT
			om.organization_id,
			COALESCE(o.name, '') AS name,
			COALESCE(o.slug, '') AS slug,
			(SELECT COUNT(*) FROM organization_members om2
			  WHERE om2.organization_id = om.organization_id) AS member_count,
			-- Potential transferees: admins other than this user. The row
			-- filter below already guarantees there is no other OWNER, so
			-- this counts exactly the people who could be promoted into the
			-- vacancy — a DIFFERENT question from the row filter's, on
			-- purpose (see the doc comment above).
			(SELECT COUNT(*) FROM organization_members om3
			   JOIN organization_roles r3 ON r3.id = om3.role_id
			  WHERE om3.organization_id = om.organization_id
			    AND om3.user_id != om.user_id
			    AND r3.slug = 'admin') AS other_admins,
			-- ...and WHO they are, so the refusal is actionable rather than
			-- merely informative. Same predicate as the count above, so the
			-- two can never disagree; oldest membership first, since
			-- seniority is the only ordering available without knowing
			-- anything else about the people.
			COALESCE((SELECT array_agg(om5.user_id::text ORDER BY om5.joined_at)
			    FROM organization_members om5
			    JOIN organization_roles r5 ON r5.id = om5.role_id
			   WHERE om5.organization_id = om.organization_id
			     AND om5.user_id != om.user_id
			     AND r5.slug = 'admin'), '{}') AS promotable_admins
		FROM organization_members om
		JOIN organization_roles r ON r.id = om.role_id
		LEFT JOIN organizations o ON o.id = om.organization_id
		WHERE om.user_id = $1
		  AND r.slug = 'owner'
		  -- Only blocked when this user is the LAST owner. Another owner
		  -- already has full authority, so their leaving orphans nothing.
		  AND NOT EXISTS (
			SELECT 1 FROM organization_members om4
			 JOIN organization_roles r4 ON r4.id = om4.role_id
			WHERE om4.organization_id = om.organization_id
			  AND om4.user_id != om.user_id
			  AND r4.slug = 'owner'
		  )
		ORDER BY COALESCE(o.created_at, om.joined_at), om.organization_id`

	rows, err := c.getDB().QueryContext(ctx, q, userID)
	if err != nil {
		return nil, fmt.Errorf("list sole-owner teams: %w", err)
	}
	defer rows.Close()

	var out []SoleOwnerTeam
	for rows.Next() {
		var t SoleOwnerTeam
		if err := rows.Scan(&t.ID, &t.Name, &t.Slug, &t.MemberCount, &t.OtherAdmins,
			pq.Array(&t.PromotableAdmins)); err != nil {
			return nil, fmt.Errorf("scan sole-owner team: %w", err)
		}
		if t.PromotableAdmins == nil {
			t.PromotableAdmins = []string{}
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sole-owner teams: %w", err)
	}
	return out, nil
}
