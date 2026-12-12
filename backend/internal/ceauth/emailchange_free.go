//go:build community && !paid

package ceauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

// A person changes their own address in the free Community Edition (ruled 10-12-2026: themselves, with their
// password). The free edition sends no email, so there is no link to the new address: with the password asked again
// (a re-check token for "eml"), the change applies at once. The session that made it stays signed in, and every other
// session of the person ends, as "Sign out everywhere else" ends them: whoever else held one may have held the old
// address with it. A typo is the server admin's to fix (pulse-admin set-email). The new address is not marked
// confirmed, since nothing in the free edition can confirm one. The paid edition's link flow is emaillinks.go.

// errAccountGone is an account turned off or deleted between the request's checks and its change.
var errAccountGone = errors.New("ceauth: the account is off or gone")

// mountEmailRoutes registers the free edition's one route for an address: the change itself. The paid edition's reset
// by email, its confirmation link and the calls about a pending change are not mounted, so they answer the router's
// 404.
func (s *Service) mountEmailRoutes(_, signedIn *gin.RouterGroup) {
	signedIn.POST("/user/email/request", s.requestEmailChange)
}

type emailChangeRequest struct {
	NewEmail    string `json:"new_email"`
	ReauthToken string `json:"reauth_token"`
}

// requestEmailChange spends the password's re-check token, checks the new address (valid, not the current one, not
// another account's), and changes it at once, keeping the caller's session. It answers 200
// {"status":"changed","email":<the new address>}.
func (s *Service) requestEmailChange(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	var req emailChangeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "bad_request", "The request could not be read.")
		return
	}
	if err := s.spendReauth(c, u.ID, purposeEmailChange, req.ReauthToken); err != nil {
		reauthRequired(c)
		return
	}
	newEmail, err := checkEmail(req.NewEmail)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_email", "Enter a valid email address.")
		return
	}
	if strings.EqualFold(newEmail, u.Email) {
		fail(c, http.StatusBadRequest, "same_email", "Your account already uses that address.")
		return
	}
	ctx := c.Request.Context()
	if other, err := s.store.userByEmail(ctx, newEmail); err != nil {
		slog.Error("ceauth: look up account", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	} else if other != nil {
		fail(c, http.StatusConflict, "email_taken", "That address is already in use on another account.")
		return
	}
	// * The caller's session, which stays signed in: spendReauth has just read it from the bearer token.
	keep := s.currentSession(c)
	if keep == "" {
		fail(c, http.StatusUnauthorized, "unauthorized", "Not signed in.")
		return
	}
	now := s.now()
	ended, err := s.store.changeEmailNow(ctx, u.ID, newEmail, keep, now)
	switch {
	case errors.Is(err, errEmailTaken):
		fail(c, http.StatusConflict, "email_taken", "That address is already in use on another account.")
		return
	case errors.Is(err, errAccountGone):
		fail(c, http.StatusUnauthorized, "unauthorized", "Not signed in.")
		return
	case err != nil:
		slog.Error("ceauth: change an email address", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	// * The other sessions' access tokens stop at once (each session's mark, which the API's middleware reads); the
	// * caller's session has none, so its token keeps working.
	for _, sid := range ended {
		markSessionEnded(ctx, s.rdb, sid)
	}
	c.JSON(http.StatusOK, gin.H{"status": "changed", "email": newEmail})
}

// changeEmailNow moves the account to newEmail and ends every other session of the person than keep, in one
// transaction so that neither lands alone, and answers the sessions it ended. A change pending from the paid edition's
// link flow (an install that ran it before) is dropped with it.
func (s *store) changeEmailNow(ctx context.Context, userID, newEmail, keep string, now time.Time) ([]string, error) {
	tx, err := s.db().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("ceauth: change an email address: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE users SET email = $2, email_verified_at = NULL, updated_at = now()
		WHERE id = $1 AND disabled_at IS NULL`, userID, newEmail)
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		return nil, errEmailTaken
	}
	if err != nil {
		return nil, fmt.Errorf("ceauth: change an email address: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, fmt.Errorf("ceauth: change an email address: %w", err)
	} else if n == 0 {
		return nil, errAccountGone
	}
	rows, err := tx.QueryContext(ctx, `UPDATE user_sessions SET revoked_at = $2, revoked_reason = $3
		WHERE user_id = $1 AND revoked_at IS NULL AND id <> $4 RETURNING id`, userID, now, "email_changed", keep)
	if err != nil {
		return nil, fmt.Errorf("ceauth: end the other sessions after an email change: %w", err)
	}
	var ended []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("ceauth: end the other sessions after an email change: %w", err)
		}
		ended = append(ended, sid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ceauth: end the other sessions after an email change: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM email_changes WHERE user_id = $1`, userID); err != nil {
		return nil, fmt.Errorf("ceauth: drop a pending email change: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("ceauth: change an email address: %w", err)
	}
	return ended, nil
}
