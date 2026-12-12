package avatars

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

const (
	alice = "0d6a5c3e-1f2b-4c7d-9e8f-a1b2c3d4e5f6"
	bob   = "1e7b6d4f-2a3c-4d8e-8f90-b2c3d4e5f6a7"
	carol = "2f8c7e50-3b4d-4e9f-90a1-c3d4e5f6a7b8"
)

type fakeSource struct {
	seeds map[string]string
	err   error
	calls int
	asked []string
	delay time.Duration
}

func (f *fakeSource) AvatarSeeds(ctx context.Context, ids []string) (map[string]string, error) {
	f.calls++
	f.asked = append([]string(nil), ids...)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.seeds, nil
}

func newTestRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	return mr, redis.NewClient(&redis.Options{Addr: mr.Addr()})
}

func count(outcome string) float64 {
	return testutil.ToFloat64(metrics.AvatarSeedLookupTotal.WithLabelValues(outcome))
}

// A nil resolver (no ciphera-id configured) answers an empty map, never nil,
// so a route always serialises `"avatar_seeds":{}`.
func TestNilResolverAnswersAnEmptyMap(t *testing.T) {
	var r *Resolver
	got := r.Seeds(context.Background(), []string{alice})
	if got == nil || len(got) != 0 {
		t.Fatalf("nil resolver = %#v, want an empty non-nil map", got)
	}
	r.Forget(context.Background(), alice) // must not panic
}

// Fresh on every read: id-backend's answer is returned and the copies are made
// to MIRROR it — present seeds stored, absent ids deleted.
func TestSeedsMirrorsIDBackendIntoTheCopies(t *testing.T) {
	mr, rdb := newTestRedis(t)
	mr.Set(keyPrefix+bob, "an-old-seed-from-before") // bob's seed is gone now (e.g. erased)
	src := &fakeSource{seeds: map[string]string{alice: "AliceSeedAliceSeedAlic"}}
	r := newResolver(src, rdb)
	ok0 := count("ok")

	got := r.Seeds(context.Background(), []string{alice, bob})
	if len(got) != 1 || got[alice] != "AliceSeedAliceSeedAlic" {
		t.Fatalf("Seeds = %v", got)
	}
	if v, _ := mr.Get(keyPrefix + alice); v != "AliceSeedAliceSeedAlic" {
		t.Errorf("alice's copy = %q, want her seed", v)
	}
	if ttl := mr.TTL(keyPrefix + alice); ttl != copyTTL {
		t.Errorf("copy TTL = %v, want %v", ttl, copyTTL)
	}
	if mr.Exists(keyPrefix + bob) {
		t.Error("bob's stale copy survived an answer that no longer has him")
	}
	if count("ok") != ok0+1 {
		t.Error("an answered lookup was not counted as ok")
	}
}

// id-backend down: the last good copies answer, so people keep the avatar they
// had instead of flipping back to their default.
func TestSeedsServesTheCopiesWhenIDBackendFails(t *testing.T) {
	mr, rdb := newTestRedis(t)
	mr.Set(keyPrefix+alice, "AliceSeedAliceSeedAlic")
	r := newResolver(&fakeSource{err: errors.New("connection refused")}, rdb)
	stale0, miss0 := count("stale"), count("miss")

	got := r.Seeds(context.Background(), []string{alice, bob})
	if len(got) != 1 || got[alice] != "AliceSeedAliceSeedAlic" {
		t.Fatalf("Seeds during an outage = %v, want alice's copy", got)
	}
	if count("stale") != stale0+1 || count("miss") != miss0 {
		t.Error("an outage served from copies was not counted as stale")
	}

	// Nobody with a copy: an empty answer, counted as a miss.
	got = r.Seeds(context.Background(), []string{carol})
	if len(got) != 0 || count("miss") != miss0+1 {
		t.Fatalf("outage with no copy = %v (miss %v)", got, count("miss")-miss0)
	}
}

// A slow id-backend is cut off at lookupTimeout and the copies answer, so the
// members list never waits on it.
func TestSeedsDoesNotWaitOnASlowIDBackend(t *testing.T) {
	mr, rdb := newTestRedis(t)
	mr.Set(keyPrefix+alice, "AliceSeedAliceSeedAlic")
	r := newResolver(&fakeSource{delay: 5 * time.Second, seeds: map[string]string{}}, rdb)
	start := time.Now()
	got := r.Seeds(context.Background(), []string{alice})
	if el := time.Since(start); el > lookupTimeout+500*time.Millisecond {
		t.Fatalf("Seeds took %v; the timeout is %v", el, lookupTimeout)
	}
	if got[alice] != "AliceSeedAliceSeedAlic" {
		t.Fatalf("Seeds after a timeout = %v, want the copy", got)
	}
}

// Only uuids are asked about, once each, in canonical form; nothing at all is
// asked for an empty or junk list.
func TestSeedsCanonicalisesTheIDs(t *testing.T) {
	src := &fakeSource{seeds: map[string]string{}}
	r := newResolver(src, nil)
	r.Seeds(context.Background(), []string{strings.ToUpper(alice), alice, "not-a-uuid", "", bob})
	if len(src.asked) != 2 || src.asked[0] != alice || src.asked[1] != bob {
		t.Fatalf("asked id-backend for %v, want [%s %s]", src.asked, alice, bob)
	}
	src.calls = 0
	r.Seeds(context.Background(), []string{"junk", ""})
	r.Seeds(context.Background(), nil)
	if src.calls != 0 {
		t.Fatalf("a list with no uuid still called id-backend %d times", src.calls)
	}
}

// Without Redis the lookup still works; an outage then answers empty.
func TestSeedsWithoutRedis(t *testing.T) {
	r := newResolver(&fakeSource{seeds: map[string]string{alice: "AliceSeedAliceSeedAlic"}}, nil)
	if got := r.Seeds(context.Background(), []string{alice}); got[alice] != "AliceSeedAliceSeedAlic" {
		t.Fatalf("Seeds without Redis = %v", got)
	}
	r = newResolver(&fakeSource{err: errors.New("down")}, nil)
	if got := r.Seeds(context.Background(), []string{alice}); len(got) != 0 {
		t.Fatalf("outage without Redis = %v, want empty", got)
	}
}

// The erase cascade's hook: the copy goes with the account.
func TestForgetDeletesTheCopy(t *testing.T) {
	mr, rdb := newTestRedis(t)
	mr.Set(keyPrefix+alice, "AliceSeedAliceSeedAlic")
	newResolver(&fakeSource{}, rdb).Forget(context.Background(), alice)
	if mr.Exists(keyPrefix + alice) {
		t.Fatal("Forget left the copy")
	}
}
