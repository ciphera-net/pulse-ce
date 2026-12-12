//go:build community

// Package ceauth is the Community Edition's own accounts: the people who sign in to a self-hosted server, their
// passwords and their sessions (an internal note, §13). Cloud's people
// live in Ciphera ID; this package is compiled only into the community build.
//
// 🔑 THE SAME CALLS, THE SAME TOKENS. The dashboard sends every account call to `<ID API>/api/v1/auth/...`; in the
// Community Edition that is the server's own origin, and this package answers the calls under /api/v1/auth. Its
// access tokens have the shape the API's middleware already checks for Ciphera ID's, so every other route accepts
// them unchanged, and its "session ended" marks are the ones the middleware already reads.
//
// 🔴 A REFUSED SIGN-IN SAYS NOTHING ABOUT WHO HAS AN ACCOUNT. An unknown address and a wrong password get the same
// answer in the same time (burnVerify), and failures are limited per address typed and per network address.
package ceauth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/redis/go-redis/v9"
)

// Service answers the account calls and is the server's account directory (internal/accounts.Directory).
type Service struct {
	store   *store
	rdb     redis.Cmdable
	secret  []byte
	issuer  string
	encKey  []byte
	limiter *failLimiter
	now     func() time.Time
	// totpIssuer names the server in an authenticator app: "Pulse (analytics.example.com)".
	totpIssuer string
	// rp is the server as a WebAuthn relying party (passkeys.go); nil when PUBLIC_URL has no host.
	rp *webauthn.WebAuthn
	// oneShot keeps a passkey prompt's state and the marks of spent password re-checks (oneshot.go).
	oneShot *oneShot
	opts    Options
	// setupCode makes the first account (setupcode.go): SETUP_CODE, or one made at this start (setupCodeMade).
	setupCode     string
	setupCodeMade bool
}

// Options are what the server hands the accounts beyond the stores and the keys.
type Options struct {
	// AllowSignup lets anyone who can open the server make an account (ALLOW_SIGNUP); off, joining needs an invite.
	AllowSignup bool
	// Invites checks an invite link's code at sign-up (signup.go). Nil: sign-up by invite is off.
	Invites InviteChecker
	// Erase runs Pulse's erasure of a person when they delete their account (delete.go). Nil: deletion is off.
	Erase AccountEraser
	// MailOptions carries the account emails' mailer in the paid self-hosted edition (alerts_paid.go: Mail). The free
	// edition sends no email, and its MailOptions is empty (alerts_free.go).
	MailOptions
	// AppURL is the dashboard's address (FRONTEND_URL, no trailing slash), for the setup address and, in the paid
	// edition, the account emails' links.
	AppURL string
	// SetupCode is the code that makes the first account (SETUP_CODE; setupcode.go). Empty: New makes one.
	SetupCode string
}

// New builds the service over the database (db answers the current pool: pass the client's method value, never a
// pool taken once), Redis (nil: no session-ended marks, and the failure limits count in this process), the
// JWT_SECRET the API checks tokens with and the ENCRYPTION_KEY two-step secrets are sealed with. issuer is the
// server's PUBLIC_URL. opts carries sign-up and account deletion's hooks into the rest of the server.
func New(db func() *sql.DB, rdb redis.Cmdable, jwtSecret, issuer string, encryptionKey []byte, opts Options) *Service {
	if rdb == nil {
		slog.Warn("ceauth: no Redis: after a sign-out an access token keeps working until it expires (15 minutes)")
	}
	totpIssuer := "Pulse"
	if u, err := url.Parse(issuer); err == nil && u.Hostname() != "" {
		totpIssuer = "Pulse (" + u.Hostname() + ")"
	}
	rp, err := newRelyingParty(issuer)
	if err != nil {
		slog.Error("ceauth: passkeys are off: the server's PUBLIC_URL does not make a WebAuthn relying party", "error", err)
		rp = nil
	}
	setupCode, made := opts.SetupCode, false
	if setupCode == "" {
		setupCode, made = newSetupCode(), true
	}
	return &Service{store: &store{db: db}, rdb: rdb, secret: []byte(jwtSecret), issuer: issuer, encKey: encryptionKey,
		limiter: newFailLimiter(rdb), now: time.Now, totpIssuer: totpIssuer, rp: rp, oneShot: newOneShot(rdb), opts: opts,
		setupCode: setupCode, setupCodeMade: made}
}

