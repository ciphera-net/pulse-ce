package identityanchor_test

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/identityanchor"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

func guardCount(outcome string) float64 {
	return testutil.ToFloat64(metrics.ReloadGuard.WithLabelValues(outcome))
}

// A declared reload of a page the same visitor loaded under five seconds ago gets that
// pageview's id; after five seconds, on another page, for another visitor or on another
// site it does not.
func TestAReloadInsideTheWindowIsThePageviewItRepeats(t *testing.T) {
	c, m := newCache(t)
	ctx := context.Background()
	e := pageview("evt-1")
	c.RememberLoad(ctx, e.SiteID, e.SessionID, "/pricing", e.ID)

	if id, ok := c.ReloadOf(ctx, e.SiteID, e.SessionID, "/pricing"); !ok || id != "evt-1" {
		t.Fatalf("ReloadOf = %q, %v; want evt-1, true", id, ok)
	}
	for name, q := range map[string][3]string{
		"another page":    {e.SiteID, e.SessionID, "/about"},
		"another visitor": {e.SiteID, "sess-2", "/pricing"},
		"another site":    {"site-2", e.SessionID, "/pricing"},
	} {
		if _, ok := c.ReloadOf(ctx, q[0], q[1], q[2]); ok {
			t.Errorf("%s matched the reload window", name)
		}
	}

	m.FastForward(identityanchor.ReloadWindow)
	if _, ok := c.ReloadOf(ctx, e.SiteID, e.SessionID, "/pricing"); ok {
		t.Fatal("a reload after the window was folded into the old pageview")
	}
}

// The window runs from the first load: a later load of the same page inside it does not
// move it, as the browser rule never did.
func TestTheWindowIsNotExtendedByALaterLoad(t *testing.T) {
	c, m := newCache(t)
	ctx := context.Background()
	c.RememberLoad(ctx, "site-1", "sess-1", "/", "evt-1")
	m.FastForward(3 * time.Second)
	c.RememberLoad(ctx, "site-1", "sess-1", "/", "evt-2")
	if id, _ := c.ReloadOf(ctx, "site-1", "sess-1", "/"); id != "evt-1" {
		t.Fatalf("ReloadOf = %q, want the first load's id", id)
	}
	m.FastForward(2 * time.Second)
	if _, ok := c.ReloadOf(ctx, "site-1", "sess-1", "/"); ok {
		t.Fatal("a later load stretched the window")
	}
}

// Redis holds a hash, never the path or the session id.
func TestTheGuardStoresNoPath(t *testing.T) {
	c, m := newCache(t)
	c.RememberLoad(context.Background(), "site-1", "sess-1", "/account/settings", "evt-1")
	for _, k := range m.Keys() {
		for _, leak := range []string{"/account/settings", "sess-1", "site-1"} {
			if strings.Contains(k, leak) {
				t.Fatalf("Redis key %q carries %q", k, leak)
			}
		}
	}
}

// Redis failing must never drop a pageview: the reload is stored, and counted.
func TestARedisFailureStoresTheReload(t *testing.T) {
	c, m := newCache(t)
	before := guardCount("error")
	m.SetError("LOADING Redis is loading the dataset in memory")
	if _, ok := c.ReloadOf(context.Background(), "site-1", "sess-1", "/"); ok {
		t.Fatal("a failed read deduplicated a pageview")
	}
	if guardCount("error")-before != 1 {
		t.Fatal("the failure was not counted")
	}
}

// Without Redis there is no guard, and nothing panics.
func TestANilCacheHasNoGuard(t *testing.T) {
	var c *identityanchor.Cache
	c.RememberLoad(context.Background(), "s", "e", "/", "x")
	if _, ok := c.ReloadOf(context.Background(), "s", "e", "/"); ok {
		t.Fatal("a nil cache answered")
	}
}

