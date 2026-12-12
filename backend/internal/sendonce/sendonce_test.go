package sendonce_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/sendonce"
)

const key = "3f2504e0-4f89-41d3-9a0c-0305e82c3301"

func newGuard(t *testing.T) (*sendonce.Guard, *miniredis.Miniredis) {
	t.Helper()
	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return sendonce.NewWithBound(rdb, 5*time.Second), m
}

func count(outcome string) float64 {
	return testutil.ToFloat64(metrics.SendOnce.WithLabelValues(outcome))
}

func TestTheFirstSendClaimsAndARepeatIsRecognised(t *testing.T) {
	g, _ := newGuard(t)
	ctx := context.Background()
	first, repeat := count("first"), count("repeat")

	if c := g.Claim(ctx, "site-1", key); c.Repeat {
		t.Fatal("the first send with a key was taken for a repeat")
	}
	if c := g.Claim(ctx, "site-1", key); !c.Repeat {
		t.Fatal("a second send with the same key was not recognised as a repeat")
	}
	if got := count("first") - first; got != 1 {
		t.Errorf("first counted %v times, want 1", got)
	}
	if got := count("repeat") - repeat; got != 1 {
		t.Errorf("repeat counted %v times, want 1", got)
	}
}

// * The same key on another site is another event: the claim is per site, so one site's sends can
// * never answer for another's.
func TestAClaimBelongsToOneSite(t *testing.T) {
	g, _ := newGuard(t)
	ctx := context.Background()
	g.Claim(ctx, "site-1", key)
	if c := g.Claim(ctx, "site-2", key); c.Repeat {
		t.Fatal("a key claimed on site-1 made site-2's send a repeat")
	}
}

// * uuid.Parse accepts other spellings of one UUID, and resolveEventID takes any of them as the id,
// * so the claim is made on the canonical form: one event, however its key is written.
func TestAKeyIsClaimedInItsCanonicalSpelling(t *testing.T) {
	g, _ := newGuard(t)
	ctx := context.Background()
	g.Claim(ctx, "site-1", key)
	for _, other := range []string{strings.ToUpper(key), "{" + key + "}", "urn:uuid:" + key} {
		if c := g.Claim(ctx, "site-1", other); !c.Repeat {
			t.Errorf("%q was not the same claim as %q", other, key)
		}
	}
}

func TestAClaimIsKeptForAnHour(t *testing.T) {
	g, m := newGuard(t)
	g.Claim(context.Background(), "site-1", key)
	keys := m.Keys()
	if len(keys) != 1 {
		t.Fatalf("want one claim in Redis, got %v", keys)
	}
	// * The tracker retries for 30 minutes; the claim must outlive that with room to spare.
	if sendonce.TTL != time.Hour {
		t.Fatalf("TTL is %v, want 1h", sendonce.TTL)
	}
	if ttl := m.TTL(keys[0]); ttl != sendonce.TTL {
		t.Fatalf("claim TTL %v, want %v", ttl, sendonce.TTL)
	}
	// * The key holds no request data: the site id and the event's own random key.
	if !strings.HasPrefix(keys[0], "pulse:sendonce:site-1:") {
		t.Errorf("unexpected claim name %q", keys[0])
	}
	m.FastForward(time.Hour + time.Second)
	if c := g.Claim(context.Background(), "site-1", key); c.Repeat {
		t.Fatal("a claim outlived its hour")
	}
}

// * A send the handler kept nothing of (429, 503, 500) gives its claim back, so the retry that
// * answer invites is stored rather than answered as a repeat.
func TestAReleasedClaimLetsTheRetryThrough(t *testing.T) {
	g, _ := newGuard(t)
	ctx := context.Background()
	released := count("released")
	c := g.Claim(ctx, "site-1", key)
	g.Release(ctx, c)
	if got := count("released") - released; got != 1 {
		t.Errorf("released counted %v times, want 1", got)
	}
	if retry := g.Claim(ctx, "site-1", key); retry.Repeat {
		t.Fatal("the retry of a released send was taken for a repeat")
	}
}

// * A release that comes after its claim expired and a later send claimed the key must not delete
// * that later claim: it deletes only a claim holding its own token.
func TestALateReleaseLeavesALaterClaimAlone(t *testing.T) {
	g, m := newGuard(t)
	ctx := context.Background()
	old := g.Claim(ctx, "site-1", key)
	m.FastForward(time.Hour + time.Second)
	g.Claim(ctx, "site-1", key) // a later send owns the key now
	g.Release(ctx, old)
	if c := g.Claim(ctx, "site-1", key); !c.Repeat {
		t.Fatal("a late release deleted a later send's claim")
	}
}

// * Redis failing never costs an event: the send is treated as a first send and stored.
func TestRedisDownFailsOpen(t *testing.T) {
	g, m := newGuard(t)
	m.Close()
	errs := count("error")
	c := g.Claim(context.Background(), "site-1", key)
	if c.Repeat {
		t.Fatal("a send was answered as a repeat while Redis was down")
	}
	if got := count("error") - errs; got != 1 {
		t.Errorf("error counted %v times, want 1", got)
	}
	g.Release(context.Background(), c) // must not panic, and is counted
}

func TestRepeatsAndEmptyClaimsReleaseNothing(t *testing.T) {
	g, _ := newGuard(t)
	ctx := context.Background()
	g.Claim(ctx, "site-1", key)
	repeat := g.Claim(ctx, "site-1", key)
	g.Release(ctx, repeat)           // a repeat holds nothing
	g.Release(ctx, sendonce.Claim{}) // nor does an empty claim
	if c := g.Claim(ctx, "site-1", key); !c.Repeat {
		t.Fatal("releasing a repeat or an empty claim gave back the first send's claim")
	}
}

func TestANilGuardAndANilClientClaimNothing(t *testing.T) {
	var nilGuard *sendonce.Guard
	for name, g := range map[string]*sendonce.Guard{"nil guard": nilGuard, "nil client": sendonce.New(nil)} {
		c := g.Claim(context.Background(), "site-1", key)
		if c.Repeat {
			t.Errorf("%s: claimed a repeat", name)
		}
		g.Release(context.Background(), c)
	}
}

func TestAKeyThatIsNotAUUIDClaimsNothing(t *testing.T) {
	g, m := newGuard(t)
	for _, k := range []string{"", "not-a-uuid", "12345"} {
		if c := g.Claim(context.Background(), "site-1", k); c.Repeat {
			t.Errorf("%q: claimed a repeat", k)
		}
	}
	if keys := m.Keys(); len(keys) != 0 {
		t.Fatalf("a non-UUID key wrote a claim: %v", keys)
	}
}