// UserExists answers whether an account with this id exists (internal/accounts.Directory).
func (s *Service) UserExists(ctx context.Context, id string) (bool, error) {
	return s.store.userExists(ctx, id)
}

// maxBody bounds an account call's body.
const maxBody = 16 << 10

// IsInstanceAdmin reports whether the person is an admin of this server, and false for an account that is off or gone.
func (s *Service) IsInstanceAdmin(ctx context.Context, id string) (bool, error) {
	u, err := s.store.userByID(ctx, id)
	if err != nil || u == nil {
		return false, err
	}
	return u.IsInstanceAdmin && !u.DisabledAt.Valid, nil
}

// Mount registers the calls on g (/api/v1/auth). authed is the API's chain that admits a signed-in person
// (AuthMiddleware then RequireAuth).
func (s *Service) Mount(g *gin.RouterGroup, authed ...gin.HandlerFunc) {
	g.Use(func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBody)
		c.Header("Cache-Control", "no-store")
		c.Next()
	})
	g.GET("/setup/status", s.setupStatus)
	g.POST("/setup", s.setup)
	g.POST("/login", s.login)
	g.POST("/login/2fa", s.loginSecondStep)
	g.POST("/refresh", s.refresh)
	g.POST("/signup", s.signup)
	g.POST("/webauthn/login/begin", s.loginBegin)
	g.POST("/webauthn/login/finish", s.loginFinish)
	signedIn := g.Group("", authed...)
	signedIn.POST("/logout", s.logout)
	signedIn.GET("/user/me", s.me)
	signedIn.DELETE("/user", s.deleteAccount)
	signedIn.PUT("/user/display-name", s.setDisplayName)
	signedIn.PUT("/user/preferences", s.setPreferences)
	signedIn.POST("/user/avatar-seed", s.newAvatarSeed)
	signedIn.PUT("/user/password", s.changePassword)
	// * A person's own address, and in the paid edition the reset by email: the paid edition's link flows
	// * (emaillinks.go), or the free edition's change at once after the password (emailchange_free.go).
	s.mountEmailRoutes(g, signedIn)
	// * The server's admin sets a new password for another account, from the dashboard (adminreset.go).
	signedIn.POST("/admin/users/:id/password", s.adminResetPassword)
	signedIn.GET("/user/devices", s.listDevices)
	signedIn.POST("/user/devices/sign-out-others", s.signOutOthers)
	signedIn.DELETE("/user/devices/:id", s.signOutDevice)
	signedIn.POST("/2fa/setup", s.totpSetup)
	signedIn.POST("/2fa/verify", s.totpVerify)
	signedIn.POST("/2fa/disable", s.totpDisable)
	signedIn.POST("/2fa/recovery", s.totpRecovery)
	signedIn.POST("/reauth", s.reauth)
	signedIn.POST("/webauthn/register/begin", s.registerBegin)
	signedIn.POST("/webauthn/register/finish", s.registerFinish)
	signedIn.GET("/webauthn/credentials", s.listPasskeys)
	signedIn.PATCH("/webauthn/credentials/:id", s.renamePasskey)
	signedIn.DELETE("/webauthn/credentials/:id", s.removePasskey)
}

// The JSON the dashboard reads. userJSON keeps the fields of Ciphera ID's /auth/user/me that the dashboard uses.
type userJSON struct {
	ID              string          `json:"id"`
	Email           string          `json:"email"`
	DisplayName     string          `json:"display_name"`
	TOTPEnabled     bool            `json:"totp_enabled"`
	AvatarSeed      string          `json:"avatar_seed"`
	IsInstanceAdmin bool            `json:"is_instance_admin"`
	Preferences     preferencesJSON `json:"preferences"`
}

