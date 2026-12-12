//go:build !community

package jobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/dittofeed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// pathStore is the outbox and the routed messages, in memory.
type pathStore struct {
	deliverStore
	rows        []database.DittofeedOutboxRow
	claims      int
	deleted     []int64
	deferred    []int64
	deadLetters []int64
	enqueued    []database.DittofeedTrack
	undelivered []database.DittofeedMessage
	listedTo    time.Time
	purgedTo    time.Time
}

func (s *pathStore) ClaimDittofeedOutbox(_ context.Context, limit int) ([]database.DittofeedOutboxRow, error) {
	s.claims++
	n := min(limit, len(s.rows))
	out := s.rows[:n]
	s.rows = s.rows[n:]
	return out, nil
}
func (s *pathStore) DeleteDittofeedOutboxRows(_ context.Context, ids []int64) error {
	s.deleted = append(s.deleted, ids...)
	return nil
}
func (s *pathStore) DeferDittofeedOutboxRows(_ context.Context, ids []int64, _ string) error {
	s.deferred = append(s.deferred, ids...)
	return nil
}
func (s *pathStore) DeadLetterDittofeedOutboxRows(_ context.Context, ids []int64, _ string) error {
	s.deadLetters = append(s.deadLetters, ids...)
	return nil
}
func (s *pathStore) DittofeedOutboxStats(context.Context) (int, float64, int, error) {
	return 0, 0, 0, nil
}
func (s *pathStore) EnqueueDittofeedTrack(_ context.Context, t database.DittofeedTrack) (bool, error) {
	s.enqueued = append(s.enqueued, t)
	return true, nil
}

// ListUndeliveredDittofeedMessages filters as the query does (created before the cutoff), so a caller that asks with
// the wrong cutoff is caught by what it gets back.
func (s *pathStore) ListUndeliveredDittofeedMessages(_ context.Context, cutoff time.Time, limit int) ([]database.DittofeedMessage, error) {
	s.listedTo = cutoff
	var out []database.DittofeedMessage
	for _, m := range s.undelivered {
		if m.CreatedAt.Before(cutoff) && len(out) < limit {
			out = append(out, m)
		}
	}
	return out, nil
}
func (s *pathStore) DittofeedMessagesStats(context.Context) (int, float64, error) { return 0, 0, nil }
func (s *pathStore) PurgeDittofeedMessages(_ context.Context, cutoff time.Time) (int64, error) {
	s.purgedTo = cutoff
	return 0, nil
}

// tracker is Dittofeed's batch API: refuse names a message id it answers 400 for; err fails every call.
type tracker struct {
	calls  [][]dittofeed.Track
	refuse map[string]bool
	err    error
}

func (tr *tracker) Track(_ context.Context, msgs []dittofeed.Track) error {
	tr.calls = append(tr.calls, msgs)
	if tr.err != nil {
		return tr.err
	}
	for _, m := range msgs {
		if tr.refuse[m.MessageID] {
			return &dittofeed.StatusError{Method: "POST", Path: "/api/public/apps/batch", Status: http.StatusBadRequest}
		}
	}
	return nil
}

func outboxRows(n int) []database.DittofeedOutboxRow {
	out := make([]database.DittofeedOutboxRow, n)
	for i := range out {
		out[i] = database.DittofeedOutboxRow{ID: int64(i + 1), DittofeedTrack: database.DittofeedTrack{
			MessageID: fmt.Sprintf("m%d", i+1), UserID: "org-1", Event: "site_import_completed", OccurredAt: deliverNow,
		}}
	}
	return out
}

func pathJob(s *pathStore, tr *tracker) *DittofeedPathJob {
	return &DittofeedPathJob{store: s, sender: tr, flags: featurestest.New(), now: func() time.Time { return deliverNow }}
}

