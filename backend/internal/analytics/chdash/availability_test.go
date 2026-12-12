package chdash

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// newTestClientForAvailability opens a Client against an address nothing listens on (Open does
// no I/O at all — see its own doc comment) and immediately overrides pingFunc, so every test in
// this file drives availability entirely through its OWN injectable pinger, never the network and
// never a live ClickHouse — these run in every `go test` pass with no TEST_CLICKHOUSE_ADDR. A real
// *sql.DB (even one that can never successfully dial) is still needed so Close() has something to
// close.
func newTestClientForAvailability() *Client {
	return Open(Config{
		Addr: []string{"127.0.0.1:1"}, Database: "default",
		MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: time.Minute, DialTimeout: time.Second,
	})
}

// TestAvailabilityProbe_DownNeverExits proves the "down" half of PULSE-236 task 4's own test
// list: a pinger that always fails drives Available() to false and keeps it there — and, just as
// important, never calls os.Exit or panics; the probe is a plain loop a test can run safely.
func TestAvailabilityProbe_DownNeverExits(t *testing.T) {
	c := newTestClientForAvailability()
	wantErr := errors.New("synthetic: clickhouse unreachable")
	var calls atomic.Int32
	called := make(chan struct{}, 8)
	c.pingFunc = func(context.Context) error {
		calls.Add(1)
		select {
		case called <- struct{}{}:
		default:
		}
		return wantErr
	}

	if c.Available() {
		t.Fatal("Available() must start false, before any probe has ever run")
	}

	c.StartAvailabilityProbe(20*time.Millisecond, time.Second)
	t.Cleanup(func() { _ = c.Close() })

	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("pingFunc was never called — probe did not start")
	}

	if c.Available() {
		t.Error("Available() = true after a failing probe, want false")
	}
	if calls.Load() < 1 {
		t.Error("expected at least one probe call")
	}
}

// TestAvailabilityProbe_UpWithinOneProbe proves the "up" half: a succeeding pinger makes
// Available() true within ONE probe — StartAvailabilityProbe probes immediately at start, not
// only after the first full interval, so this must not need to wait out `interval` at all.
func TestAvailabilityProbe_UpWithinOneProbe(t *testing.T) {
	c := newTestClientForAvailability()
	probed := make(chan struct{}, 1)
	c.pingFunc = func(context.Context) error {
		select {
		case probed <- struct{}{}:
		default:
		}
		return nil
	}

	// A long interval: if the implementation waited for the interval before its first probe,
	// this test would time out well before the (very generous) deadline below ever fires.
	c.StartAvailabilityProbe(time.Hour, time.Second)
	t.Cleanup(func() { _ = c.Close() })

	select {
	case <-probed:
	case <-time.After(2 * time.Second):
		t.Fatal("first probe never ran within 2s of StartAvailabilityProbe — must probe immediately, not wait for `interval`")
	}

	deadline := time.Now().Add(2 * time.Second)
	for !c.Available() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !c.Available() {
		t.Error("Available() did not become true within one probe")
	}
}

// TestAvailabilityProbe_TransitionsLoggedOnceEachNotPerProbe exercises down -> up -> down and
// asserts the STATE transitions themselves (the thing a caller can observe through Available()),
// not log output — but pins that repeated identical outcomes do not oscillate or otherwise
// corrupt the flag, which is the behavioural half of "logged once, never per request".
func TestAvailabilityProbe_TransitionsLoggedOnceEachNotPerProbe(t *testing.T) {
	c := newTestClientForAvailability()
	var up atomic.Bool
	tick := make(chan struct{}, 32)
	c.pingFunc = func(context.Context) error {
		select {
		case tick <- struct{}{}:
		default:
		}
		if up.Load() {
			return nil
		}
		return errors.New("synthetic: down")
	}

	drainTicks := func(n int) {
		for i := 0; i < n; i++ {
			select {
			case <-tick:
			case <-time.After(2 * time.Second):
				t.Fatalf("probe did not tick a %d-th time within 2s", i+1)
			}
		}
	}

	c.StartAvailabilityProbe(10*time.Millisecond, 500*time.Millisecond)
	t.Cleanup(func() { _ = c.Close() })

	drainTicks(1)
	time.Sleep(20 * time.Millisecond)
	if c.Available() {
		t.Fatal("expected Available() == false while pingFunc fails")
	}

	up.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for !c.Available() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !c.Available() {
		t.Fatal("expected Available() == true once pingFunc starts succeeding")
	}

	up.Store(false)
	deadline = time.Now().Add(2 * time.Second)
	for c.Available() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if c.Available() {
		t.Fatal("expected Available() == false again once pingFunc starts failing again")
	}
}

// TestAvailabilityProbe_StopsOnClose proves "no goroutine leak": once Close() returns, the probe
// goroutine has actually exited — no further pingFunc calls arrive, ever.
func TestAvailabilityProbe_StopsOnClose(t *testing.T) {
	c := newTestClientForAvailability()
	var calls atomic.Int32
	c.pingFunc = func(context.Context) error {
		calls.Add(1)
		return nil
	}

	c.StartAvailabilityProbe(5*time.Millisecond, 200*time.Millisecond)

	deadline := time.Now().Add(1 * time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if calls.Load() < 2 {
		t.Fatal("probe did not tick at least twice before Close — nothing to prove here")
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	afterClose := calls.Load()
	time.Sleep(100 * time.Millisecond) // comfortably more than the 5ms interval
	if got := calls.Load(); got != afterClose {
		t.Errorf("pingFunc was called %d more time(s) AFTER Close() returned — goroutine leak", got-afterClose)
	}
}

// TestClient_CloseWithoutStartingProbe proves Close is safe (no nil-channel hang) when
// StartAvailabilityProbe was never called — the shape every existing chdash test that only calls
// Open+Close already relies on.
func TestClient_CloseWithoutStartingProbe(t *testing.T) {
	c := newTestClientForAvailability()
	done := make(chan error, 1)
	go func() { done <- c.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close() hung — probeDone must stay nil-safe when the probe was never started")
	}
}

// TestRecordQueryAvailability pins recordQueryAvailability's own contract: success -> true,
// a connection-class error -> false, and anything else (a logical ClickHouse exception, a stale
// watermark) leaves Available() exactly where it already was.
func TestRecordQueryAvailability(t *testing.T) {
	c := newTestClientForAvailability()

	c.recordQueryAvailability(nil)
	if !c.Available() {
		t.Fatal("a successful query must mark Available() true")
	}

	// synthOpError (error_classification_test.go, same package) is a real *net.OpError — the
	// measured shape of every dial failure IsConnectionError's own tests pin.
	c.recordQueryAvailability(synthOpError(false))
	if c.Available() {
		t.Fatal("a connection-class error must mark Available() false")
	}

	// A logical exception (SETTING_CONSTRAINT_VIOLATION) says the server IS reachable — not a
	// connection-class error (IsConnectionError's own contract, pinned by
	// error_classification_test.go) — so it must not flip Available() either way.
	logicalExc := &clickhouse.Exception{Code: chCodeSettingConstraintViolation}
	c.recordQueryAvailability(logicalExc)
	if c.Available() {
		t.Fatal("a logical ClickHouse exception must not mark Available() true")
	}

	c.recordQueryAvailability(nil)
	if !c.Available() {
		t.Fatal("a later successful query must still mark Available() true")
	}
	c.recordQueryAvailability(logicalExc)
	if !c.Available() {
		t.Fatal("a logical ClickHouse exception must not mark Available() false either — it must leave the true state untouched")
	}
}
