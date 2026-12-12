package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/cache"
)

// * The rolling live window (?minutes=N) is what puts the dashboard in realtime mode:
// * one fan-out already feeds the chart, the KPI rail and every block below, so realtime
// * renders through the same path as every other period rather than a parallel set of
// * live endpoints.
// *
// * These tests pin parseLiveWindow's contract. The cache-key trap it guards against is
// * covered separately in TestLiveWindowCacheKeyIsMinuteResolved.

func liveWindowCtx(t *testing.T, query string, member bool) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/x?"+query, nil)
	// * callerIsSiteMember reads this; a member read is the only one allowed a
	// * sub-day window today.
	markSiteMember(c, member)
	return c, w
}

func TestLiveWindowAbsentIsNotLive(t *testing.T) {
	c, _ := liveWindowCtx(t, "period=7d", true)
	minutes, isLive, ok := parseLiveWindow(c)
	if !ok || isLive || minutes != 0 {
		t.Fatalf("no minutes= should be (0,false,true), got (%d,%v,%v)", minutes, isLive, ok)
	}
}

func TestLiveWindowParsesMinutes(t *testing.T) {
	c, _ := liveWindowCtx(t, "minutes=30", true)
	minutes, isLive, ok := parseLiveWindow(c)
	if !ok || !isLive || minutes != 30 {
		t.Fatalf("minutes=30 should be (30,true,true), got (%d,%v,%v)", minutes, isLive, ok)
	}
}

// * Two range specifications in one request mean the caller believes something about the
// * window that at least one of them contradicts. Refuse, and say which — never silently
// * prefer one. Same rule the Visitors surface already applies.
func TestLiveWindowRefusesToBeCombinedWithARange(t *testing.T) {
	for _, q := range []string{
		"minutes=30&period=7d",
		"minutes=30&start_date=2026-09-01",
		"minutes=30&end_date=2026-09-22",
	} {
		t.Run(q, func(t *testing.T) {
			c, w := liveWindowCtx(t, q, true)
			if _, _, ok := parseLiveWindow(c); ok {
				t.Fatal("expected refusal")
			}
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", w.Code)
			}
			if !strings.Contains(w.Body.String(), "cannot be combined") {
				t.Fatalf("the error must name the conflict, got %s", w.Body.String())
			}
		})
	}
}

func TestLiveWindowRejectsOutOfBoundsAndGarbage(t *testing.T) {
	for _, q := range []string{"minutes=0", "minutes=4", "minutes=1441", "minutes=-5", "minutes=abc", "minutes=1.5"} {
		t.Run(q, func(t *testing.T) {
			c, w := liveWindowCtx(t, q, true)
			if _, _, ok := parseLiveWindow(c); ok {
				t.Fatalf("%s should be rejected", q)
			}
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", w.Code)
			}
		})
	}
}

