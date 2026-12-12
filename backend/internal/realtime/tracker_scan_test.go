package realtime

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// * scanCountSpy is a go-redis Hook that records the COUNT argument of every SCAN
// * command issued on the wrapped client. miniredis's own SCAN implementation ignores
// * COUNT entirely (it always returns every matching key in one page), so the only way
// * to pin what this package actually SENDS is to inspect the command on the wire via a
// * hook — reading the constant back would not prove the call sites use it.
type scanCountSpy struct {
	counts []int64
}

func (s *scanCountSpy) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return next(ctx, network, addr)
	}
}

func (s *scanCountSpy) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "scan" {
			args := cmd.Args()
			for i, a := range args {
				if s2, ok := a.(string); ok && s2 == "count" && i+1 < len(args) {
					switch v := args[i+1].(type) {
					case int64:
						s.counts = append(s.counts, v)
					case int:
						s.counts = append(s.counts, int64(v))
					}
				}
			}
		}
		return next(ctx, cmd)
	}
}

func (s *scanCountSpy) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		return next(ctx, cmds)
	}
}

// TestGetActiveVisitorsByPageScansWithCount1000 pins the COUNT argument
// GetActiveVisitorsByPage sends on every SCAN call.
//
// Redis holds ~53k pulse:realtime:* keys in production; at the old COUNT 100, a
// single full-keyspace scan took ~530 round trips. This asserts the real value sent
// on the wire, not the constant in isolation, so a revert of the call site (while
// leaving the constant's declaration alone) still fails this test.
//
// MUTATION CHECK: change the `scanCount` argument back to a literal `100` in the
// t.client.Scan call inside GetActiveVisitorsByPage and this fails.
func TestGetActiveVisitorsByPageScansWithCount1000(t *testing.T) {
	m := miniredis.RunT(t)
	spy := &scanCountSpy{}
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	rdb.AddHook(spy)
	tracker := NewTracker(rdb)
	t.Cleanup(func() { _ = tracker.Close(); _ = rdb.Close() })

	for i := 0; i < 3; i++ {
		m.ZAdd("pulse:realtime:pages:site1:/a", float64(time.Now().Unix()), "sess1")
	}

	if _, err := tracker.GetActiveVisitorsByPage("site1", 10); err != nil {
		t.Fatalf("GetActiveVisitorsByPage: %v", err)
	}

	if len(spy.counts) == 0 {
		t.Fatal("no SCAN command observed on the wire; the spy or the test setup is broken")
	}
	// Asserted against the literal 1000, not the scanCount constant: comparing against
	// the constant would pass even if the constant itself regressed back to 100, since
	// both the call site and the assertion would move together.
	for _, c := range spy.counts {
		if c != 1000 {
			t.Fatalf("GetActiveVisitorsByPage issued SCAN with COUNT %d, want 1000", c)
		}
	}
}

// TestCleanupExpiredScansWithCount1000 is cleanupExpired's equivalent of the test
// above — the COUNT hint on both scanAndClean call sites (sessions and per-page keys)
// must be scanCount (1000), the value that keeps a full-keyspace cleanup pass under
// its 10s deadline at production's key volume.
//
// MUTATION CHECK: change either `scanCount` argument in cleanupExpired's two
// t.client.Scan calls back to a literal `100` and this fails.
func TestCleanupExpiredScansWithCount1000(t *testing.T) {
	m := miniredis.RunT(t)
	spy := &scanCountSpy{}
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	rdb.AddHook(spy)
	tracker := NewTracker(rdb)
	t.Cleanup(func() { _ = tracker.Close(); _ = rdb.Close() })

	past := float64(time.Now().Add(-realtimeWindow - time.Minute).Unix())
	m.ZAdd("pulse:realtime:sessions:site1", past, "sess1")
	m.ZAdd("pulse:realtime:pages:site1:/a", past, "sess1")

	tracker.cleanupExpired()

	if len(spy.counts) == 0 {
		t.Fatal("no SCAN command observed on the wire; the spy or the test setup is broken")
	}
	// Literal 1000 for the same reason as the test above: comparing to the scanCount
	// constant would not catch a regression of the constant's own value.
	for _, c := range spy.counts {
		if c != 1000 {
			t.Fatalf("cleanupExpired issued SCAN with COUNT %d, want 1000", c)
		}
	}
}

// TestGetActiveVisitorsByPageIsBoundToTrackerContext pins that GetActiveVisitorsByPage
// derives its context from the tracker's own t.ctx (bounded by
// activeVisitorsByPageTimeout) rather than context.Background(). A Background()-rooted
// call can never be cancelled by anything the tracker controls, which is exactly what
// let a slow Redis — or a cursor loop over tens of thousands of keys — hold a
// dashboard request open forever.
//
// Proof technique: close the tracker (cancels t.ctx) BEFORE calling
// GetActiveVisitorsByPage. With the fix, the derived context is already done, so the
// very first SCAN fails immediately with a context error. Under the old
// context.Background() implementation this call is entirely insulated from the
// tracker's lifecycle and would succeed against the still-reachable miniredis
// instance.
//
// MUTATION CHECK: replace `context.WithTimeout(t.ctx, activeVisitorsByPageTimeout)`
// with `context.Background()` (reverting PULSE's fix) and this fails — the call
// succeeds instead of erroring.
func TestGetActiveVisitorsByPageIsBoundToTrackerContext(t *testing.T) {
	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	tracker := NewTracker(rdb)
	t.Cleanup(func() { _ = rdb.Close() })

	m.ZAdd("pulse:realtime:pages:site1:/a", float64(time.Now().Unix()), "sess1")

	// Cancel the tracker's own context without touching the Redis connection.
	if err := tracker.Close(); err != nil {
		t.Fatalf("tracker.Close: %v", err)
	}

	_, err := tracker.GetActiveVisitorsByPage("site1", 10)
	if err == nil {
		t.Fatal("GetActiveVisitorsByPage succeeded against a closed tracker context; " +
			"it must derive its context from t.ctx, not context.Background(), to fail here")
	}
}
