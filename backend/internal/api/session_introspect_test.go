//go:build !community

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/identity"
)

// fakeID stands in for id-backend's introspection: it returns answer (or err) and counts calls.
type fakeID struct {
	answer *identity.Introspection
	err    error
	calls  int
}

func (f *fakeID) Introspect(_ context.Context, _ string) (*identity.Introspection, error) {
	f.calls++
	return f.answer, f.err
}

// introspectRouter wires AuthMiddleware in introspect mode against f, with a fresh cache.
func introspectRouter(t *testing.T, f *fakeID) http.Handler {
	t.Helper()
	prev := sessionVerifier
	SetSessionIntrospector(f)
	introspectCache = &sessionCache{entries: map[string]sessionCacheEntry{}}
	t.Cleanup(func() { sessionVerifier = prev })
	return audienceSessionRouter(&config.Config{SessionVerify: "introspect"})
}

func introspectBearer(h http.Handler, tok string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// The key the token is signed with does not matter in introspect mode: this process holds no
// JWT_SECRET and trusts only id-backend's answer about the exact token string.
const introspectTestKey = "any-key-this-process-never-sees"

func TestIntrospect_ValidSessionIsAcceptedAndCached(t *testing.T) {
	f := &fakeID{answer: &identity.Introspection{Valid: true, UserID: "user-1"}}
	h := introspectRouter(t, f)
	tok := mintClaims(t, introspectTestKey, idBackendSessionClaims("user-1"))

	for i := 0; i < 2; i++ {
		if w := introspectBearer(h, tok); w.Code != http.StatusOK {
			t.Fatalf("request %d: got %d %s, want 200", i+1, w.Code, w.Body.String())
		}
	}
	if f.calls != 1 {
		t.Errorf("id-backend asked %d times for one token within the cache window, want 1", f.calls)
	}
}

func TestIntrospect_RefusedWhenIDSaysNo(t *testing.T) {
	for name, ans := range map[string]*identity.Introspection{
		"invalid":        {Valid: false},
		"revoked":        {Valid: true, UserID: "user-1", Revoked: true},
		"disabled":       {Valid: true, UserID: "user-1", Disabled: true},
		"another person": {Valid: true, UserID: "someone-else"},
	} {
		t.Run(name, func(t *testing.T) {
			h := introspectRouter(t, &fakeID{answer: ans})
			if w := introspectBearer(h, mintClaims(t, introspectTestKey, idBackendSessionClaims("user-1"))); w.Code != http.StatusUnauthorized {
				t.Fatalf("got %d, want 401", w.Code)
			}
		})
	}
}

// id-backend unreachable or failing is a 503: never a pass, never read as signed out.
func TestIntrospect_IDFailureIsA503(t *testing.T) {
	h := introspectRouter(t, &fakeID{err: errors.New("connection refused")})
	if w := introspectBearer(h, mintClaims(t, introspectTestKey, idBackendSessionClaims("user-1"))); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503", w.Code)
	}
}

// ID's introspection checks no audience. A token for another app (a Warden session, a share
// cookie) that ID would call valid must still be refused here, before ID is even asked.
func TestIntrospect_KeepsTheAudienceCheck(t *testing.T) {
	now := time.Now()
	for name, claims := range map[string]jwt.MapClaims{
		"warden session": {"sub": "user-1", "aud": []string{"ciphera:warden"}, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()},
		"share session":  {"site_id": "s1", "aud": AudienceShareSession, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()},
		"no audience":    {"sub": "user-1", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeID{answer: &identity.Introspection{Valid: true, UserID: "user-1"}}
			h := introspectRouter(t, f)
			if w := introspectBearer(h, mintClaims(t, introspectTestKey, claims)); w.Code != http.StatusUnauthorized {
				t.Fatalf("got %d, want 401", w.Code)
			}
			if f.calls != 0 {
				t.Errorf("id-backend was asked about a token that fails the audience check")
			}
		})
	}
}

func TestIntrospect_ExpiredTokenNeverReachesID(t *testing.T) {
	f := &fakeID{answer: &identity.Introspection{Valid: true, UserID: "user-1"}}
	h := introspectRouter(t, f)
	claims := idBackendSessionClaims("user-1")
	claims["exp"] = time.Now().Add(-2 * time.Minute).Unix()
	w := introspectBearer(h, mintClaims(t, introspectTestKey, claims))
	if w.Code != http.StatusUnauthorized || f.calls != 0 {
		t.Fatalf("expired token: got %d with %d id-backend calls, want 401 and 0", w.Code, f.calls)
	}
}

// A negative answer is never cached: the same token is asked about again (so a session that
// becomes valid, or an outage that ends, is honoured on the next request).
func TestIntrospect_NegativeAnswersAreNotCached(t *testing.T) {
	f := &fakeID{answer: &identity.Introspection{Valid: false}}
	h := introspectRouter(t, f)
	tok := mintClaims(t, introspectTestKey, idBackendSessionClaims("user-1"))
	_ = introspectBearer(h, tok)
	f.answer = &identity.Introspection{Valid: true, UserID: "user-1"}
	if w := introspectBearer(h, tok); w.Code != http.StatusOK {
		t.Fatalf("second request after a negative answer: got %d, want 200", w.Code)
	}
	if f.calls != 2 {
		t.Errorf("id-backend calls = %d, want 2 (the negative answer must not be cached)", f.calls)
	}
}
