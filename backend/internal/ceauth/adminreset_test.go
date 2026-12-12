//go:build community

package ceauth

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// The server admin's reset of another account's password (adminreset.go), against a stand-in database: who may ask,
// for whom, how often, and the admin's password asked again. TestCommunityBoot runs it against a real database.

const (
	resetTestAdmin  = "0b9f2a3e-1111-4222-8333-944444444444"
	resetTestTarget = "1c8e3b4f-2222-4333-8444-955555555555"
	resetTestSID    = "5d1c0a2b-aaaa-4bbb-8ccc-9ddddddddddd"
)

// adminResetCall sends one reset: the admin's access token as a bearer token ("bearer"), as a cookie alone ("cookie")
// or not at all, and body (nil sends none).
type adminResetCall func(target, auth string, body any) *httptest.ResponseRecorder

// adminResetServer mounts the accounts on db behind a stand-in for the API's sign-in middleware, which names the
// person the access token names (the API's own check is TestCommunityAccessTokenPassesTheAPI's).
func adminResetServer(t *testing.T, db *sql.DB) (*Service, adminResetCall) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	secret := strings.Repeat("j", 48)
	s := New(func() *sql.DB { return db }, nil, secret, "https://analytics.example.com", nil,
		Options{AppURL: "https://analytics.example.com", SetupCode: testSetupCode})
	r := gin.New()
	signedIn := func(c *gin.Context) {
		token := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
		if token == "" {
			token, _ = c.Cookie("access_token")
		}
		userID, _, err := sessionOf([]byte(secret), token)
		if err != nil {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		c.Set("userID", userID)
	}
	s.Mount(r.Group("/api/v1/auth"), signedIn)
	tok, err := mintAccess([]byte(secret), "https://analytics.example.com", &User{ID: resetTestAdmin, Email: "admin@example.com"},
		resetTestSID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return s, func(target, auth string, body any) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		var req *http.Request
		if body == nil {
			req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/admin/users/"+target+"/password", nil)
		} else {
			b, _ := json.Marshal(body)
			req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/admin/users/"+target+"/password", strings.NewReader(string(b)))
			req.Header.Set("Content-Type", "application/json")
		}
		req.RemoteAddr = "203.0.113.7:4000"
		switch auth {
		case "bearer":
			req.Header.Set("Authorization", "Bearer "+tok)
		case "cookie":
			req.AddCookie(&http.Cookie{Name: "access_token", Value: tok})
		}
		r.ServeHTTP(w, req)
		return w
	}
}

// proof mints the admin's re-check token for purpose on the session adminResetServer signs in with, as POST /reauth
// does once the password checks.
func proof(t *testing.T, s *Service, purpose string) map[string]string {
	t.Helper()
	tok, err := s.mintReauth(resetTestAdmin, resetTestSID, purpose, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"reauth_token": tok}
}

// resetAnswer reads a reset's answer, and checks that it is never cached.
func resetAnswer(t *testing.T, w *httptest.ResponseRecorder) (code, password string) {
	t.Helper()
	var body struct {
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control %q, want no-store", w.Header().Get("Cache-Control"))
	}
	return body.Code, body.Password
}

// TestCommunityAdminResetOnlyForTheServersAdmin: a signed-in person who is not the server's admin (here: an account
// the database does not know as one) gets 403 and no password, whoever the target, proof or none.
func TestCommunityAdminResetOnlyForTheServersAdmin(t *testing.T) {
	db := sql.OpenDB(noRowsConnector{queries: &atomic.Int32{}})
	t.Cleanup(func() { _ = db.Close() })
	s, call := adminResetServer(t, db)
	w := call(resetTestTarget, "bearer", proof(t, s, purposeAdminPasswordReset))
	if code, password := resetAnswer(t, w); w.Code != http.StatusForbidden || code != "forbidden" || password != "" {
		t.Fatalf("not the server's admin: %d %s; want 403 forbidden and no password", w.Code, w.Body)
	}
}

