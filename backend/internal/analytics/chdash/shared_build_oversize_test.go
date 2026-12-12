package chdash

import (
	"context"
	"testing"
	"time"
)

// R63 (16-11-2026): a build over SharedBuildRetainLimit rows (only the member export asks for one, up to 50,001 rows
// per card) is served for sharedBuildOversizeTTL at most, so a few exports in a row cannot hold their big lists in a
// pod for the closed range's five minutes. Every other build keeps its envelope.
func TestSharedBuildTTLKeepsOversizedBuildsBriefly(t *testing.T) {
	cases := []struct {
		limit int
		open  bool
		want  time.Duration
	}{
		{SharedBuildListLimit, false, sharedBuildClosedTTL},
		{SharedBuildRetainLimit, false, sharedBuildClosedTTL},
		{SharedBuildRetainLimit + 1, false, sharedBuildOversizeTTL},
		{50_001, false, sharedBuildOversizeTTL},
		{SharedBuildListLimit, true, sharedBuildOpenTTL},
		{50_001, true, sharedBuildOpenTTL},
	}
	for _, c := range cases {
		if got := sharedBuildTTL(c.limit, c.open); got != c.want {
			t.Errorf("sharedBuildTTL(%d, open=%v) = %s, want %s", c.limit, c.open, got, c.want)
		}
	}
	if sharedBuildOversizeTTL >= sharedBuildClosedTTL {
		t.Fatalf("sharedBuildOversizeTTL %s must be shorter than the closed range's %s", sharedBuildOversizeTTL, sharedBuildClosedTTL)
	}
}

func TestSharedBuildStoreExpiresAnOversizedBuildSooner(t *testing.T) {
	s := NewSharedBuildStore()
	build := func(_ context.Context, _ int) (BuildResult, error) { return BuildResult{}, nil }
	day := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	small := NewSharedBuildKey("site-small", day, day.AddDate(0, 0, 1), "", false)
	large := NewSharedBuildKey("site-large", day, day.AddDate(0, 0, 1), "", false)
	if _, err := s.GetOrBuild(context.Background(), small, SharedBuildListLimit, false, false, build); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetOrBuild(context.Background(), large, 50_001, false, false, build); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.mu.Lock()
	smallExp, largeExp := s.entries[small].expiresAt, s.entries[large].expiresAt
	s.mu.Unlock()
	if smallExp.Before(now.Add(sharedBuildClosedTTL - 5*time.Second)) {
		t.Errorf("a 250-row closed build expires at +%s, want about %s", smallExp.Sub(now), sharedBuildClosedTTL)
	}
	if largeExp.After(now.Add(sharedBuildOversizeTTL + time.Second)) {
		t.Errorf("a 50,001-row closed build expires at +%s, want at most %s", largeExp.Sub(now), sharedBuildOversizeTTL)
	}
}
