package eventbuffer

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-353 (pulse-backend#1093): a batch the database refused for a transient reason is held
// and retried instead of discarded. ~31 events were lost that way in the 07-10-2026 18:33 UTC
// switchover of postgres-main (`dial tcp …:5432: connect: connection refused` at BeginTx).

var errRefused = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}

func lost(reason string) float64 {
	return testutil.ToFloat64(metrics.EventsLost.WithLabelValues(reason))
}

func testEvents(siteID string, n int) []*database.Event {
	now := time.Now().UTC()
	out := make([]*database.Event, n)
	for i := range out {
		out[i] = &database.Event{ID: uuid.New().String(), SiteID: siteID, SessionID: uuid.New().String(),
			EventName: "pageview", Path: "/", DeviceType: "desktop", Timestamp: now, CreatedAt: now}
	}
	return out
}

// TestOutageHoldsAndRetriesEveryEvent: the database refuses the first four flush attempts (as a
// primary with no endpoint does), then accepts. Every enqueued event is stored, once, and none is
// counted lost.
//
// Mutation: make a flushRetry outcome drop its batch instead of holding it, and this fails.
func TestOutageHoldsAndRetriesEveryEvent(t *testing.T) {
	c := dbtesting.OpenDB(t)
	if _, err := c.DB().Exec(`SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create current-month partition: %v", err)
	}
	siteID := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c)).ID
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID) })

	eb := New(c, nil)
	eb.flushInterval = 20 * time.Millisecond
	eb.retryBase = 50 * time.Millisecond
	var calls atomic.Int64
	eb.beginTx = func(ctx context.Context) (*sql.Tx, error) {
		if calls.Add(1) <= 4 {
			return nil, errRefused
		}
		return c.GetDB().BeginTx(ctx, nil)
	}
	before := lost("rejected") + lost("retry_full") + lost("shutdown")

	eb.Start()
	const n = 2*defaultBatchSize + 50
	for _, e := range testEvents(siteID, n) {
		if !eb.Enqueue(e) {
			t.Fatal("enqueue refused")
		}
	}
	count := func() int {
		var got int
		if err := c.DB().QueryRow(`SELECT count(*) FROM events WHERE site_id = $1`, siteID).Scan(&got); err != nil {
			t.Fatalf("count: %v", err)
		}
		return got
	}
	deadline := time.Now().Add(15 * time.Second)
	for count() < n && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	eb.Stop()

	if got := count(); got != n {
		t.Fatalf("stored %d of %d events after the database came back", got, n)
	}
	var distinct int
	if err := c.DB().QueryRow(`SELECT count(DISTINCT id) FROM events WHERE site_id = $1`, siteID).Scan(&distinct); err != nil {
		t.Fatalf("distinct: %v", err)
	}
	if distinct != n {
		t.Fatalf("%d distinct ids for %d rows: a retry stored an event twice", distinct, n)
	}
	if calls.Load() < 5 {
		t.Fatalf("only %d flush attempts: the outage was never exercised", calls.Load())
	}
	if after := lost("rejected") + lost("retry_full") + lost("shutdown"); after != before {
		t.Fatalf("pulse_events_lost_total moved by %v during a recoverable outage", after-before)
	}
}

// TestRejectedBatchIsNotRetried: an error a retry would repeat (here a constraint violation) loses
// the batch once — counted — and is never attempted again, so a poison batch cannot loop forever.
//
// Mutation: classify every error as transient and this fails.
func TestRejectedBatchIsNotRetried(t *testing.T) {
	eb := New(nil, nil)
	eb.flushInterval = 10 * time.Millisecond
	eb.retryBase = 10 * time.Millisecond
	var calls atomic.Int64
	eb.beginTx = func(context.Context) (*sql.Tx, error) {
		calls.Add(1)
		return nil, &pq.Error{Code: "23505", Message: "duplicate key value violates unique constraint"}
	}
	before := lost("rejected")
	eb.Start()
	for _, e := range testEvents(uuid.New().String(), 10) {
		eb.Enqueue(e)
	}
	time.Sleep(200 * time.Millisecond)
	eb.Stop()
	if got := calls.Load(); got != 1 {
		t.Fatalf("a rejected batch was attempted %d times, want 1", got)
	}
	if d := lost("rejected") - before; d != 10 {
		t.Fatalf("lost{rejected} moved by %v, want 10", d)
	}
}

// TestRetryQueueBoundAndShutdownLoss: while the database stays down, held events stop at the
// bound (the batch beyond it is counted retry_full) and whatever is still held at Stop is counted
// shutdown — never silently gone.
func TestRetryQueueBoundAndShutdownLoss(t *testing.T) {
	eb := New(nil, nil)
	eb.flushInterval = time.Hour // only size-triggered flushes, and the shutdown drain
	eb.retryBase = time.Hour
	eb.maxRetry = 150
	eb.beginTx = func(context.Context) (*sql.Tx, error) { return nil, errRefused }
	full, down := lost("retry_full"), lost("shutdown")
	eb.Start()
	for _, e := range testEvents(uuid.New().String(), 2*defaultBatchSize+50) {
		eb.Enqueue(e)
	}
	eb.Stop()
	// Batch 1 (100) held; batch 2 (100) would exceed 150 → lost; the final 50 are held (150);
	// the shutdown drain cannot write them → lost at shutdown.
	if d := lost("retry_full") - full; d != 100 {
		t.Errorf("lost{retry_full} moved by %v, want 100", d)
	}
	if d := lost("shutdown") - down; d != 150 {
		t.Errorf("lost{shutdown} moved by %v, want 150", d)
	}
}

func TestIsTransient(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"connection refused", errRefused, true},
		{"wrapped connection refused", fmt.Errorf("begin: %w", errRefused), true},
		{"bad conn", driver.ErrBadConn, true},
		{"eof", io.ErrUnexpectedEOF, true},
		{"timeout", context.DeadlineExceeded, true},
		{"admin shutdown", &pq.Error{Code: "57P01"}, true},
		{"cannot connect now", &pq.Error{Code: "57P03"}, true},
		{"read-only standby", &pq.Error{Code: "25006"}, true},
		{"too many connections", &pq.Error{Code: "53300"}, true},
		{"unique violation", &pq.Error{Code: "23505"}, false},
		{"no partition", &pq.Error{Code: "23514"}, false},
		{"aborted transaction", &pq.Error{Code: "25P02"}, false},
		{"failed transaction commit", pq.ErrInFailedTransaction, false},
		{"unknown", errors.New("something else"), false},
		{"nil", nil, false},
	} {
		if got := isTransient(tc.err); got != tc.want {
			t.Errorf("%s: isTransient = %v, want %v", tc.name, got, tc.want)
		}
	}
}