type preferencesJSON struct {
	EmailNotifications struct {
		LoginAlerts     bool `json:"login_alerts"`
		PasswordAlerts  bool `json:"password_alerts"`
		TwoFactorAlerts bool `json:"two_factor_alerts"`
	} `json:"email_notifications"`
}

func userView(u *User) *userJSON {
	v := &userJSON{ID: u.ID, Email: u.Email, DisplayName: u.DisplayName, TOTPEnabled: u.TOTPEnabled,
		AvatarSeed: u.AvatarSeed, IsInstanceAdmin: u.IsInstanceAdmin}
	v.Preferences.EmailNotifications.LoginAlerts = u.LoginAlerts
	v.Preferences.EmailNotifications.PasswordAlerts = u.PasswordAlerts
	v.Preferences.EmailNotifications.TwoFactorAlerts = u.TwoFactorAlerts
	return v
}

type tokenResponse struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type"`
	ExpiresIn    int       `json:"expires_in"`
	User         *userJSON `json:"user,omitempty"`
}

func fail(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, gin.H{"error": message, "code": code})
}

// signInFailed is the one answer a refused sign-in gets, whatever was wrong.
func signInFailed(c *gin.Context) {
	fail(c, http.StatusUnauthorized, "invalid_credentials", "The email address or password is not right.")
}

// SetupOpen reports whether the server has no account yet: the window in which the first person makes the account
// that becomes the server's admin, with the setup code. The public site look-up answers only inside it, and only with
// the code (cmd/server/community_sitelookup.go).
func (s *Service) SetupOpen(ctx context.Context) (bool, error) {
	n, err := s.store.countUsers(ctx)
	return n == 0, err
}

