package sessionmark

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// 🔴 THE KEY NAMES ARE CIPHERA ID'S CONTRACT (ciphera-id internal/sessionmark
// pins the same literals). Changing either side alone makes Pulse's check a no-op.
func TestKeyNamesAreCipheraIDsContract(t *testing.T) {
	if got := UserKey("u-1"); got != "auth:sessions-ended:u-1" {
		t.Errorf("UserKey = %q", got)
	}
	if got := SessionKey("f-1"); got != "auth:session-ended:f-1" {
		t.Errorf("SessionKey = %q", got)
	}
}

func TestEndedReadsBothMarksWithCipheraIDsRules(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	at := time.Now().Unix()
	_ = mr.Set(UserKey("u-1"), strconv.FormatInt(at, 10))
	_ = mr.Set(SessionKey("f-7"), "1")
	for _, tc := range []struct {
		name, user, sid string
		iat             int64
		want            bool
	}{
		{"account ended after the token", "u-1", "f-1", at - 1, true},
		{"token from the same second (a sign-in right after)", "u-1", "f-2", at, false},
		{"another account", "u-2", "f-3", at - 600, false},
		{"ended session", "u-3", "f-7", at - 60, true},
		{"the account's other session", "u-3", "f-8", at - 60, false},
		{"no sid", "u-3", "", at - 60, false},
	} {
		got, err := Ended(ctx, rdb, tc.user, tc.sid, tc.iat)
		if err != nil || got != tc.want {
			t.Errorf("%s: Ended = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
	mr.Close()
	if got, err := Ended(ctx, rdb, "u-1", "f-1", 0); err == nil || got {
		t.Errorf("dead Redis: Ended = %v, %v; want false and an error", got, err)
	}
}
