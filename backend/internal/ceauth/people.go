//go:build community

package ceauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// A team's people, plainly (Community Edition plan §19, "Vault and team names"). Cloud seals each member's name and,
// for the team's owners and admins, their address, browser to browser (internal/api team names and team emails); a
// Community Edition server keeps both readable (plan §9), so it answers them itself, to the same people:
//
//   - only a member of the path's team is answered; anybody else gets the members route's own 404, so the route says
//     nothing about a team the caller is not in;
//   - every member's name, as the account holds it (an empty name is no name: the dashboard shows its own word);
//   - every member's address only while the caller is an owner or admin of that team (R74), and `addresses` says so.
//
// The dashboard reads it through community/lib/team-names/provider.tsx. Former members are not answered yet: this
// server keeps no record of who left a team, and the dashboard names an unknown person with its own word.

type personJSON struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email,omitempty"`
	Former      bool   `json:"former"`
}

// MountTeamPeople mounts GET /:id/people on g, the dashboard's /api/v1/organizations group, behind its sign-in and
// rate-limit middleware.
func (s *Service) MountTeamPeople(g *gin.RouterGroup) {
	g.GET("/:id/people", s.teamPeople)
}

func (s *Service) teamPeople(c *gin.Context) {
	teamID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Not found."})
		return
	}
	caller, err := uuid.Parse(c.GetString("userID"))
	if err != nil {
		fail(c, http.StatusUnauthorized, "unauthorized", "Not signed in.")
		return
	}
	ctx := c.Request.Context()
	role, member, err := s.store.memberRole(ctx, teamID.String(), caller.String())
	if err != nil {
		slog.Error("ceauth: read a team member's role", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if !member {
		c.JSON(http.StatusNotFound, gin.H{"error": "Not found."})
		return
	}
	people, err := s.store.teamPeople(ctx, teamID.String())
	if err != nil {
		slog.Error("ceauth: read a team's people", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	addresses := role == "owner" || role == "admin"
	out := make([]personJSON, 0, len(people))
	for _, p := range people {
		v := personJSON{UserID: p.id, DisplayName: p.name}
		if addresses {
			v.Email = p.email
		}
		out = append(out, v)
	}
	// * Names and addresses: never kept by a browser cache or a proxy.
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"people": out, "addresses": addresses})
}

type teamPerson struct{ id, name, email string }

// memberRole answers the caller's role in the team (its slug), and whether they are a member at all. The same rule as
// the members route (internal/database GetOrgMemberRoleSlug): a deleted account is no member.
func (s *store) memberRole(ctx context.Context, teamID, userID string) (string, bool, error) {
	var slug string
	err := s.db().QueryRowContext(ctx, `
		SELECT COALESCE(r.slug, '')
		  FROM organization_members m
		  LEFT JOIN organization_roles r ON r.id = m.role_id
		 WHERE m.organization_id = $1 AND m.user_id = $2
		   AND NOT EXISTS (SELECT 1 FROM deleted_users d WHERE d.user_id = m.user_id)`, teamID, userID).Scan(&slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("ceauth: member role: %w", err)
	}
	return slug, true, nil
}

// teamPeople answers every member of the team with an account on this server, in the order they joined.
func (s *store) teamPeople(ctx context.Context, teamID string) ([]teamPerson, error) {
	rows, err := s.db().QueryContext(ctx, `
		SELECT u.id::text, u.display_name, u.email
		  FROM organization_members m
		  JOIN users u ON u.id = m.user_id
		 WHERE m.organization_id = $1
		   AND NOT EXISTS (SELECT 1 FROM deleted_users d WHERE d.user_id = m.user_id)
		 ORDER BY m.joined_at, u.id`, teamID)
	if err != nil {
		return nil, fmt.Errorf("ceauth: team people: %w", err)
	}
	defer rows.Close()
	var out []teamPerson
	for rows.Next() {
		var p teamPerson
		if err := rows.Scan(&p.id, &p.name, &p.email); err != nil {
			return nil, fmt.Errorf("ceauth: team people: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
