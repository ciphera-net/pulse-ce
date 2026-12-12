//go:build community

package ceauth

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
)

// Deleting an account: the person confirms their password (a re-check token for "del"), Pulse erases what it holds
// about them (the same erasure Ciphera ID asks for in Cloud, with the teams they solely own named as in Cloud's
// dashboard), and then the account goes, its sessions, codes and passkeys with it.

// AccountEraser runs Pulse's erasure of a person (cmd/server/community.go wires internal/api's
// InternalEraseUserHandler, the handler Ciphera ID calls in Cloud).
type AccountEraser interface {
	// EraseUser erases userID's data. confirmed names the teams the person agreed to delete with the account. It
	// answers the erasure's own HTTP status and JSON body: 200 erased, 409 teams still to resolve (the body the
	// dashboard reads), anything else a failure.
	EraseUser(ctx context.Context, userID string, confirmed []string) (status int, body []byte, err error)
}

func (s *store) otherActiveAdmins(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.db().QueryRowContext(ctx, `SELECT count(*) FROM users
		WHERE is_instance_admin AND disabled_at IS NULL AND id <> $1`, userID).Scan(&n)
	return n, err
}

func (s *store) deleteUser(ctx context.Context, userID string) error {
	_, err := s.db().ExecContext(ctx, `DELETE FROM users WHERE id = $1`, userID)
	return err
}

type deleteAccountRequest struct {
	ReauthToken         string   `json:"reauth_token"`
	DeleteOrganizations []string `json:"delete_organizations"`
}

func (s *Service) deleteAccount(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	var req deleteAccountRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		reauthRequired(c)
		return
	}
	ctx := c.Request.Context()
	if u.IsInstanceAdmin {
		// * A server with no admin left would ask the next visitor to set it up: refused before the token is spent.
		n, err := s.store.otherActiveAdmins(ctx, u.ID)
		if err != nil {
			slog.Error("ceauth: count admins", "error", err)
			fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
			return
		}
		if n == 0 {
			fail(c, http.StatusConflict, "last_admin", "You are this server's only admin. Make someone else its admin first.")
			return
		}
	}
	if s.opts.Erase == nil {
		fail(c, http.StatusServiceUnavailable, "unavailable", "Deleting an account is not available on this server.")
		return
	}
	if err := s.spendReauth(c, u.ID, purposeDeleteAccount, req.ReauthToken); err != nil {
		reauthRequired(c)
		return
	}
	confirmed := req.DeleteOrganizations
	if confirmed == nil {
		confirmed = []string{}
	}
	status, body, err := s.opts.Erase.EraseUser(ctx, u.ID, confirmed)
	if err != nil {
		slog.Error("ceauth: erase account data", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if status != http.StatusOK {
		// * 409: teams the person solely owns are still to resolve; the dashboard reads this body as it reads Cloud's.
		c.Data(status, "application/json; charset=utf-8", body)
		c.Abort()
		return
	}
	if err := s.store.deleteUser(ctx, u.ID); err != nil {
		slog.Error("ceauth: delete account after its data was erased; a retry finishes it", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	markAllEnded(ctx, s.rdb, u.ID, s.now())
	// * The confirmation to the account's address: the paid edition sends it (alerts_paid.go), the free edition sends
	// * no email (alerts_free.go).
	s.tellAccountDeleted(ctx, u, s.now())
	c.JSON(http.StatusOK, gin.H{"message": "Account deleted"})
}
