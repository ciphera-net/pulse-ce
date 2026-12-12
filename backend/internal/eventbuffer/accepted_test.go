package eventbuffer

import (
	"sync"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

type countingSink struct {
	mu  sync.Mutex
	ids []string
}

func (s *countingSink) Accepted(e *database.Event) {
	s.mu.Lock()
	s.ids = append(s.ids, e.ID)
	s.mu.Unlock()
}

// TestEnqueueCountsExactlyWhatItAccepts (Phase 4 step 3): the accepted counter sees every event
// Enqueue accepts and none it refuses (a full queue answers 503, so that event was never accepted).
// No database: the buffer is not started, so the queue fills.
//
// Mutation: count before the queue send (so a refused event is counted too) and this fails.
func TestEnqueueCountsExactlyWhatItAccepts(t *testing.T) {
	eb := New(nil, nil)
	eb.eventsChan = make(chan *database.Event, 2)
	sink := &countingSink{}
	eb.SetAccepted(sink)
	for _, id := range []string{"a", "b", "c"} {
		eb.Enqueue(&database.Event{ID: id})
	}
	if len(sink.ids) != 2 || sink.ids[0] != "a" || sink.ids[1] != "b" {
		t.Fatalf("counted %v; want exactly the two accepted events [a b]", sink.ids)
	}
}
