//go:build community

package ceauth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
)

// Sign-up: a person joins a server that is already set up, with an invite link's code (the dashboard's invite page,
// for someone with no account yet) or, when the operator opened it (ALLOW_SIGNUP), without one. The account is made
// and signed in; the dashboard then accepts the invite with POST /api/v1/invite-links/:code/accept, as it does for a
// person who already had an account, so a team is joined in one place only.

// InviteChecker says whether an invite link's code may still be used (internal/api's invite links, wired in
// cmd/server/community.go).
type InviteChecker interface {
	// UsableInvite answers nil, or an *InviteError when the code is unknown, revoked, expired or used up.
	UsableInvite(ctx context.Context, code string) error
}

// InviteError is an invite that cannot be used. Reason is "not_found", "revoked", "expired" or "exhausted", as the
// invite link's own preview says.
type InviteError struct {
	Reason  string
	Message string
}

func (e *InviteError) Error() string { return "ceauth: invite " + e.Reason }

// signupsPerAddress bounds how many accounts one network address may make within failWindow.
const signupsPerAddress = 10

type signupRequest struct {
	InviteCode string `json:"invite_code"`
	Name       string `json:"name"`
	Email      string `json:"email"`
	Password   string `json:"password"`
}

func (s *Service) signup(c *gin.Context) {
	var req signupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "bad_request", "The request could not be read.")
		return
	}
	name, err := checkName(req.Name)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_name", err.Error())
		return
	}
	email, err := checkEmail(req.Email)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_email", err.Error())
		return
	}
	if err := CheckNewPassword(req.Password); err != nil {
		fail(c, http.StatusBadRequest, "invalid_password", capitalise(err.Error())+".")
		return
	}
	ctx := c.Request.Context()
	if n, err := s.store.countUsers(ctx); err != nil {
		slog.Error("ceauth: count accounts", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	} else if n == 0 {
		// * The first account is the server's admin and is made by the set-up, never here.
		fail(c, http.StatusConflict, "setup_required", "This server has no account yet. Open it to make the first one.")
		return
	}
	if req.InviteCode == "" {
		if !s.opts.AllowSignup {
			fail(c, http.StatusForbidden, "invite_required", "Joining this server needs an invite. Ask someone on your team for an invite link.")
			return
		}
	} else {
		if s.opts.Invites == nil {
			fail(c, http.StatusForbidden, "invite_required", "Joining this server needs an invite. Ask someone on your team for an invite link.")
			return
		}
		if err := s.opts.Invites.UsableInvite(ctx, req.InviteCode); err != nil {
			var bad *InviteError
			if errors.As(err, &bad) {
				status := http.StatusGone
				if bad.Reason == "not_found" {
					status = http.StatusNotFound
				}
				c.AbortWithStatusJSON(status, gin.H{"error": bad.Message, "code": "invite_unusable", "reason": bad.Reason})
				return
			}
			slog.Error("ceauth: check invite", "error", err)
			fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
			return
		}
	}
	if !s.limiter.allow(ctx, "signup", clientAddress(c), signupsPerAddress) {
		fail(c, http.StatusTooManyRequests, "too_many_attempts", "Too many attempts. Try again in a few minutes.")
		return
	}
	hash, err := HashPassword(ctx, req.Password)
	if err != nil {
		slog.Error("ceauth: hash password", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	u, err := insertUser(ctx, s.store.db(), email, name, hash, randomSeed(), false)
	switch {
	case errors.Is(err, errEmailTaken):
		fail(c, http.StatusConflict, "email_taken", "An account with this email address already exists. Sign in instead.")
		return
	case err != nil:
		slog.Error("ceauth: create account", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	s.openSession(c, u, http.StatusCreated, signInNewAccount, "")
}
