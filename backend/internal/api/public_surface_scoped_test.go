package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// scopedCtx builds a gin context carrying the surface/membership markers a real
// request would have after routing + the access check. `public` sets the anonymous
// group marker; `member` (when non-nil) records the grant reason.
func scopedCtx(query string, public bool, member *bool) (*gin.Context, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/x"+query, nil)
	if public {
		c.Set(publicSurfaceKey, true)
	}
	if member != nil {
		c.Set(siteMemberKey, *member)
	}
	return c, w
}

func boolp(b bool) *bool { return &b }

// TestIsPublicScopedReadFailsSecure pins the predicate every read gate keys off.
// The unset case is the load-bearing one: a handler that reaches a gate without an
// access check having recorded membership must be treated as public-scoped (filters
// refused, fixed windows), never as a member.
func TestIsPublicScopedReadFailsSecure(t *testing.T) {
	cases := []struct {
		name   string
		public bool
		member *bool
		want   bool
	}{
		{"anonymous share group", true, nil, true},
		{"authenticated member", false, boolp(true), false},
		{"authenticated non-member (is_public fall-through)", false, boolp(false), true},
		{"membership never recorded — fail secure", false, nil, true},
		{"public group even if somehow marked member", true, boolp(true), false}, // member wins only off-group
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := scopedCtx("", tc.public, tc.member)
			// On the public group the marker forces public-scoped regardless of member.
			want := tc.want
			if tc.public {
				want = true
			}
			if got := isPublicScopedRead(c); got != want {
				t.Errorf("isPublicScopedRead = %v, want %v", got, want)
			}
		})
	}
}

// TestResolvePublicScopedRangeRefusesArbitraryDates is the F1 range-differencing fix.
// A public-scoped caller gets the share page's fixed windows, never a start_date/end_date
// of its own. (Built so two floored responses could not be subtracted to a single day; the
// floor went on 21-10-2026, D8, and the windows stay.) Members keep arbitrary ranges.
//
// MUTATION CHECK: drop the `if isPublicScopedRead(c)` branch in
// resolvePublicScopedRange and the non-member arbitrary-range case returns ok=true — red.
func TestResolvePublicScopedRangeRefusesArbitraryDates(t *testing.T) {
	member := boolp(true)
	nonMember := boolp(false)

	// Public-scoped (non-member): arbitrary dates refused with 400.
	c, w := scopedCtx("?start_date=2026-08-01&end_date=2026-08-02", false, nonMember)
	if _, _, _, ok := resolvePublicScopedRange(c, fixedWindows{}, scopedTestSite()); ok {
		t.Errorf("public-scoped read accepted an arbitrary date range — the share page's fixed windows are not enforced")
	}
	if w.Code != http.StatusBadRequest {
		t.Errorf("want 400 for arbitrary range on public-scoped read, got %d", w.Code)
	}

	// Anonymous group: same refusal.
	c, w = scopedCtx("?start_date=2026-08-01&end_date=2026-08-02", true, nil)
	if _, _, _, ok := resolvePublicScopedRange(c, fixedWindows{}, scopedTestSite()); ok || w.Code != http.StatusBadRequest {
		t.Errorf("anonymous group accepted an arbitrary date range (ok=%v, code=%d)", ok, w.Code)
	}

	// Member: arbitrary ranges still work.
	c, _ = scopedCtx("?start_date=2026-08-01&end_date=2026-08-02", false, member)
	if _, _, _, ok := resolvePublicScopedRange(c, fixedWindows{}, scopedTestSite()); !ok {
		t.Errorf("member lost the ability to request an arbitrary date range")
	}

	// Member: period=all resolves to the dashboard's data window.
	c, _ = scopedCtx("?period=all", false, member)
	start, end, period, ok := resolvePublicScopedRange(c, fixedWindows{}, scopedTestSite())
	if !ok || period != PeriodAll {
		t.Fatalf("member period=all: ok=%v period=%q", ok, period)
	}
	if got := start.Format("2006-01-02"); got != "2026-03-30" {
		t.Errorf("member period=all start = %s, want the dashboard window's 2026-03-30", got)
	}
	if got := end.Format("2006-01-02"); got != "2026-09-25" {
		t.Errorf("member period=all end = %s, want the dashboard window's 2026-09-25", got)
	}
}

