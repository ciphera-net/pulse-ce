//go:build community && !paid

package ceauth

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/sessionmark"
)

// TestCommunityFreeEmailChangeKeepsTheCallersSession: the free edition's change of address (emailchange_free.go)
// applies at once, keeps the session that made it, and ends every other session of the person. In the database: the
// address changes unconfirmed, and the sessions' update leaves the caller's session out. In Redis: each other session
// gets its own "ended" mark, so its access tokens stop at once, while the caller's session gets none and no mark covers
// the whole person, so the caller's access token keeps working. A re-check token made for another purpose changes
// nothing. TestCommunityBoot proves the same on a running server.
//
// MUTATION CHECKS: drop `id <> $4` and keep from changeEmailNow, or end the sessions with markAllEnded, and it fails.
func TestCommunityFreeEmailChangeKeepsTheCallersSession(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		person = "0b9f2a3e-1111-4222-8333-944444444444"
		caller = "5d1c0a2b-aaaa-4bbb-8ccc-9ddddddddddd"
		other1 = "6e2d1b3c-bbbb-4ccc-8ddd-9eeeeeeeeeee"
		other2 = "7f3e2c4d-cccc-4ddd-8eee-9fffffffffff"
	)
	fake := &fakeAccounts{users: map[string][]driver.Value{person: fakeUser(person, "ana@example.com", false)},
		endedSessions: []string{other1, other2}}
	db := sql.OpenDB(fake)
	t.Cleanup(func() { _ = db.Close() })
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	secret := strings.Repeat("j", 48)
	s := New(func() *sql.DB { return db }, rdb, secret, "https://analytics.example.com", nil,
		Options{AppURL: "https://analytics.example.com", SetupCode: testSetupCode})
	r := gin.New()
	s.Mount(r.Group("/api/v1/auth"), func(c *gin.Context) {
		userID, _, err := sessionOf([]byte(secret), strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "))
		if err != nil {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		c.Set("userID", userID)
	})
	access, err := mintAccess([]byte(secret), "https://analytics.example.com", &User{ID: person, Email: "ana@example.com"},
		caller, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	change := func(purpose string) *httptest.ResponseRecorder {
		t.Helper()
		reauth, err := s.mintReauth(person, caller, purpose, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]string{"new_email": "ana@example.org", "reauth_token": reauth})
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/user/email/request", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+access)
		r.ServeHTTP(w, req)
		return w
	}

	if w := change(purposeAdminPasswordReset); w.Code != http.StatusUnauthorized ||
		!strings.Contains(w.Body.String(), `"reauth_required"`) || len(fake.called("UPDATE users SET email")) != 0 {
		t.Fatalf("a re-check token for another purpose: %d %s; want 401 reauth_required and nothing changed", w.Code, w.Body)
	}

	w := change(purposeEmailChange)
	var answer struct {
		Status string `json:"status"`
		Email  string `json:"email"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &answer) != nil || answer.Status != "changed" ||
		answer.Email != "ana@example.org" {
		t.Fatalf("POST /user/email/request: %d %s; want 200 changed and the new address", w.Code, w.Body)
	}
	if moved := fake.called("UPDATE users SET email"); len(moved) != 1 || moved[0].args[1] != "ana@example.org" ||
		!strings.Contains(moved[0].query, "email_verified_at = NULL") {
		t.Fatalf("the address update: %+v; want the new address, unconfirmed", moved)
	}
	ended := fake.called("UPDATE user_sessions SET revoked_at")
	if len(ended) != 1 || !strings.Contains(ended[0].query, "id <> $4") || len(ended[0].args) != 4 ||
		ended[0].args[0] != person || ended[0].args[3] != caller {
		t.Fatalf("the sessions' update: %+v; want every session of the person but the caller's", ended)
	}
	for _, sid := range []string{other1, other2} {
		if !mr.Exists(sessionmark.SessionKey(sid)) {
			t.Errorf("session %s has no ended mark: its access tokens would live on", sid)
		}
	}
	if mr.Exists(sessionmark.SessionKey(caller)) {
		t.Error("the caller's session has an ended mark: the person would be signed out")
	}
	if mr.Exists(sessionmark.UserKey(person)) {
		t.Error("a mark covers the whole person: the caller's access token would stop too")
	}
}
