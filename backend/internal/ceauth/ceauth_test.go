//go:build community

package ceauth

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/api"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/sessionmark"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

func TestCommunityPasswordHashAndVerify(t *testing.T) {
	ctx := context.Background()
	h, err := HashPassword(ctx, "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Fatalf("hash = %q, want PHC Argon2id with today's cost", h)
	}
	ok, stale, err := VerifyPassword(ctx, "correct horse battery staple", h)
	if err != nil || !ok || stale {
		t.Fatalf("right password: ok=%v stale=%v err=%v", ok, stale, err)
	}
	if ok, _, err := VerifyPassword(ctx, "correct horse battery stapl", h); err != nil || ok {
		t.Fatalf("wrong password: ok=%v err=%v", ok, err)
	}
	h2, _ := HashPassword(ctx, "correct horse battery staple")
	if h2 == h {
		t.Fatal("two hashes of one password are equal: the salt is not random")
	}
}

// A hash made with a lower cost still checks, and is reported stale so the sign-in stores a fresh one.
func TestCommunityPasswordLowerCostIsStale(t *testing.T) {
	ctx := context.Background()
	salt := []byte("0123456789abcdef")
	key, _ := deriveKey(ctx, "a long enough password", salt, 1, 16*1024, 1, 32)
	old := "$argon2id$v=19$m=16384,t=1,p=1$" + b64(salt) + "$" + b64(key)
	ok, stale, err := VerifyPassword(ctx, "a long enough password", old)
	if err != nil || !ok || !stale {
		t.Fatalf("ok=%v stale=%v err=%v; want a match reported stale", ok, stale, err)
	}
}

// A stored hash that asks for an absurd cost, or is not Argon2id, is refused rather than run.
func TestCommunityPasswordRefusesHostileHashes(t *testing.T) {
	for _, h := range []string{
		"$2a$10$abcdefghijklmnopqrstuuvwxyz012345678901234567890123",                // bcrypt
		"$argon2id$v=19$m=4194304,t=3,p=2$c2FsdHNhbHRzYWx0$aGFzaGhhc2hoYXNoaGFzaA",  // 4 GiB
		"$argon2id$v=19$m=65536,t=1000,p=2$c2FsdHNhbHRzYWx0$aGFzaGhhc2hoYXNoaGFzaA", // 1000 passes
		"$argon2i$v=19$m=65536,t=3,p=2$c2FsdHNhbHRzYWx0$aGFzaGhhc2hoYXNoaGFzaA",     // argon2i
		"not a hash",
	} {
		if _, _, err := VerifyPassword(context.Background(), "whatever password", h); err == nil {
			t.Errorf("accepted %q", h)
		}
	}
}

func TestCommunityNewPasswordRules(t *testing.T) {
	if CheckNewPassword("short") == nil || CheckNewPassword("elevenchars") == nil {
		t.Fatal("a password under 12 characters was accepted")
	}
	if CheckNewPassword("twelve chars") != nil || CheckNewPassword("ééééééééééé1") != nil {
		t.Fatal("a 12-character password was refused (characters are counted, not bytes)")
	}
	if CheckNewPassword(strings.Repeat("a", MaxPasswordBytes+1)) == nil {
		t.Fatal("an over-long password was accepted")
	}
}

// TestCommunitySessionAudienceIsTheAPIs pins this package's audience to the one the API checks.
func TestCommunitySessionAudienceIsTheAPIs(t *testing.T) {
	if sessionAudience != api.AudienceSession {
		t.Fatalf("sessionAudience %q != api.AudienceSession %q", sessionAudience, api.AudienceSession)
	}
}

// TestCommunityAccessTokenPassesTheAPI: a token this package mints is accepted by the API's own middleware for the
// person it names, and refused once its session has an ended mark, so every other route treats it as Ciphera ID's.
func TestCommunityAccessTokenPassesTheAPI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := strings.Repeat("s", 48)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	cfg := &config.Config{JWTSecret: secret, LocalSecret: secret, SessionVerify: "local"}

	r := gin.New()
	r.GET("/who", api.AuthMiddleware(cfg, rdb), api.RequireAuth(), func(c *gin.Context) {
		c.String(http.StatusOK, c.GetString("userID"))
	})
	u := &User{ID: "0b9f2a3e-1111-4222-8333-944444444444", Email: "admin@example.com"}
	now := time.Now()
	tok, err := mintAccess([]byte(secret), "https://analytics.example.com", u, "5d1c0a2b-aaaa-4bbb-8ccc-9ddddddddddd", now)
	if err != nil {
		t.Fatal(err)
	}
	call := func() (int, string) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/who", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	if code, body := call(); code != http.StatusOK || body != u.ID {
		t.Fatalf("fresh token: %d %q, want 200 and the person's id", code, body)
	}
	gotUser, gotSID, err := sessionOf([]byte(secret), tok)
	if err != nil || gotUser != u.ID || gotSID != "5d1c0a2b-aaaa-4bbb-8ccc-9ddddddddddd" {
		t.Fatalf("sessionOf = %q %q %v", gotUser, gotSID, err)
	}

	markSessionEnded(context.Background(), rdb, "5d1c0a2b-aaaa-4bbb-8ccc-9ddddddddddd")
	if v, _ := rdb.Get(context.Background(), sessionmark.SessionKey("5d1c0a2b-aaaa-4bbb-8ccc-9ddddddddddd")).Result(); v == "" {
		t.Fatal("no session-ended mark written")
	}
	if code, _ := call(); code != http.StatusUnauthorized {
		t.Fatalf("token of an ended session: %d, want 401", code)
	}
}

