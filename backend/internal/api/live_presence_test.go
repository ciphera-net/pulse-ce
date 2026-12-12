package api

import (
	"context"
	"errors"
	"testing"

	"github.com/ciphera/pulse-backend/internal/realtime"
)

// 14-11-2026 (an internal note): every live surface
// reads ClickHouse first, with the realtime view's visibility, and the Redis presence list only when
// ClickHouse fails. Pure: both stores are fakes; chdash's own SQL is pinned by
// TestCHRealtimeVisitorsEquivalence and TestCHRealtimePagesEquivalence.

// fakePresenceList stands in for the Redis presence list (*realtime.Tracker).
type fakePresenceList struct {
	count     int
	pages     []realtime.PageVisitors
	err       error
	gotLimit  int
	countHits int
	pagesHits int
}

func (f *fakePresenceList) GetActiveVisitorsCount(string) (int, error) {
	f.countHits++
	return f.count, f.err
}

func (f *fakePresenceList) GetActiveVisitorsByPage(_ string, limit int) ([]realtime.PageVisitors, error) {
	f.pagesHits++
	f.gotLimit = limit
	return f.pages, f.err
}

func TestLivePresenceAnswersFromClickHouseFirst(t *testing.T) {
	// The Redis list still holds a session Cerberus convicted after counting it (2); ClickHouse
	// already hides it (1). The answer is ClickHouse's, and Redis is not asked at all.
	redis := &fakePresenceList{count: 2, pages: []realtime.PageVisitors{{Path: "/", Visitors: 2}}}
	var gotSite string
	var gotLimit int
	p := &LivePresence{
		count: func(_ context.Context, siteID string) (int, error) { gotSite = siteID; return 1, nil },
		pages: func(_ context.Context, siteID string, limit int) ([]realtime.PageVisitors, error) {
			gotLimit = limit
			return []realtime.PageVisitors{{Path: "/", Visitors: 1}}, nil
		},
		fallback: redis,
	}

	n, err := p.GetActiveVisitorsCount(context.Background(), "site-1")
	if err != nil || n != 1 {
		t.Fatalf("count = (%d, %v), want (1, nil) from ClickHouse", n, err)
	}
	if gotSite != "site-1" {
		t.Errorf("ClickHouse asked for site %q, want site-1", gotSite)
	}
	pages, err := p.GetActiveVisitorsByPage(context.Background(), "site-1", 20)
	if err != nil || len(pages) != 1 || pages[0].Visitors != 1 {
		t.Fatalf("pages = (%v, %v), want ClickHouse's one page with 1 visitor", pages, err)
	}
	if gotLimit != 20 {
		t.Errorf("ClickHouse got limit %d, want 20", gotLimit)
	}
	if redis.countHits != 0 || redis.pagesHits != 0 {
		t.Errorf("the Redis list was asked (%d count, %d pages) while ClickHouse answered", redis.countHits, redis.pagesHits)
	}
}

func TestLivePresenceFallsBackToRedisWhenClickHouseFails(t *testing.T) {
	down := errors.New("clickhouse unavailable")
	redis := &fakePresenceList{count: 3, pages: []realtime.PageVisitors{{Path: "/a", Visitors: 3}}}
	p := &LivePresence{
		count:    func(context.Context, string) (int, error) { return 0, down },
		pages:    func(context.Context, string, int) ([]realtime.PageVisitors, error) { return nil, down },
		fallback: redis,
	}

	n, err := p.GetActiveVisitorsCount(context.Background(), "site-1")
	if err != nil || n != 3 {
		t.Fatalf("count = (%d, %v), want the Redis list's (3, nil) while ClickHouse is down", n, err)
	}
	pages, err := p.GetActiveVisitorsByPage(context.Background(), "site-1", 5)
	if err != nil || len(pages) != 1 || pages[0].Path != "/a" {
		t.Fatalf("pages = (%v, %v), want the Redis list's", pages, err)
	}
	if redis.gotLimit != 5 {
		t.Errorf("the Redis list got limit %d, want 5", redis.gotLimit)
	}
}

func TestLivePresenceWithoutRedisReturnsClickHousesError(t *testing.T) {
	// No Redis: nothing to fall back to, so the caller sees the failure (never an invented zero).
	down := errors.New("clickhouse unavailable")
	p := &LivePresence{
		count: func(context.Context, string) (int, error) { return 0, down },
		pages: func(context.Context, string, int) ([]realtime.PageVisitors, error) { return nil, down },
	}
	if _, err := p.GetActiveVisitorsCount(context.Background(), "site-1"); !errors.Is(err, down) {
		t.Errorf("count err = %v, want ClickHouse's error", err)
	}
	if _, err := p.GetActiveVisitorsByPage(context.Background(), "site-1", 20); !errors.Is(err, down) {
		t.Errorf("pages err = %v, want ClickHouse's error", err)
	}
}

func TestLivePresenceSurfacesTheRedisErrorWhenBothFail(t *testing.T) {
	p := &LivePresence{
		count: func(context.Context, string) (int, error) { return 0, errors.New("clickhouse unavailable") },
		pages: func(context.Context, string, int) ([]realtime.PageVisitors, error) {
			return nil, errors.New("clickhouse unavailable")
		},
		fallback: &fakePresenceList{err: errors.New("redis unavailable")},
	}
	if _, err := p.GetActiveVisitorsCount(context.Background(), "site-1"); err == nil {
		t.Error("count err = nil with both stores down, want an error")
	}
	if _, err := p.GetActiveVisitorsByPage(context.Background(), "site-1", 20); err == nil {
		t.Error("pages err = nil with both stores down, want an error")
	}
}

// The typed-nil hazard: a nil *realtime.Tracker assigned straight into the fallback interface would
// make it non-nil, and a ClickHouse failure would then call a method on a nil receiver.
func TestNewLivePresenceWithoutRedisHasNoFallback(t *testing.T) {
	if p := NewLivePresence(nil, nil); p.fallback != nil {
		t.Fatalf("fallback = %#v with no tracker, want a nil interface", p.fallback)
	}
}

// The raw Redis list must not satisfy RealtimeReader, or a live surface could be wired to the
// answer that keeps convicted sessions. A compile-time check would break the build the wrong way
// round, so it is asserted at run time.
func TestTheRedisTrackerIsNotARealtimeReader(t *testing.T) {
	var tracker any = (*realtime.Tracker)(nil)
	if _, ok := tracker.(RealtimeReader); ok {
		t.Fatal("*realtime.Tracker satisfies RealtimeReader: a live surface could read the Redis list directly")
	}
	var live any = (*LivePresence)(nil)
	if _, ok := live.(RealtimeReader); !ok {
		t.Fatal("*LivePresence does not satisfy RealtimeReader")
	}
}
