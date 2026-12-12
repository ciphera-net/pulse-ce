//go:build community

package ceauth

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

// The password, asked again before a change that would outlive a stolen session: adding a passkey (purpose "pky"),
// removing one ("pkr"), deleting the account ("del"), changing the address ("eml": emaillinks.go in the paid edition,
// emailchange_free.go in the free one) and, for the server's admin, setting a new password for another account
// ("apw", adminreset.go), as Ciphera ID asks for them (its re-auth ceremony mints a single-use token for one
// purpose; the dashboard sends it as reauth_token). Here the ceremony is the password itself: POST /reauth answers a
// token bound to the person, the session, the purpose and five minutes, and spending it marks it used.

const (
	reauthTTL      = 5 * time.Minute
	reauthAudience = "ciphera:pulse:ce-reauth"
	// The purposes a re-check token can be minted for.
	purposeAddPasskey    = "pky"
	purposeRemovePasskey = "pkr"
	purposeDeleteAccount = "del"
	// purposeEmailChange is the re-check an email change asks for (ID's purpose name).
	purposeEmailChange = "eml"
	// purposeAdminPasswordReset is the re-check the server's admin gives before setting another account's password.
	purposeAdminPasswordReset = "apw"
)

var reauthPurposes = map[string]bool{purposeAddPasskey: true, purposeRemovePasskey: true, purposeDeleteAccount: true,
	purposeEmailChange: true, purposeAdminPasswordReset: true}

type reauthClaims struct {
	Purpose   string `json:"purpose"`
	SessionID string `json:"sid"`
	jwt.RegisteredClaims
}

type reauthRequest struct {
	Password string `json:"password"`
	Purpose  string `json:"purpose"`
}

// reauth checks the signed-in person's password and answers a single-use token for one purpose. Wrong passwords
// count in the sign-in limits (an account's and an address's), so a stolen session cannot guess the password here
// faster than at the sign-in page.
func (s *Service) reauth(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	var req reauthRequest
	if err := c.ShouldBindJSON(&req); err != nil || !reauthPurposes[req.Purpose] {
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
	if !u.PasswordHash.Valid || req.Password == "" {
		s.limiter.fail(ctx, u.Email, ip)
		fail(c, http.StatusUnauthorized, "wrong_password", "The password is not right.")
		return
	}
	match, _, err := VerifyPassword(ctx, req.Password, u.PasswordHash.String)
	if err != nil {
		slog.Error("ceauth: check password", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if !match {
		s.limiter.fail(ctx, u.Email, ip)
		fail(c, http.StatusUnauthorized, "wrong_password", "The password is not right.")
		return
	}
	_, sid, err := sessionOf(s.secret, bearer(c))
	if err != nil {
		fail(c, http.StatusUnauthorized, "unauthorized", "Not signed in.")
		return
	}
	token, err := s.mintReauth(u.ID, sid, req.Purpose, s.now())
	if err != nil {
		slog.Error("ceauth: sign re-check token", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	c.JSON(http.StatusOK, gin.H{"reauth_token": token, "expires_in": int(reauthTTL.Seconds())})
}

// mintReauth signs a single-use re-check token for one person, one session and one purpose, good for reauthTTL.
func (s *Service) mintReauth(userID, sid, purpose string, now time.Time) (string, error) {
	jti := make([]byte, 16)
	if _, err := rand.Read(jti); err != nil {
		return "", fmt.Errorf("re-check token id: %w", err)
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, reauthClaims{
		Purpose:   purpose,
		SessionID: sid,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.issuer,
			Subject:   userID,
			Audience:  jwt.ClaimStrings{reauthAudience},
			ID:        hex.EncodeToString(jti),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(reauthTTL)),
		},
	}).SignedString(s.secret)
}

var errReauth = errors.New("ceauth: the password check has expired or was used")

// spendReauth accepts a re-check token minted for this person, this session and this purpose, once. Any other
// token, or the same token a second time, is refused.
func (s *Service) spendReauth(c *gin.Context, userID, purpose, token string) error {
	_, sid, err := sessionOf(s.secret, bearer(c))
	if err != nil {
		return errReauth
	}
	claims := &reauthClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method %v", t.Header["alg"])
		}
		return s.secret, nil
	}, jwt.WithAudience(reauthAudience), jwt.WithExpirationRequired(), jwt.WithTimeFunc(s.now))
	if err != nil || !parsed.Valid || claims.Subject != userID || claims.SessionID != sid || claims.Purpose != purpose ||
		claims.ID == "" {
		return errReauth
	}
	first, err := s.oneShot.claim(c.Request.Context(), "ceauth:reauth-spent:"+claims.ID, reauthTTL+time.Minute)
	if err != nil {
		slog.Error("ceauth: mark re-check token used", "error", err)
		return errReauth
	}
	if !first {
		return errReauth
	}
	return nil
}

// reauthRequired is the answer to a change asked without a valid re-check token.
func reauthRequired(c *gin.Context) {
	fail(c, http.StatusUnauthorized, "reauth_required", "Confirm your password first.")
}

// bearer is the access token of the request.
func bearer(c *gin.Context) string {
	return strings.TrimSpace(strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "))
}