// A mark for every session of a person refuses the tokens issued in an earlier second.
func TestCommunityAllSessionsMark(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	now := time.Now()
	markAllEnded(context.Background(), rdb, "u1", now)
	ended, err := sessionmark.Ended(context.Background(), rdb, "u1", "", now.Add(-time.Second).Unix())
	if err != nil || !ended {
		t.Fatalf("a token from before the mark: ended=%v err=%v", ended, err)
	}
	ended, _ = sessionmark.Ended(context.Background(), rdb, "u1", "", now.Unix())
	if ended {
		t.Fatal("a token from the mark's own second was refused")
	}
	if ttl := mr.TTL(sessionmark.UserKey("u1")); ttl <= AccessTokenTTL {
		t.Fatalf("mark TTL %v, want longer than an access token lives", ttl)
	}
}

func TestCommunitySignInFailureLimits(t *testing.T) {
	for _, withRedis := range []bool{false, true} {
		var l *failLimiter
		if withRedis {
			mr := miniredis.RunT(t)
			l = newFailLimiter(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
		} else {
			l = newFailLimiter(nil)
		}
		ctx := context.Background()
		// * One account from one address: blocked after failsPerPair.
		for i := 0; i < failsPerPair; i++ {
			if b, _ := l.blocked(ctx, "Admin@Example.com", "203.0.113.9"); b {
				t.Fatalf("redis=%v: blocked after %d failures, want after %d", withRedis, i, failsPerPair)
			}
			l.fail(ctx, "admin@example.com ", "203.0.113.9")
		}
		if b, wait := l.blocked(ctx, "ADMIN@example.com", "203.0.113.9"); !b || wait <= 0 {
			t.Fatalf("redis=%v: the pair's limit does not hold (blocked=%v wait=%v)", withRedis, b, wait)
		}
		// * The account's owner, from elsewhere, is not locked out by those failures.
		if b, _ := l.blocked(ctx, "admin@example.com", "198.51.100.1"); b {
			t.Fatalf("redis=%v: failures from one address locked the account everywhere", withRedis)
		}
		// * One address trying many accounts: blocked after failsPerAddress in all.
		for i := 0; i < failsPerAddress-failsPerPair; i++ {
			l.fail(ctx, "someone"+strconv.Itoa(i)+"@example.com", "203.0.113.9")
		}
		if b, _ := l.blocked(ctx, "fresh@example.com", "203.0.113.9"); !b {
			t.Fatalf("redis=%v: the address's limit does not hold", withRedis)
		}
		// * One account from many addresses: blocked after failsPerAccount in all.
		for i := 0; i < failsPerAccount; i++ {
			l.fail(ctx, "target@example.com", "192.0.2."+strconv.Itoa(i%250))
		}
		if b, _ := l.blocked(ctx, "target@example.com", "198.51.100.77"); !b {
			t.Fatalf("redis=%v: the account's limit does not hold", withRedis)
		}
	}
}

func TestCommunityEmailAndNameChecks(t *testing.T) {
	for _, ok := range []string{"admin@example.com", " admin@example.com ", "a.b+c@sub.example.co.uk", "root@localhost"} {
		if _, err := checkEmail(ok); err != nil {
			t.Errorf("checkEmail(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "admin", "Admin <admin@example.com>", "a@b.com, c@d.com", "admin@", "a@b.com\r\nBcc: x@y.com"} {
		if _, err := checkEmail(bad); err == nil {
			t.Errorf("checkEmail(%q) accepted", bad)
		}
	}
	// A name is optional (Cloud's sign-up marks it so): a blank one is no name.
	if n, err := checkName("  "); err != nil || n != "" {
		t.Errorf("checkName(blank) = %q %v, want no name and no error", n, err)
	}
	if _, err := checkName(strings.Repeat("a", 101)); err == nil {
		t.Error("a 101-character name was accepted")
	}
	if n, err := checkName("  Ada Lovelace "); err != nil || n != "Ada Lovelace" {
		t.Errorf("checkName = %q %v", n, err)
	}
	if _, err := checkName("Ada\x07"); err == nil {
		t.Error("a control character was accepted")
	}
}

func TestCommunityDeviceOf(t *testing.T) {
	for ua, want := range map[string]string{
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_5) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Safari/605.1.15":                      "Safari on macOS",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36 Edg/126.0":                   "Edge on Windows",
		"Mozilla/5.0 (X11; Linux x86_64; rv:127.0) Gecko/20100101 Firefox/127.0":                                                                  "Firefox on Linux",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Mobile/15E148 Safari/604.1": "Safari on iOS",
		"curl/8.4.0": "A browser",
	} {
		if got := deviceOf(ua); got != want {
			t.Errorf("deviceOf(%q) = %q, want %q", ua, got, want)
		}
	}
}

func b64(b []byte) string { return base64.RawStdEncoding.EncodeToString(b) }

// BenchmarkCommunityHashPassword measures today's cost (go test -tags community -bench HashPassword -run x
// ./internal/ceauth/). The target is about a quarter of a second a hash on a 2-vCPU server.
func BenchmarkCommunityHashPassword(b *testing.B) {
	ctx := context.Background()
	for i := 0; i < b.N; i++ {
		if _, err := HashPassword(ctx, "correct horse battery staple"); err != nil {
			b.Fatal(err)
		}
	}
}
