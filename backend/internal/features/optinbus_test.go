package features

// OptIns.Kick and OptInBus (05-12-2026, ruling R68): a beta switch changed on one replica is
// read again on every replica at once, not at its next refresh.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// eventually waits up to two seconds for cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not within 2 s: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestOptInsKickIsSafeOnNilAndZeroAndNeverBlocks(t *testing.T) {
	var nilSet *OptIns
	nilSet.Kick() // must not panic
	var zero OptIns
	done := make(chan struct{})
	go func() {
		for i := 0; i < 5; i++ {
			zero.Kick() // nothing drains it: only the first fills the slot, the rest pass by
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Kick blocked with no Run draining it")
	}
	if n := len(zero.kicks()); n != 1 {
		t.Errorf("kick slot holds %d, want 1", n)
	}
}

// fakeTable is the database as Run reads it: a read takes its snapshot when it STARTS, as a query
// does, and a test can hold a read open to stand for a slow one.
type fakeTable struct {
	mu    sync.Mutex
	ids   []string
	gate  chan struct{}
	reads int
}

func (f *fakeTable) load(context.Context) ([]string, error) {
	f.mu.Lock()
	f.reads++
	snapshot := append([]string(nil), f.ids...)
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return snapshot, nil
}

func (f *fakeTable) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func TestOptInsKickReadsAgainBeforeTheNextTick(t *testing.T) {
	var o OptIns
	table := &fakeTable{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go o.Run(ctx, table.load, time.Hour) // the tick never comes in this test
	eventually(t, "the first read", func() bool { return table.readCount() == 1 })

	table.mu.Lock()
	table.ids = []string{"org-new"}
	table.mu.Unlock()
	o.Kick()
	eventually(t, "the kicked read", func() bool { return o.Has("org-new") })
	if n := table.readCount(); n != 2 {
		t.Errorf("reads = %d, want 2 (the first and the kicked one)", n)
	}
}

// The race the bus exists for: a read that started before a team's switch was committed answers
// without it. The kick sent after the commit must be followed by a read that started after it, so
// the later answer is the one kept; and kicks that arrive while a read runs add up to ONE more read.
func TestOptInsAReadThatStartedBeforeTheChangeIsFollowedByOneThatStartedAfter(t *testing.T) {
	var o OptIns
	table := &fakeTable{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go o.Run(ctx, table.load, time.Hour)
	eventually(t, "the first read", func() bool { return table.readCount() == 1 })

	// A slow read starts while the table does not have the team yet.
	gate := make(chan struct{})
	table.mu.Lock()
	table.gate = gate
	table.mu.Unlock()
	o.Kick()
	eventually(t, "the slow read to start", func() bool { return table.readCount() == 2 })

	// The change commits; this replica sets it at once and the bus kicks, several times.
	table.mu.Lock()
	table.ids = []string{"org-new"}
	table.gate = nil
	table.mu.Unlock()
	o.Set("org-new", true)
	for i := 0; i < 5; i++ {
		o.Kick()
	}

	close(gate) // the slow read answers its stale snapshot, without the team
	eventually(t, "the read after the change", func() bool { return table.readCount() == 3 && o.Has("org-new") })
	time.Sleep(50 * time.Millisecond)
	if n := table.readCount(); n != 3 {
		t.Errorf("reads = %d, want 3: five kicks during one read add up to one more read", n)
	}
	if !o.Has("org-new") {
		t.Error("the stale read's answer was kept over the later one")
	}
}

func TestOptInBusAnnounceKicksEveryListenerOfItsEnvironmentOnly(t *testing.T) {
	mr := miniredis.RunT(t)
	client := func() *redis.Client {
		c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	// Two replicas of production, one of staging, each with its own connection, as pods have.
	prodA, prodB := NewOptInBus(client(), " Production "), NewOptInBus(client(), "production")
	staging := NewOptInBus(client(), "staging")
	if got, want := prodA.Channel(), "pulse:beta-optins:production"; got != want {
		t.Fatalf("channel = %q, want %q", got, want)
	}
	if got := NewOptInBus(nil, "").Channel(); got != "pulse:beta-optins:unknown" {
		t.Errorf("an empty environment gives %q, want pulse:beta-optins:unknown", got)
	}

	var a, b, s OptIns
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go prodA.Listen(ctx, &a)
	go prodB.Listen(ctx, &b)
	go staging.Listen(ctx, &s)
	eventually(t, "three subscriptions", func() bool {
		return mr.PubSubNumSub(prodA.Channel())[prodA.Channel()] == 2 &&
			mr.PubSubNumSub(staging.Channel())[staging.Channel()] == 1
	})

	prodA.Announce(ctx)
	eventually(t, "both production replicas kicked, the announcer included", func() bool {
		return len(a.kicks()) == 1 && len(b.kicks()) == 1
	})
	time.Sleep(50 * time.Millisecond)
	if len(s.kicks()) != 0 {
		t.Error("a production announcement kicked a staging replica")
	}
}

func TestOptInBusWithoutRedisDoesNothing(t *testing.T) {
	bus := NewOptInBus(nil, "production")
	bus.Announce(context.Background()) // must not panic
	var nilBus *OptInBus
	nilBus.Announce(context.Background())
	done := make(chan struct{})
	go func() {
		var o OptIns
		bus.Listen(context.Background(), &o)
		nilBus.Listen(context.Background(), &o)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Listen without Redis did not return")
	}
}

func TestOptInBusAnnounceGivesUpOnAnUnreachableRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = c.Close() })
	mr.Close() // the server is gone: Announce logs and returns, the request goes on
	start := time.Now()
	NewOptInBus(c, "production").Announce(context.Background())
	if d := time.Since(start); d > announceTimeout+time.Second {
		t.Errorf("Announce took %s with Redis down, want at most about %s", d, announceTimeout)
	}
}
