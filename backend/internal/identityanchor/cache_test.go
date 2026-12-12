package identityanchor_test

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/identityanchor"
)

func newCache(t *testing.T) (*identityanchor.Cache, *miniredis.Miniredis) {
	t.Helper()
	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return identityanchor.New(rdb), m
}

func str(s string) *string { return &s }

func pageview(id string) *database.Event {
	return &database.Event{
		ID: id, SiteID: "site-1", SessionID: "sess-1", VisitorID: str("vis-1"),
		EventName: "pageview", Browser: str("Chrome"), OS: str("macOS"),
		Timestamp: time.Now().UTC().Truncate(time.Second),
	}
}

// The point of the whole package: an anchor is readable the instant the event is
// accepted, WITHOUT waiting for the asynchronous write to reach Postgres. Measured on
// staging before this existed — the same anchor, named from the same address,
// inherited at +3s and forked at +0s.
func TestAnAnchorIsReadableImmediatelyAfterItIsPut(t *testing.T) {
	c, _ := newCache(t)
	ctx := context.Background()
	e := pageview("evt-1")

	c.Put(ctx, e)

	got := c.Get(ctx, "evt-1")
	if got == nil {
		t.Fatal("got nil — the anchor must be readable with no delay; that is the entire fix")
	}
	if got.SiteID != e.SiteID || got.SessionID != e.SessionID || *got.VisitorID != *e.VisitorID {
		t.Errorf("identity not carried: %+v", got)
	}
	if got.EventName != "pageview" {
		t.Errorf("EventName = %q, want pageview — the guards downstream key on it", got.EventName)
	}
	if got.Browser == nil || *got.Browser != "Chrome" || got.OS == nil || *got.OS != "macOS" {
		t.Errorf("device profile not carried, so the profile guard would refuse: %+v", got)
	}
	if !got.Timestamp.Equal(e.Timestamp) {
		t.Errorf("Timestamp = %v, want %v — the day/window guards key on it", got.Timestamp, e.Timestamp)
	}
}

// 🔴 The handler returns an event id on paths that store NOTHING (the retired-event
// branch, the 100ms same-name dedup drop) and on the quarantine branch, which writes
// to a table the anchor deliberately does not read. Caching any of those would let a
// tab inherit from an event that does not exist — or resurrect an identity Cerberus
// removed. Put is called only at the persist points; this pins the other half, that
// Put itself refuses anything that is not a stored pageview.
//
// MUTATION CHECK: drop the EventName check in Put and the custom-event case goes red.
func TestPutRefusesAnythingThatIsNotAPageview(t *testing.T) {
	c, m := newCache(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		event *database.Event
	}{
		{"a custom event", &database.Event{ID: "evt-2", SiteID: "s", SessionID: "x", EventName: "outbound_link"}},
		{"a 404 event", &database.Event{ID: "evt-3", SiteID: "s", SessionID: "x", EventName: "404"}},
		{"an event with no id", &database.Event{ID: "", SiteID: "s", SessionID: "x", EventName: "pageview"}},
		{"nil", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c.Put(ctx, tc.event)
			if tc.event != nil && tc.event.ID != "" && c.Get(ctx, tc.event.ID) != nil {
				t.Errorf("%s was cached; only a stored pageview may be an anchor", tc.name)
			}
		})
	}
	if keys := m.Keys(); len(keys) != 0 {
		t.Errorf("redis holds %v, want nothing", keys)
	}
}

// The entry is short-lived ON PURPOSE: it exists to cover the buffer's 1-second
// flush, not to become a second source of truth. Past the TTL the database answers,
// and there the conviction filter applies in full.
func TestAnEntryExpiresSoTheDatabaseResumesOwnership(t *testing.T) {
	c, m := newCache(t)
	ctx := context.Background()
	c.Put(ctx, pageview("evt-4"))

	if c.Get(ctx, "evt-4") == nil {
		t.Fatal("fixture: the anchor must be present before expiry")
	}
	// * Well inside the TTL: still ours to answer.
	m.FastForward(identityanchor.TTL - time.Second)
	if c.Get(ctx, "evt-4") == nil {
		t.Error("expired early — the window must cover the asynchronous write")
	}
	// * Past it: a miss, which costs exactly one database read.
	m.FastForward(2 * time.Second)
	if got := c.Get(ctx, "evt-4"); got != nil {
		t.Errorf("got %+v after the TTL, want nil — the database owns anything older", got)
	}
}

// Redis is an optimisation on the ingest hot path, never a dependency. Every failure
// shape must be a miss, because a miss is just the pre-19-09 behaviour — whereas an
// error or a panic here would cost a customer an event.
func TestEveryFailureShapeIsAMissAndNeverAnError(t *testing.T) {
	ctx := context.Background()

	t.Run("a nil cache", func(t *testing.T) {
		var c *identityanchor.Cache
		c.Put(ctx, pageview("evt-5")) // must not panic
		if c.Get(ctx, "evt-5") != nil {
			t.Error("a nil cache must miss")
		}
	})

	t.Run("redis not configured", func(t *testing.T) {
		c := identityanchor.New(nil)
		c.Put(ctx, pageview("evt-6"))
		if c.Get(ctx, "evt-6") != nil {
			t.Error("a cache with no client must miss")
		}
	})

	t.Run("redis unreachable", func(t *testing.T) {
		c, m := newCache(t)
		c.Put(ctx, pageview("evt-7"))
		m.Close() // server gone mid-flight
		if c.Get(ctx, "evt-7") != nil {
			t.Error("an unreachable redis must miss, not error")
		}
		c.Put(ctx, pageview("evt-8")) // must not panic either
	})

	t.Run("a corrupt entry", func(t *testing.T) {
		c, m := newCache(t)
		if err := m.Set("pulse:anchor:evt-9", "{not json"); err != nil {
			t.Fatal(err)
		}
		if c.Get(ctx, "evt-9") != nil {
			t.Error("unparseable bytes must miss")
		}
	})

	t.Run("an unknown id", func(t *testing.T) {
		c, _ := newCache(t)
		if c.Get(ctx, "never-seen") != nil {
			t.Error("an unknown id must miss")
		}
	})
}

// A site that opted out of visitor identity stores no visitor_id, and the cache must
// not invent one — the inherit path checks for nil to decide whether a visitor may be
// carried at all.
func TestANilVisitorSurvivesTheRoundTrip(t *testing.T) {
	c, _ := newCache(t)
	ctx := context.Background()
	e := pageview("evt-10")
	e.VisitorID = nil

	c.Put(ctx, e)

	got := c.Get(ctx, "evt-10")
	if got == nil {
		t.Fatal("got nil")
	}
	if got.VisitorID != nil {
		t.Errorf("VisitorID = %v, want nil — a session-only site must not gain a visitor", *got.VisitorID)
	}
}
