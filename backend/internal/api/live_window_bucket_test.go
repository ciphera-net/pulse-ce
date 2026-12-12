package api

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cache"
)

// PULSE-341: requests of one live poll (the dashboard rail and its list cards, milliseconds
// apart) name the identical window, so their shared builds share one key and one build; the
// window trails now by less than one cache step and still spans exactly N minutes.
//
// Mutation: return the raw `now` from liveWindowBounds and the same-bucket windows differ (and
// their shared-build keys with them).
func TestLiveWindowBoundsShareOneWindowPerCacheStep(t *testing.T) {
	bucket := time.Date(2026, 10, 6, 22, 12, 35, 0, time.UTC) // a multiple of the 5 s step
	first := bucket.Add(120 * time.Millisecond)
	second := bucket.Add(4*time.Second + 900*time.Millisecond)

	s1, e1 := liveWindowBounds(5, first)
	s2, e2 := liveWindowBounds(5, second)
	if !s1.Equal(s2) || !e1.Equal(e2) {
		t.Fatalf("same bucket, different windows: [%v, %v] vs [%v, %v]", s1, e1, s2, e2)
	}
	if k1, k2 := chdash.NewSharedBuildKey("site", s1, e1, "", false), chdash.NewSharedBuildKey("site", s2, e2, "", false); k1 != k2 {
		t.Fatalf("same bucket, different shared-build keys: %+v vs %+v", k1, k2)
	}
	if e1.After(first) || first.Sub(e1) >= cache.LiveWindowCacheTTL {
		t.Fatalf("window end %v must trail now %v by less than %v", e1, first, cache.LiveWindowCacheTTL)
	}
	if got := e1.Sub(s1); got != 5*time.Minute {
		t.Fatalf("window spans %v, want 5m", got)
	}

	s3, e3 := liveWindowBounds(5, bucket.Add(cache.LiveWindowCacheTTL))
	if !e3.Equal(e1.Add(cache.LiveWindowCacheTTL)) || !s3.Equal(s1.Add(cache.LiveWindowCacheTTL)) {
		t.Fatalf("the next bucket's window = [%v, %v], want one step later", s3, e3)
	}
}
