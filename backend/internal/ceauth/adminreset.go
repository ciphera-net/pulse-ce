//go:build community

package ceauth

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// The server's admin sets a new password for another account, from Team in the dashboard (ruled 10-12-2026:
// the Community Edition sends no email, so a person who forgot their password asks the admin). It is pulse-admin's
// reset-password over HTTP: the same generated password, the same rules, and every session of that person ended
// (Admin.ResetPassword). The password is answered once and kept nowhere: never logged, never cached.
//
//   - Only the server's admin (IsInstanceAdmin) may; a team's owner or admin who is not the server's admin gets 403.
//   - Never one's own account: Account changes one's own password, with the current one.
//   - The admin's own password, asked again (reauth.go): the body carries a single-use re-check token minted for
//     purposeAdminPasswordReset ("apw"), so a stolen session alone cannot take another account over, and a token
//     made for another change (an address, a passkey) is refused here. A missing, spent or expired one answers 401
//     reauth_required, as the change of address does.
//   - The session's access token must come as a bearer token (the dashboard sends one), never a cookie alone, so a
//     page on another site cannot make a signed-in admin's browser reset an account.
//   - Each network address gets adminResetsPerAddress resets in the limiter's window, as the other calls that hash
//     a password do.

// adminResetsPerAddress caps the resets one network address can make in the limiter's window.
const adminResetsPerAddress = 10

type adminResetRequest struct {
	ReauthToken string `json:"reauth_token"`
}

// adminResetPassword is POST /api/v1/auth/admin/users/:id/password with {"reauth_token": "<a token from POST /reauth
// for purpose apw>"}. It answers 200 {"password": "<new>"}.
func (s *Service) adminResetPassword(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	callerID := c.GetString("userID")
	if tokenUser, _, err := sessionOf(s.secret, bearer(c)); err != nil || tokenUser != callerID {
		fail(c, http.StatusUnauthorized, "unauthorized", "Not signed in.")
		return
	}
	ctx := c.Request.Context()
	admin, err := s.IsInstanceAdmin(ctx, callerID)
	if err != nil {
		slog.Error("ceauth: look up the person", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if !admin {
		fail(c, http.StatusForbidden, "forbidden", "Only the server's admin can reset another person's password.")
		return
	}
	target, err := uuid.Parse(c.Param("id"))
	if err != nil {
		fail(c, http.StatusNotFound, "not_found", "No account has this id.")
		return
	}
	if target.String() == callerID {
		fail(c, http.StatusBadRequest, "own_account", "Change your own password in your account settings.")
		return
	}
	// * No body is no re-check token: the same answer as a missing one.
	var req adminResetRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		reauthRequired(c)
		return
	}
	if !s.limiter.allow(ctx, "admin-reset", clientAddress(c), adminResetsPerAddress) {
		fail(c, http.StatusTooManyRequests, "too_many_attempts", "Too many attempts. Try again in a few minutes.")
		return
	}
	// * Spent only once the request is otherwise one the server would carry out, so a refusal above leaves it usable.
	if err := s.spendReauth(c, callerID, purposeAdminPasswordReset, req.ReauthToken); err != nil {
		reauthRequired(c)
		return
	}
	u, err := s.store.userByID(ctx, target.String())
	if err != nil {
		slog.Error("ceauth: look up account", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if u == nil {
		fail(c, http.StatusNotFound, "not_found", "No account has this id.")
		return
	}
	password, err := GeneratePassword()
	if err != nil {
		slog.Error("ceauth: generate a password", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	a := &Admin{store: s.store, rdb: s.rdb, now: s.now}
	if err := a.resetPassword(ctx, u, password); err != nil {
		slog.Error("ceauth: reset a password", "user_id", u.ID, "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	slog.Info("ceauth: the server's admin set a new password for an account; its sessions have ended",
		"admin_id", callerID, "user_id", u.ID)
	c.JSON(http.StatusOK, gin.H{"password": password})
}
