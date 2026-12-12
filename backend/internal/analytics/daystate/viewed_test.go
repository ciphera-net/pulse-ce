package daystate

import (
	"testing"
	"time"
)

func TestRecordViewedKeepsLatest(t *testing.T) {
	resetViewedForTest()
	t.Cleanup(resetViewedForTest)

	site := "site-a"
	t0 := time.Date(2026, 10, 4, 10, 0, 0, 0, time.UTC)
	RecordViewed(site, t0)
	if got := LastViewed(site); !got.Equal(t0) {
		t.Fatalf("LastViewed = %v, want %v", got, t0)
	}

	// An EARLIER instant arriving after (out-of-order goroutine completion) must never regress
	// the recorded time.
	RecordViewed(site, t0.Add(-time.Minute))
	if got := LastViewed(site); !got.Equal(t0) {
		t.Fatalf("LastViewed after earlier record = %v, want unchanged %v", got, t0)
	}

	// A genuinely later instant must advance it.
	t1 := t0.Add(5 * time.Minute)
	RecordViewed(site, t1)
	if got := LastViewed(site); !got.Equal(t1) {
		t.Fatalf("LastViewed after later record = %v, want %v", got, t1)
	}
}

func TestLastViewedNeverRecordedIsZero(t *testing.T) {
	resetViewedForTest()
	t.Cleanup(resetViewedForTest)

	if got := LastViewed("never-seen"); !got.IsZero() {
		t.Fatalf("LastViewed(never-seen) = %v, want zero", got)
	}
}

func TestRecentlyViewedSitesWindow(t *testing.T) {
	resetViewedForTest()
	t.Cleanup(resetViewedForTest)

	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	RecordViewed("fresh", now.Add(-10*time.Second))
	RecordViewed("stale", now.Add(-2*time.Minute))

	got := RecentlyViewedSites(now, time.Minute)
	if len(got) != 1 || got[0] != "fresh" {
		t.Fatalf("RecentlyViewedSites(1m) = %v, want [fresh]", got)
	}

	got = RecentlyViewedSites(now, 3*time.Minute)
	set := map[string]bool{}
	for _, s := range got {
		set[s] = true
	}
	if !set["fresh"] || !set["stale"] || len(got) != 2 {
		t.Fatalf("RecentlyViewedSites(3m) = %v, want both sites", got)
	}
}

func TestRecentlyViewedSitesEmptyIsNonNil(t *testing.T) {
	resetViewedForTest()
	t.Cleanup(resetViewedForTest)

	got := RecentlyViewedSites(time.Now(), time.Minute)
	if got == nil {
		t.Fatal("RecentlyViewedSites returned nil, want empty non-nil slice")
	}
	if len(got) != 0 {
		t.Fatalf("RecentlyViewedSites = %v, want empty", got)
	}
}
