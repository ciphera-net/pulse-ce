package ingestch

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// ctxConn is a chdriver.Conn that records the context of every PrepareBatch and answers with
// ctxBatch. Every other method is the nil embedded interface: calling one fails the test loudly.
type ctxConn struct {
	chdriver.Conn
	mu      sync.Mutex
	ctxs    []context.Context
	sendErr error
}

func (c *ctxConn) PrepareBatch(ctx context.Context, _ string, _ ...chdriver.PrepareBatchOption) (chdriver.Batch, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ctxs = append(c.ctxs, ctx)
	return &ctxBatch{err: c.sendErr}, nil
}

type ctxBatch struct {
	chdriver.Batch
	err error
}

func (b *ctxBatch) Append(...any) error { return nil }
func (b *ctxBatch) Send() error         { return b.err }
func (b *ctxBatch) Close() error        { return nil }

func fakeWriter(conn *ctxConn) *Writer {
	return &Writer{
		conn:               conn,
		database:           "pulse",
		schemaApplied:      map[string]bool{TargetEvents: true, TargetEngagement: true},
		stateSchemaApplied: true,
		cut:                true,
		now:                time.Now,
	}
}

// TestSuccessfulAttemptLeavesItsBatchContextsLive: after a successful insert or state write, no
// context a batch was prepared with is cancelled, not even once the caller cancels its own attempt
// context the way the lane does. clickhouse-go's batch.Send closes the batch's TCP connection when that
// context ends, and by then the connection is back in the pool, so cancelling it after success could
// close a connection another statement is using (ClickHouse/clickhouse-go#2032; detachDeadline).
// A failed attempt's contexts ARE cancelled.
//
// Mutation: restore `defer cancel()` in insert or writeState (a context cancelled on every return)
// and the success cases fail.
func TestSuccessfulAttemptLeavesItsBatchContextsLive(t *testing.T) {
	events := NewBatch(rowsOf(newEvents("11111111-1111-1111-1111-111111111111", 2)), time.Now())
	engagement := NewEngagementBatch([]EngagementRow{{
		SiteID: "11111111-1111-1111-1111-111111111111", EventID: "22222222-2222-2222-2222-222222222222",
		EventTSMicros: time.Now().UnixMicro(),
	}}, time.Now())
	cases := []struct {
		name     string
		run      func(context.Context, *Writer) error
		prepares int
	}{
		{"events insert, markers first", func(ctx context.Context, w *Writer) error { return w.Insert(ctx, TargetEvents, events) }, 2},
		{"engagement insert under the cut, markers after", func(ctx context.Context, w *Writer) error {
			return w.Insert(ctx, TargetEngagement, engagement)
		}, 2},
		{"state write", func(ctx context.Context, w *Writer) error {
			return w.WriteState(ctx, State{Target: TargetEvents, Pod: "p", AckedThrough: time.Now(), Live: true, UpdatedAt: time.Now()})
		}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn := &ctxConn{}
			parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := tc.run(parent, fakeWriter(conn)); err != nil {
				t.Fatalf("attempt failed: %v", err)
			}
			cancel()
			if len(conn.ctxs) != tc.prepares {
				t.Fatalf("prepared %d batches, want %d", len(conn.ctxs), tc.prepares)
			}
			for i, ctx := range conn.ctxs {
				if ctx.Err() != nil {
					t.Fatalf("batch %d's context is cancelled after a successful attempt (%v): Send's watchdog may close a pooled connection", i, ctx.Err())
				}
			}
		})
		t.Run(tc.name+", failed", func(t *testing.T) {
			conn := &ctxConn{sendErr: errors.New("send failed")}
			if err := tc.run(context.Background(), fakeWriter(conn)); err == nil {
				t.Fatal("attempt succeeded, want the send error")
			}
			if len(conn.ctxs) == 0 {
				t.Fatal("no batch was prepared")
			}
			for i, ctx := range conn.ctxs {
				if ctx.Err() == nil {
					t.Fatalf("batch %d's context is still live after a failed attempt", i)
				}
			}
		})
	}
}

// TestDetachDeadlineFollowsTheParentUntilTheAttemptEnds: the detached context ends with its parent
// while the attempt runs, and stops following it once the attempt ends.
func TestDetachDeadlineFollowsTheParentUntilTheAttemptEnds(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	ctx, _ := detachDeadline(parent)
	if _, ok := ctx.Deadline(); ok {
		t.Fatal("the detached context carries a deadline")
	}
	cancel()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the detached context did not end with its parent during the attempt")
	}

	parent2, cancel2 := context.WithCancel(context.Background())
	ctx2, end := detachDeadline(parent2)
	end(false)
	cancel2()
	time.Sleep(20 * time.Millisecond)
	if ctx2.Err() != nil {
		t.Fatal("a successful attempt's context followed its parent after end(false)")
	}
}
