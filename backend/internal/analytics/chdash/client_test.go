package chdash

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// closedLocalAddr returns a 127.0.0.1 address nothing listens on: a port the kernel just handed
// out and that this test released again, so a dial to it is refused at once.
func closedLocalAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return addr
}

// TestOpenUnreachableFailsOpen pins the boot contract cmd/server relies on: opening the engine's
// client against a ClickHouse that is not there is NOT an error (Open does no I/O), Ping reports
// the outage, and a dashboard request returns an ordinary error promptly — the error internal/api
// maps to a Postgres fallback (reason ch_error, not stale_watermark and not timeout) — instead of
// the process exiting at boot. Needs no ClickHouse, so it runs in every CI pass.
func TestOpenUnreachableFailsOpen(t *testing.T) {
	c := Open(Config{
		Addr: []string{closedLocalAddr(t)}, Database: "default",
		MaxOpenConns: 2, MaxIdleConns: 2, ConnMaxLifetime: time.Minute, DialTimeout: 2 * time.Second,
		MaxQueryMemoryBytes: 1 << 30,
	})
	if c == nil {
		t.Fatal("Open returned nil")
	}
	t.Cleanup(func() { _ = c.Close() })

	if err := c.Ping(context.Background()); err == nil {
		t.Fatal("Ping against a closed port: want an error, got nil")
	}

	t0 := time.Now()
	dash, err := c.GetDashboardCH(context.Background(), database.TodaySinglePassInput{}, time.Now(), time.Second)
	elapsed := time.Since(t0)
	if err == nil {
		t.Fatalf("GetDashboardCH against an unreachable server: want an error, got a dashboard %+v", dash)
	}
	if errors.Is(err, ErrWatermarkStale) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("GetDashboardCH error must be a connection error (fallback reason ch_error), got %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("GetDashboardCH took %v to report an unreachable server; a refused dial must not hold the request", elapsed)
	}
}

// TestOpenReconnectsWhenClickHouseComesUp proves the other half of failing open: a client opened
// while ClickHouse was unreachable starts working once the server answers, with no new Open and
// no restart. A local TCP forwarder stands in for the server coming up: first nothing listens on
// the address, then the forwarder starts on that same address and relays to TEST_CLICKHOUSE_ADDR.
func TestOpenReconnectsWhenClickHouseComesUp(t *testing.T) {
	upstream := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if upstream == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping ClickHouse reconnect test")
	}
	addr := closedLocalAddr(t)
	c := Open(Config{
		Addr: []string{addr}, Database: "default",
		Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD"),
		MaxOpenConns: 2, MaxIdleConns: 2, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second,
	})
	t.Cleanup(func() { _ = c.Close() })

	if err := c.Ping(context.Background()); err == nil {
		t.Fatal("Ping before the server is up: want an error, got nil")
	}

	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen on %s for the forwarder: %v", addr, err)
	}
	var wg sync.WaitGroup
	// Close the pool before the forwarder (sql.DB.Close is idempotent): the relays end on EOF from
	// the client side, so wg.Wait cannot block on a connection the pool still holds open.
	t.Cleanup(func() { _ = c.Close(); _ = l.Close(); wg.Wait() })
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			down, err := l.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", upstream)
			if err != nil {
				_ = down.Close()
				continue
			}
			wg.Add(2)
			go func() { defer wg.Done(); _, _ = io.Copy(up, down); _ = up.Close() }()
			go func() { defer wg.Done(); _, _ = io.Copy(down, up); _ = down.Close() }()
		}
	}()

	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("Ping after the server came up: %v (the client must reconnect lazily)", err)
	}
	var one uint8
	if err := c.db.QueryRowContext(context.Background(), "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("SELECT 1 through the reconnected client: got %d, err %v", one, err)
	}
}
