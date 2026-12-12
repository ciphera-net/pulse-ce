package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/sessionmark"
)

// AuthMiddleware refuses a token whose session Ciphera ID has ended
// (internal/sessionmark), so a password change, a sign-out or an operator's
// revoke takes effect on Pulse at once instead of after the token's 15 minutes.

const marksTestSecret = "test-secret-at-least-32-chars-for-signing"

func sessionToken(t *testing.T, sub, sid string, iat time.Time) string {
	t.Helper()
	claims := jwt.MapClaims{
		"sub": sub,
		"iat": iat.Unix(),
		"exp": iat.Add(15 * time.Minute).Unix(),
		"aud": []string{"ciphera:id", "ciphera:pulse"},
	}
	if sid != "" {
		claims["sid"] = sid
	}
	return mintClaims(t, marksTestSecret, claims)
}

func marksRouter(marks redis.Cmdable) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(AuthMiddleware(&config.Config{JWTSecret: marksTestSecret}, marks), RequireAuth())
	r.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })
	return r
}

func callRouter(r *gin.Engine, token string) (int, string, time.Duration) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	start := time.Now()
	r.ServeHTTP(w, req)
	var body map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body["code"], time.Since(start)
}

func TestAuthMiddleware_EndedSessionsAreRefused(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	r := marksRouter(rdb)
	issued := time.Now().Add(-5 * time.Minute)

	if code, _, _ := callRouter(r, sessionToken(t, "u-1", "f-1", issued)); code != http.StatusOK {
		t.Fatalf("no mark: status %d, want 200", code)
	}

	now := time.Now()
	_ = mr.Set(sessionmark.UserKey("u-1"), strconv.FormatInt(now.Unix(), 10))
	refusals := counterValue(t, metrics.SessionMarkRefusals)
	if code, reason, _ := callRouter(r, sessionToken(t, "u-1", "f-1", issued)); code != http.StatusUnauthorized || reason != "session_ended" {
		t.Fatalf("account ended: %d %q, want 401 session_ended", code, reason)
	}
	if got := counterValue(t, metrics.SessionMarkRefusals); got != refusals+1 {
		t.Errorf("refusals counter moved %v, want +1", got-refusals)
	}
	if code, _, _ := callRouter(r, sessionToken(t, "u-1", "f-2", now)); code != http.StatusOK {
		t.Errorf("a token from the revocation's own second: status %d, want 200", code)
	}

	_ = mr.Set(sessionmark.SessionKey("f-7"), "1")
	if code, reason, _ := callRouter(r, sessionToken(t, "u-3", "f-7", issued)); code != http.StatusUnauthorized || reason != "session_ended" {
		t.Errorf("ended session: %d %q, want 401 session_ended", code, reason)
	}
	if code, _, _ := callRouter(r, sessionToken(t, "u-3", "f-8", issued)); code != http.StatusOK {
		t.Errorf("the account's other session: status %d, want 200", code)
	}
}

// 🔴 FAIL OPEN (ruling, 07-11-2026), counted, and backed off: after a failure
// the check is skipped for sessionMarkBackoff, so an outage does not add the read
// timeout to every request.
func TestAuthMiddleware_UnreachableRedisAcceptsCountsAndBacksOff(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	r := marksRouter(rdb)
	tok := sessionToken(t, "u-1", "f-1", time.Now().Add(-time.Minute))

	mr.Close()
	before := counterValue(t, metrics.SessionMarkErrors.WithLabelValues("read"))
	if code, _, _ := callRouter(r, tok); code != http.StatusOK {
		t.Fatalf("Redis down: status %d, want 200 (fail open)", code)
	}
	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}
	_ = mr.Set(sessionmark.UserKey("u-1"), strconv.FormatInt(time.Now().Unix(), 10))
	code, _, took := callRouter(r, tok)
	if code != http.StatusOK || took >= sessionMarkReadTimeout {
		t.Fatalf("inside the backoff: status %d after %s, want 200 without a Redis wait", code, took)
	}
	if got := counterValue(t, metrics.SessionMarkErrors.WithLabelValues("read")); got != before+2 {
		t.Errorf("read errors counter moved %v, want +2 (the failure and the skipped check)", got-before)
	}
}

func TestAuthMiddleware_NoMarksStoreIsNoCheck(t *testing.T) {
	if code, _, _ := callRouter(marksRouter(nil), sessionToken(t, "u-1", "f-1", time.Now().Add(-time.Minute))); code != http.StatusOK {
		t.Fatalf("nil marks: status %d, want 200", code)
	}
}