func TestDittofeedOutboxDrains(t *testing.T) {
	s := &pathStore{rows: outboxRows(3)}
	tr := &tracker{}
	pathJob(s, tr).drain(context.Background())
	if len(tr.calls) != 1 || len(tr.calls[0]) != 3 || len(s.deleted) != 3 {
		t.Fatalf("calls %d, deleted %v: want one batch of 3, all deleted", len(tr.calls), s.deleted)
	}
	got := tr.calls[0][0]
	if got.UserID != "org-1" || got.MessageID != "m1" || got.Event != "site_import_completed" || !got.Timestamp.Equal(deliverNow) {
		t.Errorf("track = %+v: the row's user, message id, event and instant", got)
	}
	// * A full batch claims again at once: a backlog goes out in one tick, not a batch a second.
	full := &pathStore{rows: outboxRows(dittofeed.MaxBatch + 5)}
	pathJob(full, &tracker{}).drain(context.Background())
	if full.claims != 2 || len(full.deleted) != dittofeed.MaxBatch+5 {
		t.Errorf("a backlog of %d: %d claims, %d deleted", dittofeed.MaxBatch+5, full.claims, len(full.deleted))
	}
}

// The probe's events go out hidden (Dittofeed keeps hidden runs out of its Deliveries); a routed message's do not.
func TestDittofeedProbeEventsAreHidden(t *testing.T) {
	rows := outboxRows(2)
	rows[0].Event, rows[0].UserID, rows[0].MessageID = database.LatencyProbeEvent, ProbeUserID, probeMessageID(deliverNow)
	tr := &tracker{}
	pathJob(&pathStore{rows: rows}, tr).drain(context.Background())
	if len(tr.calls) != 1 || len(tr.calls[0]) != 2 {
		t.Fatalf("calls = %v", tr.calls)
	}
	if c := tr.calls[0][0].Context; c["hidden"] != true {
		t.Errorf("probe context = %v, want hidden", c)
	}
	if c := tr.calls[0][1].Context; c != nil {
		t.Errorf("routed context = %v, want none", c)
	}
}

// 🔴 A 4xx on a batch is retried row by row, so one bad row is dead-lettered alone and the rest go out; a failure
// that can pass (an unreachable Dittofeed, a 5xx, a 429) defers every row of the batch.
func TestDittofeedOutboxIsolatesARefusedRowAndDefersTheRest(t *testing.T) {
	s := &pathStore{rows: outboxRows(3)}
	tr := &tracker{refuse: map[string]bool{"m2": true}}
	pathJob(s, tr).drain(context.Background())
	if fmt.Sprint(s.deadLetters) != "[2]" || fmt.Sprint(s.deleted) != "[1 3]" || len(s.deferred) != 0 {
		t.Errorf("dead letters %v, deleted %v, deferred %v: want [2], [1 3], none", s.deadLetters, s.deleted, s.deferred)
	}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"unreachable", errors.New("dial tcp: connection refused")},
		{"a 5xx", &dittofeed.StatusError{Status: http.StatusBadGateway}},
		{"a 429", &dittofeed.StatusError{Status: http.StatusTooManyRequests}},
		{"a 408", &dittofeed.StatusError{Status: http.StatusRequestTimeout}},
	} {
		s := &pathStore{rows: outboxRows(2)}
		pathJob(s, &tracker{err: tc.err}).drain(context.Background())
		if len(s.deferred) != 2 || len(s.deleted)+len(s.deadLetters) != 0 {
			t.Errorf("%s: deferred %v, deleted %v, dead letters %v: want both deferred", tc.name, s.deferred, s.deleted, s.deadLetters)
		}
	}
}

func TestDittofeedProbeIsWrittenToTheOutbox(t *testing.T) {
	s := &pathStore{}
	pathJob(s, &tracker{}).probe(context.Background())
	if len(s.enqueued) != 1 {
		t.Fatalf("enqueued %v", s.enqueued)
	}
	p := s.enqueued[0]
	sent, ok := parseProbeMessageID(p.MessageID)
	if p.UserID != ProbeUserID || p.Event != string(MessageTypeProbe) || !ok || !sent.Equal(deliverNow) || !p.OccurredAt.Equal(deliverNow) {
		t.Errorf("probe = %+v: the probe user, its event, and the send instant in the id", p)
	}
}

