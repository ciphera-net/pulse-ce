package performance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A background check (the look before an install reminder) asks once, never waits out a busy runner, and marks itself
// background; a person's check sends the body it always sent and still waits out a busy runner.
//
// MUST FAIL ON: a background check retrying a busy runner (it would hold a slot a person or a Performance check
// wants), the mark missing (the runner would put it ahead of waiting jobs and log its address), or the mark sent with a
// person's check.
func TestVerifyInBackground(t *testing.T) {
	var calls atomic.Int32
	var busy atomic.Bool
	var mu sync.Mutex
	var bodies []map[string]any
	taken := func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		out := bodies
		bodies = nil
		return out
	}
	busy.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var b map[string]any
		_ = json.Unmarshal(raw, &b)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		if busy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"runner busy"}`))
			return
		}
		_, _ = w.Write([]byte(`{"evidence":{"page":{"status":200}}}`))
	}))
	t.Cleanup(srv.Close)
	r := NewRunner(srv.URL, "token")
	r.busyBackoff = 10 * time.Millisecond

	if _, err := r.VerifyInBackground(context.Background(), "https://example.com/"); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("busy runner: %v, want ErrRunnerBusy", err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("busy runner asked %d times, want once", n)
	}
	busy.Store(false)
	ev, err := r.VerifyInBackground(context.Background(), "https://example.com/")
	if err != nil || string(ev) != `{"page":{"status":200}}` {
		t.Fatalf("evidence %s, %v", ev, err)
	}
	for i, b := range taken() {
		if b["url"] != "https://example.com/" || b["background"] != true || len(b) != 2 {
			t.Errorf("background request %d: %v, want the url and background:true", i, b)
		}
	}

	// * A person's check: no mark, and it waits a busy runner out.
	busy.Store(true)
	calls.Store(0)
	go func() {
		time.Sleep(50 * time.Millisecond)
		busy.Store(false)
	}()
	if _, err := r.Verify(context.Background(), "https://example.com/"); err != nil {
		t.Fatalf("a person's check: %v", err)
	}
	if calls.Load() < 2 {
		t.Errorf("a person's check asked %d times: it no longer waits a busy runner out", calls.Load())
	}
	for i, b := range taken() {
		if _, marked := b["background"]; marked || len(b) != 1 {
			t.Errorf("a person's request %d: %v, want the url alone", i, b)
		}
	}
	var nilRunner *Runner
	if _, err := nilRunner.VerifyInBackground(context.Background(), "https://example.com/"); err == nil {
		t.Error("a runner that is not configured checked something")
	}
}
