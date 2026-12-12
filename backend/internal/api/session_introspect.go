//go:build !community

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/ciphera/pulse-backend/internal/identity"
)

// SEC-7: a staging twin verifies Ciphera ID sessions by asking id-backend instead of checking the
// HS256 signature itself, so it never holds JWT_SECRET (whoever holds that key can mint a valid
// PRODUCTION session for any account; ID has no staging). Production keeps local verification.

// sessionIntrospector is the one call this needs from *identity.Client (an interface so the
// middleware test can stand in a fake id-backend).
type sessionIntrospector interface {
	Introspect(ctx context.Context, token string) (*identity.Introspection, error)
}

var (
	sessionVerifier sessionIntrospector
	introspectCache = &sessionCache{entries: map[string]sessionCacheEntry{}}
)

// SetSessionIntrospector installs the id-backend client AuthMiddleware uses in introspect mode.
func SetSessionIntrospector(v sessionIntrospector) { sessionVerifier = v }

const (
	// introspectCacheTTL bounds how long a POSITIVE answer is reused. A signed-out or disabled
	// account keeps access for at most this long (never past the token's own expiry); a negative
	// answer is never cached, so a sign-in is honoured immediately.
	introspectCacheTTL = 30 * time.Second
	// introspectCacheMax bounds memory; past it the cache is simply cleared (staging traffic is
	// small, and a cleared cache only costs one more call per token).
	introspectCacheMax = 10000
)

type sessionCacheEntry struct {
	sub   string
	until time.Time
}

type sessionCache struct {
	mu      sync.Mutex
	entries map[string]sessionCacheEntry
}

func (s *sessionCache) get(key string, now time.Time) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	if !ok || !now.Before(e.until) {
		delete(s.entries, key)
		return "", false
	}
	return e.sub, true
}

func (s *sessionCache) put(key, sub string, until time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) >= introspectCacheMax {
		s.entries = map[string]sessionCacheEntry{}
	}
	s.entries[key] = sessionCacheEntry{sub: sub, until: until}
}

// verifyByIntrospection returns the session's user id, or the HTTP status and message to refuse
// with. It keeps every check local verification makes: the audience must name ciphera:pulse (ID's
// introspection does not check audience, so without this a ciphera:warden token would pass), the
// token must not be expired (same one-minute leeway), and sub must be present. Those run on the
// UNVERIFIED claims first, only to refuse early without a network call; nothing is trusted until
// id-backend has validated this exact token string, and its sub must match. id-backend failing is
// a 503, never a pass and never a sign-out.
func verifyByIntrospection(ctx context.Context, tokenString string, now time.Time) (string, int, string) {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(tokenString, claims); err != nil {
		return "", http.StatusUnauthorized, "Invalid token"
	}
	aud, err := claims.GetAudience()
	if err != nil || !slices.Contains([]string(aud), AudienceSession) {
		return "", http.StatusUnauthorized, "Invalid token"
	}
	exp, err := claims.GetExpirationTime()
	if err != nil || exp == nil {
		return "", http.StatusUnauthorized, "Invalid token"
	}
	if now.After(exp.Time.Add(time.Minute)) {
		return "", http.StatusUnauthorized, "Token expired"
	}
	sub, _ := claims["sub"].(string)
	if sub == "" {
		return "", http.StatusUnauthorized, "Invalid token"
	}

	sum := sha256.Sum256([]byte(tokenString))
	key := hex.EncodeToString(sum[:])
	if cached, ok := introspectCache.get(key, now); ok {
		return cached, 0, ""
	}

	if sessionVerifier == nil {
		return "", http.StatusServiceUnavailable, "Could not verify the session"
	}
	res, err := sessionVerifier.Introspect(ctx, tokenString)
	if err != nil {
		return "", http.StatusServiceUnavailable, "Could not verify the session"
	}
	if !res.Valid || res.Disabled || res.Revoked || res.UserID != sub {
		return "", http.StatusUnauthorized, "Invalid token"
	}

	until := now.Add(introspectCacheTTL)
	if exp.Time.Before(until) {
		until = exp.Time
	}
	introspectCache.put(key, sub, until)
	return sub, 0, ""
}