// 🔴 The safety net produces a routed message Dittofeed did not hand back in time, recorded as a fallback, asks its
// kill switches first, and purges messages delivered 30 days ago.
func TestDittofeedSafetyNet(t *testing.T) {
	newStuck := func() database.DittofeedMessage {
		return database.DittofeedMessage{MessageID: "key-1", TypeKey: string(notifications.SiteImportCompleted), OrgID: "org-1",
			Request: []byte(`{}`), CreatedAt: deliverNow.Add(-20 * time.Minute)}
	}
	stuck := newStuck()
	// * Routed 5 minutes ago: still inside its journey's time, so left alone.
	fresh := database.DittofeedMessage{MessageID: "key-2", TypeKey: string(notifications.SiteImportCompleted), OrgID: "org-1",
		Request: []byte(`{}`), CreatedAt: deliverNow.Add(-5 * time.Minute)}
	s := &pathStore{deliverStore: deliverStore{routed: map[string]*database.DittofeedMessage{"key-1": &stuck, "key-2": &fresh}},
		undelivered: []database.DittofeedMessage{stuck, fresh}}
	pathJob(s, &tracker{}).safetyNet(context.Background())
	if fmt.Sprint(s.routedOut) != "[key-1]" || s.routed["key-1"].Outcome != database.DittofeedMessageFallback {
		t.Errorf("produced %v, outcome %q: want key-1 alone produced as a fallback", s.routedOut, s.routed["key-1"].Outcome)
	}
	if !s.listedTo.Equal(deliverNow.Add(-15*time.Minute)) || s.routed["key-2"].DeliveredAt != nil {
		t.Errorf("listed messages routed before %v (want 15 minutes back); the 5-minute-old one delivered at %v",
			s.listedTo, s.routed["key-2"].DeliveredAt)
	}
	if !s.purgedTo.Equal(deliverNow.Add(-30 * 24 * time.Hour)) {
		t.Errorf("purged to %v, want 30 days back", s.purgedTo)
	}
	// * Its switch engaged: recorded as skipped, not produced.
	stopped := newStuck()
	s = &pathStore{deliverStore: deliverStore{routed: map[string]*database.DittofeedMessage{"key-1": &stopped}},
		undelivered: []database.DittofeedMessage{stopped}}
	j := pathJob(s, &tracker{})
	flags := featurestest.New()
	flags.Set(features.DataImportNotifyDisabled, true)
	j.flags = flags
	j.safetyNet(context.Background())
	if len(s.routedOut) != 0 || s.routed["key-1"].Outcome != database.DittofeedMessageSkipped {
		t.Errorf("with its switch engaged: produced %v, outcome %q", s.routedOut, s.routed["key-1"].Outcome)
	}
}

// 🔴 One probe per interval across replicas (06-11-2026: each replica sent its own). Two jobs share Redis as two pods do;
// the first tick sends and takes the lease, the other replica's tick 27 s later skips, and the first replica's own next
// tick, an interval later, sends again.
func TestDittofeedProbeOncePerIntervalAcrossReplicas(t *testing.T) {
	mr := miniredis.RunT(t)
	lockFor := func() *distributed.Lock {
		c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = c.Close() })
		l, err := distributed.NewLock(distributed.LockConfig{Client: c, KeyPrefix: "test:dittofeed-path"})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	a, b := &pathStore{}, &pathStore{}
	ja, jb := pathJob(a, &tracker{}), pathJob(b, &tracker{})
	ja.lock, jb.lock = lockFor(), lockFor()
	ctx := context.Background()
	ja.probeTick(ctx)
	mr.FastForward(27 * time.Second)
	jb.probeTick(ctx)
	mr.FastForward(dittofeedProbeInterval - 27*time.Second)
	ja.probeTick(ctx)
	if len(a.enqueued) != 2 || len(b.enqueued) != 0 {
		t.Errorf("probes: replica a %d, replica b %d; want 2 and 0", len(a.enqueued), len(b.enqueued))
	}
}