// TestResolvePublicScopedRangeAllowlistsPeriods: public-scoped reads accept only the
// fixed window set; an unknown or sub-day period is refused; empty defaults to 30d.
func TestResolvePublicScopedRangeAllowlistsPeriods(t *testing.T) {
	nonMember := boolp(false)
	for _, tc := range []struct {
		query  string
		wantOK bool
	}{
		{"?period=30d", true},
		{"?period=7d", true},
		{"?period=today", true},
		{"?period=yesterday", true},
		{"", true}, // defaults to 30d
		// week/month/year are EXCLUDED: they are not in the share page's fixed set. (Until D8,
		// 21-10-2026, week−today on a Tuesday isolated Monday and 30d−week another span, so
		// differencing could narrow the floored cells: the primitive F1 closed against the floor.)
		{"?period=week", false},
		{"?period=month", false},
		{"?period=year", false},
		{"?period=1h", false},
		{"?period=24h", false},
		{"?period=nonsense", false},
		// "All time" is member-only: an unbounded, growing window is not one of the share page's
		// fixed windows (PULSE-20, 25-09-2026; until D8, 21-10-2026, it was also what the
		// fixed-window differencing defence ruled out).
		{"?period=all", false},
	} {
		c, w := scopedCtx(tc.query, false, nonMember)
		_, _, _, ok := resolvePublicScopedRange(c, fixedWindows{}, scopedTestSite())
		if ok != tc.wantOK {
			t.Errorf("period %q: ok=%v, want %v (code %d)", tc.query, ok, tc.wantOK, w.Code)
		}
		if !tc.wantOK && w.Code != http.StatusBadRequest {
			t.Errorf("period %q: want 400, got %d", tc.query, w.Code)
		}
		// The ALLOWLIST must be what refuses — not a later "unknown period" that would
		// vanish the day ResolvePeriod learns the token (All time is member-only).
		if !tc.wantOK && !strings.Contains(w.Body.String(), "period must be one of") {
			t.Errorf("period %q: refused by something other than the share allowlist: %s", tc.query, w.Body.String())
		}
	}
}

// TestClampPublicScopedIntervalForcesDay is the F2 minute-timeline fix. A public-scoped
// read is day-granular; a member keeps the interval requested.
//
// MUTATION CHECK: make clampPublicScopedInterval return `interval` unconditionally and
// the non-member minute/hour cases stop being clamped — red.
func TestClampPublicScopedIntervalForcesDay(t *testing.T) {
	nonMember := boolp(false)
	member := boolp(true)

	for _, in := range []string{"minute", "hour", "day"} {
		c, _ := scopedCtx("", false, nonMember)
		if got := clampPublicScopedInterval(c, in); got != "day" {
			t.Errorf("public-scoped interval %q clamped to %q, want day", in, got)
		}
		c, _ = scopedCtx("", true, nil) // anonymous group
		if got := clampPublicScopedInterval(c, in); got != "day" {
			t.Errorf("anonymous interval %q clamped to %q, want day", in, got)
		}
	}
	for _, in := range []string{"minute", "hour", "day"} {
		c, _ := scopedCtx("", false, member)
		if got := clampPublicScopedInterval(c, in); got != in {
			t.Errorf("member interval %q was clamped to %q — full fidelity lost", in, got)
		}
	}
}

// TestPublicShareRowLimitIsSmall guards the F19 constant: the fixed public row limit
// must stay small (the share page renders ten). Its first reason, the rows_withheld
// oracle, went with the floor on 21-10-2026 (D8); the limit stays with the share page.
func TestPublicShareRowLimitIsSmall(t *testing.T) {
	if publicShareRowLimit <= 0 || publicShareRowLimit > 25 {
		t.Errorf("publicShareRowLimit = %d, want a small fixed value (~10)", publicShareRowLimit)
	}
}