// TestCommunityAdminResetAsksThePasswordAgain: the reset takes the admin's re-check token for its own purpose, once.
// No token, a token made for another change (an address), and a token already spent are refused as the change of
// address refuses them (401 reauth_required), and nothing is written; a fresh token for "apw" sets the new password,
// ends the person's sessions and answers the password once.
//
// MUTATION CHECK: spend the token for purposeEmailChange, or drop spendReauth from the handler, and it fails.
func TestCommunityAdminResetAsksThePasswordAgain(t *testing.T) {
	fake := &fakeAccounts{users: map[string][]driver.Value{
		resetTestAdmin:  fakeUser(resetTestAdmin, "admin@example.com", true),
		resetTestTarget: fakeUser(resetTestTarget, "member@example.com", false),
	}}
	db := sql.OpenDB(fake)
	t.Cleanup(func() { _ = db.Close() })
	s, call := adminResetServer(t, db)
	refused := func(name string, body any) {
		t.Helper()
		before := len(fake.called("SET password_hash"))
		w := call(resetTestTarget, "bearer", body)
		if code, password := resetAnswer(t, w); w.Code != http.StatusUnauthorized || code != "reauth_required" || password != "" {
			t.Fatalf("%s: %d %s; want 401 reauth_required and no password", name, w.Code, w.Body)
		}
		if after := len(fake.called("SET password_hash")); after != before {
			t.Fatalf("%s: the password was written (%d writes, %d before)", name, after, before)
		}
	}
	refused("no body", nil)
	refused("no token", map[string]string{})
	refused("a token for a change of address", proof(t, s, purposeEmailChange))

	fresh := proof(t, s, purposeAdminPasswordReset)
	w := call(resetTestTarget, "bearer", fresh)
	code, password := resetAnswer(t, w)
	if w.Code != http.StatusOK || code != "" || len(password) != 20 || CheckNewPassword(password) != nil {
		t.Fatalf("a fresh token for apw: %d %s; want 200 and a generated password", w.Code, w.Body)
	}
	if writes := fake.called("SET password_hash"); len(writes) != 1 || writes[0].args[0] != resetTestTarget {
		t.Fatalf("the password writes: %+v; want one, for the target", writes)
	}
	if ends := fake.called("UPDATE user_sessions SET revoked_at"); len(ends) != 1 || ends[0].args[0] != resetTestTarget {
		t.Fatalf("the sessions ended: %+v; want every session of the target", ends)
	}
	refused("the same token again", fresh)
}

// TestCommunityAdminResetRefusals: the server's admin, past the admin check, is refused a reset of their own account
// (Account's job), of an id that is not an account, and of anything when the token came as a cookie alone; and each
// network address gets adminResetsPerAddress resets in the limiter's window.
func TestCommunityAdminResetRefusals(t *testing.T) {
	fake := &fakeAccounts{users: map[string][]driver.Value{resetTestAdmin: fakeUser(resetTestAdmin, "admin@example.com", true)}}
	db := sql.OpenDB(fake)
	t.Cleanup(func() { _ = db.Close() })
	s, call := adminResetServer(t, db)

	if w := call(resetTestTarget, "cookie", proof(t, s, purposeAdminPasswordReset)); w.Code != http.StatusUnauthorized {
		t.Fatalf("a cookie alone: %d %s; want 401 (a bearer token, never an ambient credential)", w.Code, w.Body)
	}
	if w := call(resetTestAdmin, "bearer", proof(t, s, purposeAdminPasswordReset)); w.Code != http.StatusBadRequest {
		t.Fatalf("one's own account: %d %s; want 400 own_account", w.Code, w.Body)
	} else if code, _ := resetAnswer(t, w); code != "own_account" {
		t.Fatalf("one's own account: %s; want own_account", w.Body)
	}
	if w := call("not-a-uuid", "bearer", proof(t, s, purposeAdminPasswordReset)); w.Code != http.StatusNotFound {
		t.Fatalf("an id that is not a uuid: %d %s; want 404", w.Code, w.Body)
	}
	// * An account this database does not hold: the target is looked up, and refused, within the address's limit.
	for i := 1; i <= adminResetsPerAddress; i++ {
		w := call(resetTestTarget, "bearer", proof(t, s, purposeAdminPasswordReset))
		if code, _ := resetAnswer(t, w); w.Code != http.StatusNotFound || code != "not_found" {
			t.Fatalf("attempt %d at an unknown account: %d %s; want 404 within the limit", i, w.Code, w.Body)
		}
	}
	if w := call(resetTestTarget, "bearer", proof(t, s, purposeAdminPasswordReset)); w.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt %d: %d %s; want 429 past the address's limit", adminResetsPerAddress+1, w.Code, w.Body)
	}
}

// TestCommunityAdminResetPasswordIsPulseAdmins: the dashboard's reset hands out what pulse-admin reset-password does,
// a generated password the account's own rules accept.
func TestCommunityAdminResetPasswordIsPulseAdmins(t *testing.T) {
	for i := 0; i < 50; i++ {
		p, err := GeneratePassword()
		if err != nil || len(p) != 20 || CheckNewPassword(p) != nil {
			t.Fatalf("GeneratePassword = %q, %v; want 20 characters the rules accept", p, err)
		}
	}
}
