//go:build community

package ceauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// The tokens a Community Edition sign-in hands out, in the shape the backend already checks for Ciphera ID's
// (internal/api/middleware.go): an access token is HS256 over JWT_SECRET with `aud` carrying ciphera:pulse, `sub`
// the person, `sid` the session and `iat`, so every other route accepts it unchanged and the "session ended" marks
// apply to it. The refresh token is opaque: 32 random bytes, stored only as their SHA-256, rotated on every use.
const (
	AccessTokenTTL  = 15 * time.Minute
	RefreshTokenTTL = 30 * 24 * time.Hour
	// refreshGrace is how long the refresh token just replaced still answers: two tabs of one browser refreshing in
	// the same second must not end each other's session. After it, the old token is a copy in other hands.
	refreshGrace = 60 * time.Second

	// sessionAudience is internal/api.AudienceSession; TestSessionAudienceIsTheAPIs pins the two together.
	sessionAudience = "ciphera:pulse"
)

// accessClaims are the claims of an access token.
type accessClaims struct {
	Email       string `json:"email,omitempty"`
	TOTPEnabled bool   `json:"totp_enabled"`
	SessionID   string `json:"sid"`
	jwt.RegisteredClaims
}

// mintAccess signs an access token for userID in session sid.
func mintAccess(secret []byte, issuer string, u *User, sid string, now time.Time) (string, error) {
	claims := accessClaims{
		Email:       u.Email,
		TOTPEnabled: u.TOTPEnabled,
		SessionID:   sid,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			Subject:   u.ID,
			Audience:  jwt.ClaimStrings{sessionAudience},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(AccessTokenTTL)),
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
}

// sessionOf reads the session id of a bearer access token that the API's middleware has already accepted. It checks
// the signature and the audience again rather than trusting an unverified read of the payload.
func sessionOf(secret []byte, token string) (userID, sid string, err error) {
	claims := &accessClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method %v", t.Header["alg"])
		}
		return secret, nil
	}, jwt.WithAudience(sessionAudience), jwt.WithLeeway(time.Minute))
	if err != nil || !parsed.Valid {
		return "", "", errors.New("ceauth: the access token is not valid")
	}
	if claims.Subject == "" || claims.SessionID == "" {
		return "", "", errors.New("ceauth: the access token names no person or session")
	}
	return claims.Subject, claims.SessionID, nil
}

// newRefreshToken makes a refresh token and the hash the database keeps.
func newRefreshToken() (token string, hash []byte, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, fmt.Errorf("ceauth: refresh token: %w", err)
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, hashRefresh(token), nil
}

func hashRefresh(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}