// stalledRedis accepts connections and never answers: a Redis that is up but stuck.
func stalledRedis(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					if _, err := c.Read(buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	return l.Addr().String()
}

// refusingRedis is an address nothing listens on.
func refusingRedis(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// Every pageview pays for the rule's write, and a declared reload for its read, so a Redis
// that has stopped answering must cost each of them the rule's bound, not the shared
// client's 3 s socket timeout, which a context deadline alone does not shorten (go-redis
// applies it to the dial and the pool wait only). The client is built the way main.go
// builds the shared one: from the URL, nothing else set. Before the bound, measured here:
// stalled, 3.0 s for each call; refused, 2.1 s for the write.
func TestAStalledRedisCostsTheRuleItsBoundNotSeconds(t *testing.T) {
	for name, addr := range map[string]string{"stalled": stalledRedis(t), "refusing connections": refusingRedis(t)} {
		t.Run(name, func(t *testing.T) {
			opt, err := redis.ParseURL("redis://" + addr + "/0")
			if err != nil {
				t.Fatal(err)
			}
			rdb := redis.NewClient(opt)
			t.Cleanup(func() { _ = rdb.Close() })
			c := identityanchor.New(rdb)
			writeErrors, readErrors := guardCount("write_error"), guardCount("error")

			start := time.Now()
			c.RememberLoad(context.Background(), "site-1", "sess-1", "/", "evt-1")
			if took := time.Since(start); took > time.Second {
				t.Errorf("RememberLoad took %v", took)
			}
			start = time.Now()
			if _, ok := c.ReloadOf(context.Background(), "site-1", "sess-1", "/"); ok {
				t.Error("a failed read deduplicated a pageview")
			}
			if took := time.Since(start); took > time.Second {
				t.Errorf("ReloadOf took %v", took)
			}
			if guardCount("write_error")-writeErrors != 1 || guardCount("error")-readErrors != 1 {
				t.Errorf("write_error +%v, error +%v; want one each", guardCount("write_error")-writeErrors, guardCount("error")-readErrors)
			}
		})
	}
}

// A request that ends before the rule's read does is not Redis failing: it is counted
// `aborted`, so the error rate (and its alert) is about Redis alone.
func TestAClientThatLeftIsNotARedisError(t *testing.T) {
	c, _ := newCache(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	aborted, errs, writeErrors := guardCount("aborted"), guardCount("error"), guardCount("write_error")
	c.RememberLoad(ctx, "site-1", "sess-1", "/", "evt-1")
	if _, ok := c.ReloadOf(ctx, "site-1", "sess-1", "/"); ok {
		t.Fatal("a cancelled read answered")
	}
	if guardCount("aborted")-aborted != 1 || guardCount("error") != errs || guardCount("write_error") != writeErrors {
		t.Fatalf("aborted +%v, error +%v, write_error +%v; want 1, 0, 0",
			guardCount("aborted")-aborted, guardCount("error")-errs, guardCount("write_error")-writeErrors)
	}
}

// RememberLoad says whether it wrote the record, so the handler takes back only its own:
// a load already inside the window owns the record and keeps it. ForgetLoad removes it, and
// a reload of that page is then stored.
func TestOnlyTheLoadThatWroteTheRecordTakesItBack(t *testing.T) {
	c, _ := newCache(t)
	ctx := context.Background()
	if !c.RememberLoad(ctx, "site-1", "sess-1", "/", "evt-1") {
		t.Fatal("the first load did not report writing the record")
	}
	if c.RememberLoad(ctx, "site-1", "sess-1", "/", "evt-2") {
		t.Fatal("a second load inside the window reported writing the record the first one owns")
	}
	if id, _ := c.ReloadOf(ctx, "site-1", "sess-1", "/"); id != "evt-1" {
		t.Fatalf("ReloadOf = %q, want the first load's id", id)
	}
	c.ForgetLoad(ctx, "site-1", "sess-1", "/", "evt-1")
	if _, ok := c.ReloadOf(ctx, "site-1", "sess-1", "/"); ok {
		t.Fatal("a taken-back load still answered a reload")
	}
	var none *identityanchor.Cache
	if none.RememberLoad(ctx, "s", "e", "/", "x") {
		t.Fatal("a nil cache reported a write")
	}
	none.ForgetLoad(ctx, "s", "e", "/", "x")
}

// A take-back that comes after the load's window ran out (a slow exit) finds a newer load's
// record and leaves it: that load is still answering its reloads.
func TestALateTakeBackLeavesANewerLoadsRecord(t *testing.T) {
	c, m := newCache(t)
	ctx := context.Background()
	if !c.RememberLoad(ctx, "site-1", "sess-1", "/", "evt-1") {
		t.Fatal("the first load did not report writing the record")
	}
	m.FastForward(identityanchor.ReloadWindow)
	if !c.RememberLoad(ctx, "site-1", "sess-1", "/", "evt-2") {
		t.Fatal("a load after the window did not report writing its record")
	}
	c.ForgetLoad(ctx, "site-1", "sess-1", "/", "evt-1")
	if id, _ := c.ReloadOf(ctx, "site-1", "sess-1", "/"); id != "evt-2" {
		t.Fatalf("ReloadOf = %q, want evt-2: a late take-back removed a newer load's record", id)
	}
	c.ForgetLoad(ctx, "site-1", "sess-1", "/", "evt-2")
	if _, ok := c.ReloadOf(ctx, "site-1", "sess-1", "/"); ok {
		t.Fatal("the newer load could not take back its own record")
	}
}

// A write whose outcome the client cannot know (its bound passed, but Redis ran the SET
// later) reports a possible write, so the handler owes a take-back; the take-back is a
// compare-and-delete on the load's own id, so it removes the record if the write landed.
// Reported as not written, a refused load's late record folded a reload into a pageview
// nobody kept (review 25-10-2026, H7).
func TestAWriteOfUnknownOutcomeIsTakenBackIfItLanded(t *testing.T) {
	m := miniredis.RunT(t)
	var delayed atomic.Bool
	m.Server().SetPreHook(func(_ *server.Peer, cmd string, args ...string) bool {
		if cmd == "SET" && len(args) > 0 && strings.HasPrefix(args[0], "pulse:reload:") && delayed.CompareAndSwap(false, true) {
			time.Sleep(600 * time.Millisecond) // past the bound below; the SET then runs
		}
		return false
	})
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	c := identityanchor.NewWithBound(rdb, 200*time.Millisecond)
	ctx := context.Background()
	writeErrors := guardCount("write_error")

	if !c.RememberLoad(ctx, "site-1", "sess-1", "/", "evt-1") {
		t.Fatal("a write that timed out reported no write: a refused load would owe no take-back")
	}
	if guardCount("write_error")-writeErrors != 1 {
		t.Fatalf("write_error +%v, want 1", guardCount("write_error")-writeErrors)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(m.Keys()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(m.Keys()) != 1 {
		t.Fatalf("setup: the late SET never landed (%v)", m.Keys())
	}
	c.ForgetLoad(ctx, "site-1", "sess-1", "/", "evt-1")
	if _, ok := c.ReloadOf(ctx, "site-1", "sess-1", "/"); ok {
		t.Fatal("the take-back left a record its own late write had made")
	}
}

// A failed take-back is counted: it leaves a refused pageview's record answering reloads
// for the rest of its five seconds, so it must not pass silently (review 25-10-2026, H8).
func TestAFailedTakeBackIsCounted(t *testing.T) {
	c, m := newCache(t)
	ctx := context.Background()
	if !c.RememberLoad(ctx, "site-1", "sess-1", "/", "evt-1") {
		t.Fatal("setup: the write failed")
	}
	before := guardCount("forget_error")
	m.SetError("LOADING Redis is loading the dataset in memory")
	c.ForgetLoad(ctx, "site-1", "sess-1", "/", "evt-1")
	if guardCount("forget_error")-before != 1 {
		t.Fatalf("forget_error +%v, want 1", guardCount("forget_error")-before)
	}
}
