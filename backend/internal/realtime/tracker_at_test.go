package realtime

import (
	"reflect"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// * TrackSessionAt is TrackSession with the event's own instant as the score. Same miniredis setup as
// * tracker_scan_test.go: the keys and scores are read back from the server, not from the code.

func newTrackerAtForTest(t *testing.T) (*Tracker, *miniredis.Miniredis) {
	t.Helper()
	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	tracker := NewTracker(rdb)
	t.Cleanup(func() { _ = tracker.Close(); _ = rdb.Close() })
	return tracker, m
}

func sessionsTracked(t *testing.T) float64 {
	t.Helper()
	var out dto.Metric
	if err := metrics.RealtimeSessionsTracked.Write(&out); err != nil {
		t.Fatalf("read pulse_realtime_sessions_tracked_total: %v", err)
	}
	return out.GetCounter().GetValue()
}

// * The member is scored at the instant it was given, in unix seconds, in the site's session set and the
// * page's set alike, and both keys keep the six-minute expiry TrackSession gave them.
//
// MUTATION CHECK: score with time.Now() (or with at.UnixMilli()) instead of at.Unix() in TrackSessionAt
// and this fails.
func TestTrackSessionAtScoresTheGivenInstant(t *testing.T) {
	tracker, m := newTrackerAtForTest(t)

	// * Ninety seconds ago plus 700 ms: a different second from now's, and a fraction that must be cut.
	at := time.Now().Add(-90 * time.Second).Truncate(time.Second).Add(700 * time.Millisecond)
	if err := tracker.TrackSessionAt("site1", "sess1", "/pricing", at); err != nil {
		t.Fatalf("TrackSessionAt: %v", err)
	}

	for _, key := range []string{"pulse:realtime:sessions:site1", "pulse:realtime:pages:site1:/pricing"} {
		score, err := m.ZScore(key, "sess1")
		if err != nil {
			t.Fatalf("%s: sess1 is not a member: %v", key, err)
		}
		if score != float64(at.Unix()) {
			t.Errorf("%s: score %.0f, want the instant given, %d (unix seconds)", key, score, at.Unix())
		}
		if now := float64(time.Now().Unix()); score > now-60 {
			t.Errorf("%s: score %.0f is within a minute of now (%.0f): it was scored at the call, not at the instant given", key, score, now)
		}
		if ttl := m.TTL(key); ttl != realtimeWindow+time.Minute {
			t.Errorf("%s: expiry %v, want %v", key, ttl, realtimeWindow+time.Minute)
		}
	}
}

// * With no path only the site's session set is written, as in TrackSession.
func TestTrackSessionAtWithoutAPathWritesOnlyTheSessionSet(t *testing.T) {
	tracker, m := newTrackerAtForTest(t)

	if err := tracker.TrackSessionAt("site1", "sess1", "", time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("TrackSessionAt: %v", err)
	}
	if got, want := m.Keys(), []string{"pulse:realtime:sessions:site1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("keys after a call without a path: %v, want %v", got, want)
	}
}

// * TrackSession is unchanged for its callers (ingest): the score is the moment of the call.
//
// MUTATION CHECK: have TrackSession pass any other instant to TrackSessionAt (time.Now().Add(-time.Hour),
// the zero time) and this fails.
func TestTrackSessionStillScoresNow(t *testing.T) {
	tracker, m := newTrackerAtForTest(t)

	before := time.Now().Unix()
	if err := tracker.TrackSession("site1", "sess1", "/home"); err != nil {
		t.Fatalf("TrackSession: %v", err)
	}
	after := time.Now().Unix()

	for _, key := range []string{"pulse:realtime:sessions:site1", "pulse:realtime:pages:site1:/home"} {
		score, err := m.ZScore(key, "sess1")
		if err != nil {
			t.Fatalf("%s: sess1 is not a member: %v", key, err)
		}
		if score < float64(before) || score > float64(after) {
			t.Errorf("%s: score %.0f, want the second of the call, between %d and %d", key, score, before, after)
		}
		if ttl := m.TTL(key); ttl != realtimeWindow+time.Minute {
			t.Errorf("%s: expiry %v, want %v", key, ttl, realtimeWindow+time.Minute)
		}
	}
}

// * The point of the instant: presence is the five-minute window ending now, so a pageview whose own
// * timestamp is outside it is not an active visitor, however recently it was recorded. A session scored
// * at the call is active for five minutes from the call.
func TestTrackSessionAtDecidesWhoIsActive(t *testing.T) {
	tracker, _ := newTrackerAtForTest(t)

	now := time.Now()
	if err := tracker.TrackSessionAt("site1", "recent", "/a", now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := tracker.TrackSessionAt("site1", "stale", "/a", now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}

	count, err := tracker.GetActiveVisitorsCount("site1")
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("active visitors = %d, want 1: only the session seen a minute ago is inside the window", count)
	}
	ids, err := tracker.GetActiveSessionIDs("site1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ids, []string{"recent"}) {
		t.Errorf("active session ids = %v, want [recent]", ids)
	}
	pages, err := tracker.GetActiveVisitorsByPage("site1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if want := []PageVisitors{{Path: "/a", Visitors: 1}}; !reflect.DeepEqual(pages, want) {
		t.Errorf("active visitors by page = %v, want %v", pages, want)
	}

	// * The same stale session recorded with TrackSession is scored now, so it is active.
	if err := tracker.TrackSession("site1", "stale", "/a"); err != nil {
		t.Fatal(err)
	}
	count, err = tracker.GetActiveVisitorsCount("site1")
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Errorf("active visitors = %d after TrackSession for the second session, want 2", count)
	}
}

// * Each call is one tracked session in the metric, whichever method made it.
func TestTrackSessionAndTrackSessionAtCountOnce(t *testing.T) {
	tracker, _ := newTrackerAtForTest(t)

	before := sessionsTracked(t)
	if err := tracker.TrackSession("site1", "a", "/"); err != nil {
		t.Fatal(err)
	}
	if got := sessionsTracked(t) - before; got != 1 {
		t.Errorf("TrackSession moved pulse_realtime_sessions_tracked_total by %v, want 1", got)
	}
	before = sessionsTracked(t)
	if err := tracker.TrackSessionAt("site1", "b", "/", time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := sessionsTracked(t) - before; got != 1 {
		t.Errorf("TrackSessionAt moved pulse_realtime_sessions_tracked_total by %v, want 1", got)
	}
}
