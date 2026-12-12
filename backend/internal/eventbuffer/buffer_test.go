package eventbuffer

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

func TestDropTestEvents(t *testing.T) {
	eb := &EventBuffer{}

	// No test events → same slice returned, nothing dropped.
	real := []*database.Event{{ID: "a"}, {ID: "b"}}
	if got := eb.dropTestEvents(real); len(got) != 2 {
		t.Fatalf("expected 2 real events kept, got %d", len(got))
	}

	// Mixed batch → only real events survive, in order.
	mixed := []*database.Event{
		{ID: "1"},
		{ID: "2", IsTest: true},
		{ID: "3"},
		{ID: "4", IsTest: true},
	}
	got := eb.dropTestEvents(mixed)
	if len(got) != 2 || got[0].ID != "1" || got[1].ID != "3" {
		t.Fatalf("expected [1 3] kept, got %+v", got)
	}

	// All test → empty result (flushBatch then returns before INSERT).
	allTest := []*database.Event{{ID: "x", IsTest: true}, {ID: "y", IsTest: true}}
	if got := eb.dropTestEvents(allTest); len(got) != 0 {
		t.Fatalf("expected all test events dropped, got %d", len(got))
	}
}

func TestDefaults(t *testing.T) {
	if defaultBatchSize != 100 {
		t.Errorf("defaultBatchSize: got %d, want 100", defaultBatchSize)
	}
	if defaultFlushInterval != 1*time.Second {
		t.Errorf("defaultFlushInterval: got %v, want 1s", defaultFlushInterval)
	}
	if defaultChannelBuffer != 5000 {
		t.Errorf("defaultChannelBuffer: got %d, want 5000", defaultChannelBuffer)
	}
}

func TestNew_InitializesCorrectly(t *testing.T) {
	eb := New(nil, nil)
	if eb == nil {
		t.Fatal("New() returned nil")
	}
	if eb.batchSize != defaultBatchSize {
		t.Errorf("batchSize: got %d, want %d", eb.batchSize, defaultBatchSize)
	}
	if eb.flushInterval != defaultFlushInterval {
		t.Errorf("flushInterval: got %v, want %v", eb.flushInterval, defaultFlushInterval)
	}
	if cap(eb.eventsChan) != defaultChannelBuffer {
		t.Errorf("channel capacity: got %d, want %d", cap(eb.eventsChan), defaultChannelBuffer)
	}
}

func TestStats_EmptyBuffer(t *testing.T) {
	eb := New(nil, nil)
	queued, capacity, dropped := eb.Stats()
	if queued != 0 {
		t.Errorf("queued: got %d, want 0", queued)
	}
	if capacity != defaultChannelBuffer {
		t.Errorf("capacity: got %d, want %d", capacity, defaultChannelBuffer)
	}
	if dropped != 0 {
		t.Errorf("dropped: got %d, want 0", dropped)
	}
}

func TestEnqueue_ReturnsTrueWhenSpaceAvailable(t *testing.T) {
	eb := New(nil, nil)
	// * Don't start the worker so events stay in channel
	ok := eb.Enqueue(nil)
	if !ok {
		t.Error("Enqueue() returned false for empty buffer")
	}
}

func TestEnqueue_ReturnsFalseWhenFull(t *testing.T) {
	eb := New(nil, nil)
	// * Fill the channel to capacity
	for i := 0; i < defaultChannelBuffer; i++ {
		eb.Enqueue(nil)
	}

	// * Next enqueue should fail (backpressure)
	ok := eb.Enqueue(nil)
	if ok {
		t.Error("Enqueue() returned true for full buffer, expected backpressure")
	}
}

func TestStats_AfterEnqueue(t *testing.T) {
	eb := New(nil, nil)
	eb.Enqueue(nil)
	eb.Enqueue(nil)
	eb.Enqueue(nil)

	queued, capacity, dropped := eb.Stats()
	if queued != 3 {
		t.Errorf("queued: got %d, want 3", queued)
	}
	if capacity != defaultChannelBuffer {
		t.Errorf("capacity: got %d, want %d", capacity, defaultChannelBuffer)
	}
	if dropped != 0 {
		t.Errorf("dropped: got %d, want 0", dropped)
	}
}

func TestEnqueue_TrackDrops(t *testing.T) {
	eb := New(nil, nil)
	// Fill the channel to capacity
	for i := 0; i < defaultChannelBuffer; i++ {
		eb.Enqueue(nil)
	}

	// These should be dropped
	eb.Enqueue(nil)
	eb.Enqueue(nil)
	eb.Enqueue(nil)

	_, _, dropped := eb.Stats()
	if dropped != 3 {
		t.Errorf("dropped: got %d, want 3", dropped)
	}
}