func (s *Service) setupStatus(c *gin.Context) {
	open, err := s.SetupOpen(c.Request.Context())
	if err != nil {
		slog.Error("ceauth: count accounts", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if !open {
		c.JSON(http.StatusOK, gin.H{"setup_required": false})
		return
	}
	// * While the first account is still to be made, the answer also says whether the call carried the right setup
	// * code, so the first run can tell a person who opened it without the code before they type anything (ruling
	// * of 08-12-2026: the form's error line when opened without the right code).
	c.JSON(http.StatusOK, gin.H{"setup_required": true, "setup_code_valid": s.SetupCodeMatches(c.GetHeader(SetupCodeHeader))})
}

type setupRequest struct {
	Name     string `json:"name"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

// setup makes the first account, which becomes the server's admin. It works once: afterwards people join by invite.
// It takes the setup code (setupcode.go) before anything else, so a call without it learns nothing from the answer.
func (s *Service) setup(c *gin.Context) {
	if !s.SetupCodeMatches(c.GetHeader(SetupCodeHeader)) {
		slog.Warn("ceauth: a request to create the first account came without the right setup code; refused")
		fail(c, http.StatusForbidden, "setup_code", SetupCodeRefused)
		return
	}
	var req setupRequest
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
	// * Cheap refusal first: once the server has an account, nobody spends a hash here.
	if n, err := s.store.countUsers(ctx); err != nil {
		slog.Error("ceauth: count accounts", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	} else if n > 0 {
		fail(c, http.StatusConflict, "already_set_up", "This server already has its first account. Ask its admin for an invite.")
		return
	}
	hash, err := HashPassword(ctx, req.Password)
	if err != nil {
		slog.Error("ceauth: hash password", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	u, err := s.store.createFirstUser(ctx, email, name, hash, randomSeed())
	switch {
	case errors.Is(err, errAlreadySetUp):
		fail(c, http.StatusConflict, "already_set_up", "This server already has its first account. Ask its admin for an invite.")
		return
	case err != nil:
		slog.Error("ceauth: create the first account", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	slog.Info("ceauth: the server's first account was created; it is the admin")
	s.openSession(c, u, http.StatusCreated, signInNewAccount, "")
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	// Timezone is the browser's (an IANA name), for the times the account emails print; optional.
	Timezone string `json:"timezone"`
}

func (s *Service) login(c *gin.Context) {
	var req loginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "bad_request", "The request could not be read.")
		return
	}
	ctx := c.Request.Context()
	ip := clientAddress(c)
	if blocked, wait := s.limiter.blocked(ctx, req.Email, ip); blocked {
		c.Header("Retry-After", strconv.Itoa(int(wait.Round(time.Second).Seconds())))
		fail(c, http.StatusTooManyRequests, "too_many_attempts", "Too many attempts. Try again in a few minutes.")
		return
	}
	email := normalizeEmail(req.Email)
	if email == "" || req.Password == "" {
		signInFailed(c)
		return
	}
	u, err := s.store.userByEmail(ctx, email)
	if err != nil {
		slog.Error("ceauth: look up account", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if u == nil || !u.PasswordHash.Valid {
		burnVerify(ctx, req.Password)
		s.limiter.fail(ctx, req.Email, ip)
		signInFailed(c)
		return
	}
	ok, stale, err := VerifyPassword(ctx, req.Password, u.PasswordHash.String)
	if err != nil {
		slog.Error("ceauth: check password", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if !ok {
		s.limiter.fail(ctx, req.Email, ip)
		signInFailed(c)
		return
	}
	if u.DisabledAt.Valid {
		fail(c, http.StatusForbidden, "account_disabled", "This account is turned off. Ask the server's admin.")
		return
	}
	if stale {
		if h, err := HashPassword(ctx, req.Password); err == nil {
			if err := s.store.setPasswordHash(ctx, u.ID, h); err != nil {
				slog.Warn("ceauth: store a fresh password hash", "error", err)
			}
		}
	}
	if u.TOTPEnabled {
		// * The password was right; the session waits for the code (loginSecondStep).
		challenge, err := s.mintChallenge(u.ID, s.now())
		if err != nil {
			slog.Error("ceauth: sign the two-step challenge", "error", err)
			fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
			return
		}
		c.JSON(http.StatusOK, gin.H{"two_factor_required": true, "challenge_token": challenge})
		return
	}
	s.openSession(c, u, http.StatusOK, signInPassword, req.Timezone)
}

// openSession starts a session for u and answers its tokens. how and timezone decide what it tells the person by email
// (afterSignIn).
func (s *Service) openSession(c *gin.Context, u *User, status int, how signInHow, timezone string) {
	ctx := c.Request.Context()
	now := s.now()
	refresh, hash, err := newRefreshToken()
	if err != nil {
		slog.Error("ceauth: refresh token", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	sid, err := s.store.createSession(ctx, u.ID, hash, now, deviceOf(c.Request.UserAgent()))
	if err != nil {
		slog.Error("ceauth: open session", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	access, err := mintAccess(s.secret, s.issuer, u, sid, now)
	if err != nil {
		slog.Error("ceauth: sign access token", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if err := s.store.touchSignIn(ctx, u.ID); err != nil {
		slog.Warn("ceauth: record sign-in time", "error", err)
	}
	s.afterSignIn(c, u, how, timezone)
	c.JSON(status, tokenResponse{AccessToken: access, RefreshToken: refresh, TokenType: "Bearer",
		ExpiresIn: int(AccessTokenTTL.Seconds()), User: userView(u)})
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// refresh trades a refresh token for a new access token, and a new refresh token unless the one presented was
// replaced within refreshGrace.
func (s *Service) refresh(c *gin.Context) {
	var req refreshRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.RefreshToken) == "" {
		fail(c, http.StatusBadRequest, "bad_request", "A refresh token is needed.")
		return
	}
	ctx := c.Request.Context()
	now := s.now()
	next, nextHash, err := newRefreshToken()
	if err != nil {
		slog.Error("ceauth: refresh token", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	sess, outcome, err := s.store.rotate(ctx, hashRefresh(req.RefreshToken), nextHash, now)
	if err != nil {
		slog.Error("ceauth: rotate refresh token", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	switch outcome {
	case refreshReused:
		slog.Warn("ceauth: a replaced refresh token was used again; the session is ended")
		markSessionEnded(ctx, s.rdb, sess.SessionID)
		s.tellSignInUsedTwice(ctx, sess, now)
		fail(c, http.StatusUnauthorized, "session_ended", "This session has ended. Sign in again.")
		return
	case refreshDisabled:
		markSessionEnded(ctx, s.rdb, sess.SessionID)
		fail(c, http.StatusUnauthorized, "session_ended", "This session has ended. Sign in again.")
		return
	case refreshUnknown:
		fail(c, http.StatusUnauthorized, "invalid_refresh_token", "This session has ended. Sign in again.")
		return
	}
	u, err := s.store.userByID(ctx, sess.UserID)
	if err != nil || u == nil {
		if err != nil {
			slog.Error("ceauth: look up account", "error", err)
		}
		fail(c, http.StatusUnauthorized, "session_ended", "This session has ended. Sign in again.")
		return
	}
	access, err := mintAccess(s.secret, s.issuer, u, sess.SessionID, now)
	if err != nil {
		slog.Error("ceauth: sign access token", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	resp := tokenResponse{AccessToken: access, TokenType: "Bearer", ExpiresIn: int(AccessTokenTTL.Seconds())}
	if outcome == refreshRotated {
		resp.RefreshToken = next
	}
	c.JSON(http.StatusOK, resp)
}

// logout ends the session the bearer token belongs to. Ending a session twice is not an error.
func (s *Service) logout(c *gin.Context) {
	token := strings.TrimSpace(strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "))
	userID, sid, err := sessionOf(s.secret, token)
	if err != nil {
		fail(c, http.StatusUnauthorized, "unauthorized", "Not signed in.")
		return
	}
	ctx := c.Request.Context()
	if err := s.store.endSession(ctx, userID, sid, "signed_out", s.now()); err != nil && !errors.Is(err, errNoSession) {
		slog.Error("ceauth: end session", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	markSessionEnded(ctx, s.rdb, sid)
	c.Status(http.StatusNoContent)
}

func (s *Service) me(c *gin.Context) {
	userID := c.GetString("userID")
	u, err := s.store.userByID(c.Request.Context(), userID)
	if err != nil {
		slog.Error("ceauth: look up account", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if u == nil || u.DisabledAt.Valid {
		fail(c, http.StatusUnauthorized, "unauthorized", "Not signed in.")
		return
	}
	c.JSON(http.StatusOK, userView(u))
}

// checkName accepts a display name of up to 100 characters with no control characters. A name is optional, as in
// Cloud, whose sign-up marks it Optional and whose profile clears it on an empty box: an empty (or blank) name is
// stored as "" and means "no name"; the one email that names the person falls back without it.
func checkName(s string) (string, error) {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > 100 {
		return "", errors.New("The name must be at most 100 characters.")
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", errors.New("The name cannot hold control characters.")
		}
	}
	return s, nil
}

// checkEmail accepts one bare address.
func checkEmail(s string) (string, error) {
	s = normalizeEmail(s)
	if s == "" || len(s) > 320 {
		return "", errors.New("Enter an email address.")
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || a.Name != "" || !strings.Contains(s, "@") || strings.HasSuffix(s, "@") {
		return "", errors.New("Enter an email address such as name@example.com.")
	}
	return s, nil
}

func capitalise(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func randomSeed() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// deviceOf describes a browser and system for the sessions list ("Firefox on macOS") without keeping the whole
// User-Agent string.
func deviceOf(ua string) string {
	browser := "A browser"
	switch {
	case strings.Contains(ua, "Edg/"):
		browser = "Edge"
	case strings.Contains(ua, "OPR/"):
		browser = "Opera"
	case strings.Contains(ua, "Firefox/"):
		browser = "Firefox"
	case strings.Contains(ua, "Chrome/"):
		browser = "Chrome"
	case strings.Contains(ua, "Safari/"):
		browser = "Safari"
	}
	system := ""
	switch {
	case strings.Contains(ua, "iPhone"), strings.Contains(ua, "iPad"):
		system = "iOS"
	case strings.Contains(ua, "Android"):
		system = "Android"
	case strings.Contains(ua, "Mac OS X"), strings.Contains(ua, "Macintosh"):
		system = "macOS"
	case strings.Contains(ua, "Windows"):
		system = "Windows"
	case strings.Contains(ua, "Linux"):
		system = "Linux"
	}
	if system == "" {
		return browser
	}
	return browser + " on " + system
}