// * 🔴 The share surface is constrained to fixed allowlisted periods at day granularity
// * (F1/F2) because a short window on a low-traffic site is one visitor's arrival time.
// * Realtime on the public surface is a deliberate step behind the privacy pass, never a
// * side effect of adding this parameter. Delete the isPublicScopedRead guard and this
// * test goes red — which is the point.
func TestLiveWindowIsRefusedOnAPublicScopedRead(t *testing.T) {
	c, w := liveWindowCtx(t, "minutes=30", false)
	if _, _, ok := parseLiveWindow(c); ok {
		t.Fatal("a public-scoped read must not get a sub-day rolling window")
	}
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

// * 🔴 The trap this pins: the ordinary dashboard cache key formats its dates as
// * YYYY-MM-DD. A rolling live window keyed that way collapses EVERY window on a given
// * day onto one entry — a 30-minute view would be served a 6-hour view's payload, and
// * because the key stops changing the newest minute would never move. The dashboard
// * would sit visibly still while the orb pulsed, with no error anywhere.
// *
// * MUTATION CHECK: format the live branch's dates as "2006-01-02" instead of
// * "2006-01-02T15:04:05" and every live subtest below goes red.
// *
// * ⚠️ Mutating only the ":liveN" suffix does NOT red this, and that is correct rather than
// * a gap: start = end - N at cache.LiveWindowCacheTTL resolution, so the start component
// * already separates two windows of different length. The suffix is kept for readability
// * in Redis, and the comment on dashboardCacheKeyParts says so rather than implying a
// * guard that isn't one.
func TestLiveWindowCacheKeyIsMinuteResolved(t *testing.T) {
	// * 12:00 and 12:30 on the same day, two different window lengths.
	base := mustTime(t, "2026-09-22T12:00:00Z")
	later := mustTime(t, "2026-09-22T12:30:00Z")

	// * Assert on the JOINED key, not on the three parts with an AND — an AND lets one
	// * part that happens to differ mask a component that should have and did not.
	key := func(start, end time.Time, minutes int) string {
		s, e, i := dashboardCacheKeyParts(start, end, "minute", "", true, minutes)
		return s + "|" + e + "|" + i
	}

	t.Run("two windows of different length do not share an entry", func(t *testing.T) {
		if a, b := key(later.Add(-30*time.Minute), later, 30), key(later.Add(-360*time.Minute), later, 360); a == b {
			t.Fatalf("a 30-minute and a 6-hour window produced the same key: %s", a)
		}
	})

	// * THE one that matters. The window must roll with the clock, or a poll 30 minutes
	// * later is handed the same entry forever and the newest minute never grows.
	t.Run("the same window at a later minute does not reuse the entry", func(t *testing.T) {
		if a, b := key(base.Add(-30*time.Minute), base, 30), key(later.Add(-30*time.Minute), later, 30); a == b {
			t.Fatalf("the window did not roll: both minutes produced %s", a)
		}
	})

	// * PULSE-223: the key's own resolution must equal cache.LiveWindowCacheTTL — no more
	// * (which wasted a full 21-query rebuild on every poll even though the bucket the key
	// * names had not changed) and no less (which would silently serve a bucket's first
	// * build past the freshness its own TTL promises).
	//
	// MUTATION CHECK: truncate to time.Minute instead of cache.LiveWindowCacheTTL in
	// dashboardCacheKeyParts — "within the same TTL bucket" goes red first (two instants a
	// cache.LiveWindowCacheTTL apart land in different minutes too, by coincidence of the
	// chosen instants, so that subtest alone is not guaranteed to catch every such mutation,
	// but it does here; "crossing a bucket" stays green, which is the actual gap: a whole
	// minute of distinct 5s buckets would wrongly collapse onto one key).
	t.Run("two polls within the same TTL bucket reuse the entry", func(t *testing.T) {
		t1 := mustTime(t, "2026-09-22T12:00:00Z")
		t2 := t1.Add(cache.LiveWindowCacheTTL - time.Second) // * still inside the same bucket
		if a, b := key(t1.Add(-5*time.Minute), t1, 5), key(t2.Add(-5*time.Minute), t2, 5); a != b {
			t.Fatalf("two instants inside one %s bucket produced different keys: %s vs %s", cache.LiveWindowCacheTTL, a, b)
		}
	})

	t.Run("a poll crossing a TTL bucket boundary does not reuse the entry", func(t *testing.T) {
		t1 := mustTime(t, "2026-09-22T12:00:00Z")
		t2 := t1.Add(cache.LiveWindowCacheTTL) // * the next bucket
		if a, b := key(t1.Add(-5*time.Minute), t1, 5), key(t2.Add(-5*time.Minute), t2, 5); a == b {
			t.Fatalf("crossing a %s boundary did not change the key: %s", cache.LiveWindowCacheTTL, a)
		}
	})

	t.Run("a non-live range still keys by day, unchanged", func(t *testing.T) {
		s, e, i := dashboardCacheKeyParts(base, later, "day", "7d", false, 0)
		if s != "2026-09-22" || e != "2026-09-22" || i != "day:7d" {
			t.Fatalf("non-live keying changed: %s|%s|%s", s, e, i)
		}
	})
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("bad time %q: %v", s, err)
	}
	return v
}
