//go:build community

package ceauth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// The account settings' calls: the sessions list (Ciphera ID calls a signed-in browser a "device"; here each open
// session is one), the name, the picture's seed, the security-alert switches and the password. The shapes are the
// ones the dashboard reads (lib/api/devices.ts, lib/api/user.ts, lib/api/avatar.ts).

// --- the database ---

type sessionRow struct {
	ID         string
	Device     string
	CreatedAt  time.Time
	LastUsedAt time.Time
}

func (s *store) openSessions(ctx context.Context, userID string, now time.Time) ([]sessionRow, error) {
	rows, err := s.db().QueryContext(ctx, `SELECT id, device, created_at, last_used_at FROM user_sessions
		WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > $2 ORDER BY last_used_at DESC`, userID, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionRow
	for rows.Next() {
		var r sessionRow
		if err := rows.Scan(&r.ID, &r.Device, &r.CreatedAt, &r.LastUsedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// endOthers ends every open session of userID but keep, and answers how many it ended.
func (s *store) endOthers(ctx context.Context, userID, keep, reason string, now time.Time) (int64, error) {
	res, err := s.db().ExecContext(ctx, `UPDATE user_sessions SET revoked_at = $3, revoked_reason = $4
		WHERE user_id = $1 AND id <> $2 AND revoked_at IS NULL`, userID, keep, now, reason)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *store) setDisplayName(ctx context.Context, userID, name string) error {
	_, err := s.db().ExecContext(ctx, `UPDATE users SET display_name = $2, updated_at = NOW() WHERE id = $1`, userID, name)
	return err
}

func (s *store) setAvatarSeed(ctx context.Context, userID, seed string) error {
	_, err := s.db().ExecContext(ctx, `UPDATE users SET avatar_seed = $2, updated_at = NOW() WHERE id = $1`, userID, seed)
	return err
}

func (s *store) setAlerts(ctx context.Context, userID string, login, password, twoFactor bool) error {
	_, err := s.db().ExecContext(ctx, `UPDATE users SET login_alerts = $2, password_alerts = $3, two_factor_alerts = $4,
		updated_at = NOW() WHERE id = $1`, userID, login, password, twoFactor)
	return err
}

// --- the sessions list ---

type deviceJSON struct {
	ID           string    `json:"id"`
	DisplayHint  string    `json:"display_hint"`
	IsCurrent    bool      `json:"is_current"`
	Legacy       bool      `json:"legacy"`
	Apps         []string  `json:"apps"`
	SignedInAt   time.Time `json:"signed_in_at"`
	LastActiveAt time.Time `json:"last_active_at"`
	Sessions     int       `json:"sessions"`
	FirstSeenAt  time.Time `json:"first_seen_at"`
	LastSeenAt   time.Time `json:"last_seen_at"`
}

// currentSession is the session of the request's access token, or "".
func (s *Service) currentSession(c *gin.Context) string {
	_, sid, err := sessionOf(s.secret, bearer(c))
	if err != nil {
		return ""
	}
	return sid
}

// listDevices answers the person's open sessions, the most recently used first.
func (s *Service) listDevices(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	rows, err := s.store.openSessions(c.Request.Context(), u.ID, s.now())
	if err != nil {
		slog.Error("ceauth: list sessions", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	current := s.currentSession(c)
	out := make([]deviceJSON, 0, len(rows))
	for _, r := range rows {
		hint := r.Device
		if hint == "" {
			hint = "Unknown browser"
		}
		out = append(out, deviceJSON{ID: r.ID, DisplayHint: hint, IsCurrent: r.ID == current, Apps: []string{"pulse-app"},
			SignedInAt: r.CreatedAt, LastActiveAt: r.LastUsedAt, Sessions: 1, FirstSeenAt: r.CreatedAt, LastSeenAt: r.LastUsedAt})
	}
	c.JSON(http.StatusOK, gin.H{"devices": out, "current_device_known": current != ""})
}

// signOutDevice ends one of the person's sessions.
func (s *Service) signOutDevice(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	sid := c.Param("id")
	if _, err := uuid.Parse(sid); err != nil {
		fail(c, http.StatusNotFound, "not_found", "No such session.")
		return
	}
	ctx := c.Request.Context()
	if err := s.store.endSession(ctx, u.ID, sid, "ended_by_user", s.now()); err != nil {
		if errors.Is(err, errNoSession) {
			fail(c, http.StatusNotFound, "not_found", "No such session.")
			return
		}
		slog.Error("ceauth: end session", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	markSessionEnded(ctx, s.rdb, sid)
	c.JSON(http.StatusOK, gin.H{"message": "Signed out", "sessions_revoked": 1, "this_device": sid == s.currentSession(c)})
}

// signOutOthers ends every session of the person but this one.
func (s *Service) signOutOthers(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	current := s.currentSession(c)
	if current == "" {
		fail(c, http.StatusConflict, "current_device_unknown", "This browser's session could not be read. Sign in again first.")
		return
	}
	ctx := c.Request.Context()
	n, err := s.store.endOthers(ctx, u.ID, current, "ended_by_user", s.now())
	if err != nil {
		slog.Error("ceauth: end the other sessions", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	// * The other sessions' access tokens stop at once (the per-person mark); this one refreshes by itself.
	markAllEnded(ctx, s.rdb, u.ID, s.now())
	c.JSON(http.StatusOK, gin.H{"message": "Signed out of every other session", "sessions_revoked": n})
}

// --- the profile ---

type displayNameRequest struct {
	DisplayName string `json:"display_name"`
}

func (s *Service) setDisplayName(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	var req displayNameRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "bad_request", "The request could not be read.")
		return
	}
	name, err := checkName(req.DisplayName)
	if err != nil {
		fail(c, http.StatusBadRequest, "bad_name", err.Error())
		return
	}
	if err := s.store.setDisplayName(c.Request.Context(), u.ID, name); err != nil {
		slog.Error("ceauth: set name", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	c.JSON(http.StatusOK, gin.H{"display_name": name})
}

func (s *Service) newAvatarSeed(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	seed := randomSeed()
	if err := s.store.setAvatarSeed(c.Request.Context(), u.ID, seed); err != nil {
		slog.Error("ceauth: set picture seed", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	c.JSON(http.StatusOK, gin.H{"avatar_seed": seed})
}

// preferencesRequest is the whole switch block: every key is required, as the dashboard sends it, so a partial body
// never resets the switches it leaves out.
type preferencesRequest struct {
	EmailNotifications *struct {
		LoginAlerts     *bool `json:"login_alerts"`
		PasswordAlerts  *bool `json:"password_alerts"`
		TwoFactorAlerts *bool `json:"two_factor_alerts"`
	} `json:"email_notifications"`
}

func (s *Service) setPreferences(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	var req preferencesRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.EmailNotifications == nil ||
		req.EmailNotifications.LoginAlerts == nil || req.EmailNotifications.PasswordAlerts == nil ||
		req.EmailNotifications.TwoFactorAlerts == nil {
		fail(c, http.StatusBadRequest, "bad_request", "Send all three switches.")
		return
	}
	n := req.EmailNotifications
	if err := s.store.setAlerts(c.Request.Context(), u.ID, *n.LoginAlerts, *n.PasswordAlerts, *n.TwoFactorAlerts); err != nil {
		slog.Error("ceauth: set alert switches", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	c.Status(http.StatusNoContent)
}

// --- the password ---

type passwordChangeRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// changePassword replaces the password after checking the current one, and ends every other session: whoever else
// held one may have held the old password too. Wrong passwords count in the sign-in limits.
func (s *Service) changePassword(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	var req passwordChangeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "bad_request", "The request could not be read.")
		return
	}
	ctx := c.Request.Context()
	ip := clientAddress(c)
	if blocked, wait := s.limiter.blocked(ctx, u.Email, ip); blocked {
		c.Header("Retry-After", strconv.Itoa(int(wait.Round(time.Second).Seconds())))
		fail(c, http.StatusTooManyRequests, "too_many_attempts", "Too many attempts. Try again in a few minutes.")
		return
	}
	if !u.PasswordHash.Valid || req.CurrentPassword == "" {
		s.limiter.fail(ctx, u.Email, ip)
		fail(c, http.StatusUnauthorized, "wrong_password", "The current password is not right.")
		return
	}
	match, _, err := VerifyPassword(ctx, req.CurrentPassword, u.PasswordHash.String)
	if err != nil {
		slog.Error("ceauth: check password", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if !match {
		s.limiter.fail(ctx, u.Email, ip)
		fail(c, http.StatusUnauthorized, "wrong_password", "The current password is not right.")
		return
	}
	if err := CheckNewPassword(req.NewPassword); err != nil {
		fail(c, http.StatusBadRequest, "invalid_password", capitalise(err.Error())+".")
		return
	}
	hash, err := HashPassword(ctx, req.NewPassword)
	if err != nil {
		slog.Error("ceauth: hash password", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if err := s.store.setPasswordHash(ctx, u.ID, hash); err != nil {
		slog.Error("ceauth: store password", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	s.endOtherSessions(c, u.ID, "password_changed")
	// * A reset link asked for before this change stops working with it.
	if _, err := s.store.db().ExecContext(ctx, `DELETE FROM password_resets WHERE user_id = $1`, u.ID); err != nil {
		slog.Warn("ceauth: drop a reset link after a password change", "error", err)
	}
	s.sendAccountEmail(ctx, u, "id_password_changed", u.PasswordAlerts, map[string]any{"timestamp": alertTime(s.now(), "")})
	c.JSON(http.StatusOK, gin.H{"message": "Password changed"})
}
