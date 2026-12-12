package api

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// swapPersistDaystateSiteView replaces the Postgres write with fn for one test and resets the
// per-site claims, restoring both afterwards.
func swapPersistDaystateSiteView(t *testing.T, fn func(ctx context.Context, db *database.Client, siteID string, at time.Time) error) {
	t.Helper()
	orig := persistDaystateSiteView
	daystateViewPersistMu.Lock()
	daystateViewPersistedAt = map[string]time.Time{}
	daystateViewPersistMu.Unlock()
	persistDaystateSiteView = fn
	t.Cleanup(func() {
		persistDaystateSiteView = orig
		daystateViewPersistMu.Lock()
		daystateViewPersistedAt = map[string]time.Time{}
		daystateViewPersistMu.Unlock()
	})
}

func TestRecordDaystateViewedPersistsAtMostOncePerInterval(t *testing.T) {
	calls := make(chan string, 16)
	swapPersistDaystateSiteView(t, func(_ context.Context, _ *database.Client, siteID string, _ time.Time) error {
		calls <- siteID
		return nil
	})
	db := &database.Client{}

	for i := 0; i < 5; i++ {
		recordDaystateViewed(db, "site-a")
	}
	recordDaystateViewed(db, "site-b")

	got := map[string]int{}
	for i := 0; i < 2; i++ {
		select {
		case s := <-calls:
			got[s]++
		case <-time.After(2 * time.Second):
			t.Fatalf("persist calls = %v, want one per site", got)
		}
	}
	select {
	case s := <-calls:
		t.Fatalf("extra persist call for %s inside the interval", s)
	case <-time.After(100 * time.Millisecond):
	}
	if got["site-a"] != 1 || got["site-b"] != 1 {
		t.Fatalf("persist calls = %v, want site-a=1 site-b=1", got)
	}

	// Once the interval has passed for site-a, the next view is written again.
	daystateViewPersistMu.Lock()
	daystateViewPersistedAt["site-a"] = time.Now().Add(-daystateViewPersistInterval - time.Second)
	daystateViewPersistMu.Unlock()
	recordDaystateViewed(db, "site-a")
	select {
	case s := <-calls:
		if s != "site-a" {
			t.Fatalf("persist call for %s, want site-a", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no persist call for site-a after the interval elapsed")
	}
}

func TestRecordDaystateViewedRetriesAfterAFailedWrite(t *testing.T) {
	var mu sync.Mutex
	n := 0
	done := make(chan struct{}, 4)
	swapPersistDaystateSiteView(t, func(context.Context, *database.Client, string, time.Time) error {
		mu.Lock()
		n++
		first := n == 1
		mu.Unlock()
		defer func() { done <- struct{}{} }()
		if first {
			return errors.New("connection refused")
		}
		return nil
	})
	db := &database.Client{}

	recordDaystateViewed(db, "site-a")
	<-done
	// The failed write gave its claim back, so the very next view retries at once.
	deadline := time.Now().Add(2 * time.Second)
	for {
		daystateViewPersistMu.Lock()
		_, held := daystateViewPersistedAt["site-a"]
		daystateViewPersistMu.Unlock()
		if !held {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the failed write kept its claim; the next view would wait out the interval")
		}
		time.Sleep(5 * time.Millisecond)
	}
	recordDaystateViewed(db, "site-a")
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("no retry after the failed write")
	}
	mu.Lock()
	defer mu.Unlock()
	if n != 2 {
		t.Fatalf("persist attempts = %d, want 2", n)
	}
}

func TestRecordDaystateViewedWithoutADatabaseOnlyRecordsInMemory(t *testing.T) {
	swapPersistDaystateSiteView(t, func(context.Context, *database.Client, string, time.Time) error {
		t.Error("persist called with a nil database")
		return nil
	})
	recordDaystateViewed(nil, "site-a")
	time.Sleep(50 * time.Millisecond)
}

func TestDaystateShadowSkewSinceTakesTheEarlierSnapshot(t *testing.T) {
	base := time.Date(2026, 10, 5, 6, 40, 0, 0, time.UTC)
	cases := []struct {
		name             string
		daystate, served time.Time
		want             time.Time
	}{
		{"day-state older (open day up to 60 s behind)", base.Add(-45 * time.Second), base, base.Add(-45 * time.Second)},
		{"served older", base, base.Add(-10 * time.Second), base.Add(-10 * time.Second)},
		{"equal", base, base, base},
		{"no served instant", base, time.Time{}, base},
	}
	for _, tc := range cases {
		if got := daystateShadowSkewSince(tc.daystate, tc.served); !got.Equal(tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
