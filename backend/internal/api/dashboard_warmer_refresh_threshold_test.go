package api

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/cache"
)

// TestDashboardWarmerRefreshThresholdCallersClassMinimumClearsTheFloor is the PULSE-235 round-3
// pin for finding 4: checkDue's only caller passes cache.DashboardCacheTTL (60s) as classMinimum,
// and the function's "threshold always strictly below entryTTL" guarantee needs classMinimum >
// dashboardWarmerFreshTTL (35s) — NOT classMinimum >= 2x it (70s), a stronger, DIFFERENT
// precondition a round-3 review mistakenly proposed enforcing. See
// dashboardWarmerRefreshThreshold's own doc comment for the arithmetic. This test pins the real
// caller's margin as a number and sweeps classMinimum values between the floor and 70s — a
// regime the 2x framing would wrongly call unsafe — to prove the guarantee already holds there.
//
// MUTATION CHECK 1: change dashboardWarmerFreshTTL from 35s to 60s (equal to the real caller's
// classMinimum) — the margin assertion below (want exactly 25s) fails, and the floor-regime
// strict-inequality check at classMinimum==dashboardWarmerFreshTTL (the boundary sub-test) fails
// too: threshold(60, 0) would equal entryTTL(60) exactly, violating "strictly below".
//
// MUTATION CHECK 2: apply the floor clamp BEFORE the half-cap (dashboardWarmerRefreshThreshold's
// own MUTATION CHECK 1) — the classMinimum=36 sweep case here fails independently of the
// monotonic sweep test elsewhere, confirming this test does not merely duplicate it.
func TestDashboardWarmerRefreshThresholdCallersClassMinimumClearsTheFloor(t *testing.T) {
	// The real caller's worst-case margin: at lastBuild<=0, entryTTL sits exactly at
	// classMinimum (60s, cache.DashboardCacheTTL), and threshold is the fixed floor (35s).
	entryTTL := cache.ResolveDashboardTTL(cache.DashboardRangeOpen, 0, cache.DashboardCacheTTL)
	threshold := dashboardWarmerRefreshThreshold(entryTTL, 0)
	if got, want := entryTTL-threshold, 25*time.Second; got != want {
		t.Fatalf("the real caller's worst-case margin (entryTTL-threshold at lastBuild<=0) = %v, want exactly %v", got, want)
	}

	// Sweep classMinimum values that a "classMinimum >= 2x the floor" (70s) requirement would
	// wrongly flag as unsafe — including one just 1s above the floor — and confirm the ACTUAL
	// necessary-and-sufficient condition (classMinimum > dashboardWarmerFreshTTL) is what holds.
	for _, classMinimum := range []time.Duration{
		dashboardWarmerFreshTTL + time.Second, // 36s: barely above the floor, far below 2x it
		40 * time.Second,
		50 * time.Second,
		cache.DashboardCacheTTL, // 60s: the real caller
		69 * time.Second,        // still below the (wrong) 2x figure
	} {
		entryTTL := cache.ResolveDashboardTTL(cache.DashboardRangeOpen, 0, classMinimum)
		threshold := dashboardWarmerRefreshThreshold(entryTTL, 0)
		if threshold >= entryTTL {
			t.Errorf("classMinimum=%v: threshold %v >= entryTTL %v — the guarantee needs only classMinimum > the floor (%v), not 2x it",
				classMinimum, threshold, entryTTL, dashboardWarmerFreshTTL)
		}
	}

	// At classMinimum exactly AT the floor, the guarantee's own precondition (classMinimum >
	// floor, strict) fails — and so does the guarantee: threshold reaches entryTTL exactly, not
	// strictly below it. Pinned here to make the precondition's necessity, not just its
	// sufficiency, part of this test.
	atFloor := dashboardWarmerFreshTTL
	entryTTLAtFloor := cache.ResolveDashboardTTL(cache.DashboardRangeOpen, 0, atFloor)
	thresholdAtFloor := dashboardWarmerRefreshThreshold(entryTTLAtFloor, 0)
	if thresholdAtFloor < entryTTLAtFloor {
		t.Errorf("classMinimum==floor (%v): threshold %v < entryTTL %v — expected the guarantee to just barely FAIL here (demonstrating classMinimum > floor is necessary, not merely sufficient)",
			atFloor, thresholdAtFloor, entryTTLAtFloor)
	}
}

// TestDashboardWarmerRefreshThresholdMissingBuildIsFixedFloor pins the "not measured"
// fallback: lastBuild<=0 (zero, from an entry written before PULSE-235 or with no
// BuildDuration set, or a negative value — which should never occur, but must not be
// treated as "measured" if it somehow did) always returns dashboardWarmerFreshTTL,
// regardless of entryTTL — today's exact pre-PULSE-235 behaviour, and in particular
// UNCONDITIONALLY: the fallback bypasses the half-TTL guard entirely rather than
// merely happening to compute the same floor value.
//
// The entryTTL=65s cases are chosen so the fallback and the general formula's own
// natural floor-then-half-clamp path would otherwise DISAGREE (half of 65s is 32.5s,
// below the 35s floor): at entryTTL=60s (classMinimum, unextended) both paths already
// agree on 35s regardless of this bug, which is why that case alone cannot catch
// either mutation below — 65s can.
//
// MUTATION CHECK 1: change `lastBuild <= 0` to `lastBuild == 0` — the negative
// sub-case at entryTTL=65s falls through into the 1.25x arithmetic (which still
// floors to 35s) and then INTO the half-TTL clamp (35 > 32.5), landing on 32.5s
// instead of 35s.
//
// MUTATION CHECK 2: delete the early-return fallback entirely (let lastBuild=0 fall
// through to the general formula) — the zero sub-case at entryTTL=65s fails the same
// way, landing on 32.5s instead of 35s.
func TestDashboardWarmerRefreshThresholdMissingBuildIsFixedFloor(t *testing.T) {
	const extendedButBelowDoubleFloor = 65 * time.Second // half = 32.5s, below the 35s floor

	for _, tc := range []struct {
		name      string
		entryTTL  time.Duration
		lastBuild time.Duration
	}{
		{"zero (unmeasured), unextended entryTTL", cache.DashboardCacheTTL, 0},
		{"negative (must never occur), unextended entryTTL", cache.DashboardCacheTTL, -time.Second},
		{"zero (unmeasured), extended entryTTL where half < the fixed floor", extendedButBelowDoubleFloor, 0},
		{"negative, extended entryTTL where half < the fixed floor", extendedButBelowDoubleFloor, -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := dashboardWarmerRefreshThreshold(tc.entryTTL, tc.lastBuild); got != dashboardWarmerFreshTTL {
				t.Errorf("dashboardWarmerRefreshThreshold(%v, %v) = %v, want %v (the fixed floor, unconditionally)",
					tc.entryTTL, tc.lastBuild, got, dashboardWarmerFreshTTL)
			}
		})
	}
}

// TestDashboardWarmerRefreshThresholdFastSiteMatchesTodaysBehaviour pins the explicit
// PULSE-235 compatibility case: a 0.1s build (most sites, per the 02-10 measurement) at
// its class-minimum entryTTL (60s, unextended) behaves EXACTLY as today — threshold at
// the fixed 35s floor, never reduced by the half-TTL guard. That guard applies only once
// a slow build has actually EXTENDED entryTTL past its class minimum (see the function's
// own comment) — this is the regime the guard explicitly leaves alone.
//
// MUTATION CHECK: apply the half-TTL clamp unconditionally (drop the `entryTTL >
// cache.DashboardCacheTTL` guard) — this test's threshold would become 30s (half of
// 60s) instead of 35s, silently making the warmer refresh LATER than today for the
// overwhelming majority of sites that never slow down enough to extend their TTL.
func TestDashboardWarmerRefreshThresholdFastSiteMatchesTodaysBehaviour(t *testing.T) {
	const lastBuild = 100 * time.Millisecond
	entryTTL := cache.ResolveDashboardTTL(cache.DashboardRangeOpen, lastBuild, cache.DashboardCacheTTL)
	if entryTTL != cache.DashboardCacheTTL {
		t.Fatalf("setup: entryTTL = %v, want exactly %v (unextended)", entryTTL, cache.DashboardCacheTTL)
	}

	got := dashboardWarmerRefreshThreshold(entryTTL, lastBuild)
	if got != dashboardWarmerFreshTTL {
		t.Errorf("dashboardWarmerRefreshThreshold(%v, %v) = %v, want exactly %v (today's behaviour, unclamped)",
			entryTTL, lastBuild, got, dashboardWarmerFreshTTL)
	}
	if got >= entryTTL {
		t.Errorf("threshold %v is not below entryTTL %v", got, entryTTL)
	}
}

// TestDashboardWarmerRefreshThresholdScalesWithBuildTime is the core PULSE-235 table: a
// slower build earns a proportionally larger head start, computed from the SAME
// entryTTL cache.ResolveDashboardTTL assigns that build at write time.
//
// MUTATION CHECK: change the multiplier from 1.25 to 1.0 or the pad from 10s to 0 — the
// "20s build" row (chosen clear of both the fixed floor and the half-TTL clamp) goes red.
func TestDashboardWarmerRefreshThresholdScalesWithBuildTime(t *testing.T) {
	cases := []struct {
		name      string
		lastBuild time.Duration
		want      time.Duration
	}{
		// 1.25×20s+10s = 35s = the fixed floor exactly: the boundary between "floor wins"
		// and "the scaled term wins".
		{"20s build sits exactly at the floor", 20 * time.Second, 35 * time.Second},
		// 1.25×30s+10s = 47.5s, clear of the floor; entryTTL=120s (4×30), half=60s, clear
		// of the half clamp too.
		{"30s build: scaled term wins, no clamp needed", 30 * time.Second, 47500 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entryTTL := cache.ResolveDashboardTTL(cache.DashboardRangeOpen, tc.lastBuild, cache.DashboardCacheTTL)
			got := dashboardWarmerRefreshThreshold(entryTTL, tc.lastBuild)
			if got != tc.want {
				t.Errorf("dashboardWarmerRefreshThreshold(entryTTL=%v, %v) = %v, want %v", entryTTL, tc.lastBuild, got, tc.want)
			}
		})
	}
}

// TestDashboardWarmerRefreshThresholdNeverReachesHalfTTLOnceExtended sweeps build
// durations from the design doc's own table (0.1s, 5s, 15s, 38s, 40s) plus values well
// past the 40s per-key deadline, and proves the invariant the design calls for: once a
// build has actually extended entryTTL past its class minimum AND half of that extended
// TTL is itself at or above the fixed floor, the threshold never reaches or exceeds half
// of entryTTL — which is what stops the warmer from attempting a refresh on nearly every
// tick for an expensive site whose entryTTL itself caps at closedRangeCacheTTL (5 min)
// long before the RAW 1.25×+10s term would.
//
// The `half >= dashboardWarmerFreshTTL` guard on that check is deliberate, not a weakening:
// at lastBuild=16s, entryTTL is 64s (just past the 60s class minimum) and half of THAT is
// 32s — below the 35s floor. The floor legitimately wins there (threshold=35s > half=32s),
// and that is correct, not a bug: see
// TestDashboardWarmerRefreshThresholdIsMonotonicNeverBelowFloorAndBelowEntryTTL, which pins
// the actual universal invariant (floor ≤ threshold < entryTTL, monotonic in lastBuild) this
// narrower check is a special case of once half clears the floor.
//
// Also asserts the weaker, unconditional invariant (threshold strictly below entryTTL)
// across the SAME sweep, including the floor regime where the half-TTL guard does not
// apply — a threshold at or above its own entryTTL would mean "always refresh", the
// opposite of damping load.
//
// MUTATION CHECK: delete the `threshold > half` clamp — the 100s/200s/1000s rows (whose
// entryTTL is pinned at the 300s ceiling while the raw scaled term keeps growing
// unbounded) push the computed threshold at or past entryTTL/2, and at 1000s past
// entryTTL itself.
func TestDashboardWarmerRefreshThresholdNeverReachesHalfTTLOnceExtended(t *testing.T) {
	buildDurations := []time.Duration{
		100 * time.Millisecond, 5 * time.Second, 15 * time.Second, 16 * time.Second,
		20 * time.Second, 38 * time.Second, 40 * time.Second, 41 * time.Second,
		74 * time.Second, 75 * time.Second, 100 * time.Second, 200 * time.Second, 1000 * time.Second,
	}
	for _, lastBuild := range buildDurations {
		entryTTL := cache.ResolveDashboardTTL(cache.DashboardRangeOpen, lastBuild, cache.DashboardCacheTTL)
		threshold := dashboardWarmerRefreshThreshold(entryTTL, lastBuild)

		if threshold >= entryTTL {
			t.Errorf("lastBuild=%v: threshold %v >= entryTTL %v — the warmer would refuse to ever consider this entry fresh",
				lastBuild, threshold, entryTTL)
		}
		if entryTTL > cache.DashboardCacheTTL {
			if half := entryTTL / 2; half >= dashboardWarmerFreshTTL && threshold > half {
				t.Errorf("lastBuild=%v: threshold %v exceeds half of the EXTENDED entryTTL %v (half=%v)",
					lastBuild, threshold, entryTTL, half)
			}
		}
	}
}

// TestDashboardWarmerRefreshThresholdIsMonotonicNeverBelowFloorAndBelowEntryTTL is the
// permanent regression test for the PULSE-235 round-2 review finding: dashboardWarmerRefreshThreshold
// was NOT monotonic in lastBuild. Between ~15s and ~17.5s of lastBuild — the narrow band where
// 4×lastBuild has JUST pushed entryTTL past its 60s class minimum — the OLD code applied the fixed
// 35s floor FIRST and the half-TTL clamp SECOND, so a half-TTL that was itself below the floor
// (half of a barely-extended 61s TTL is 30.5s) pulled an already-floored 35s back DOWN: 15s→35s,
// 15.001s→30.002s, 16s→32s, 17.5s→35s. A threshold that briefly DECREASES as lastBuild grows means
// a slightly slower build gets LESS head start than a slightly faster one — the opposite of the
// whole point of scaling the threshold by build cost — and the 30.002s/32s values are also below
// the 35s floor the function's own doc comment promises unconditionally.
//
// This sweeps lastBuild at MILLISECOND granularity across the full 0–20 minute range (not just the
// handful of named rows the other tests pin) — the dip above exists in a window under 3 seconds
// wide, which a sparser sweep could straddle without ever landing inside it — and asserts, at every
// point: the result is never below dashboardWarmerFreshTTL, is always strictly below entryTTL (the
// weaker invariant the sweep above already checks, repeated here across every point rather than a
// handful), and is never LESS than the threshold computed for a shorter lastBuild.
//
// MUTATION CHECK: apply the floor clamp BEFORE the half clamp (the order the function used to use)
// — this fails within the first few hundred iterations, at lastBuild just past 15s.
func TestDashboardWarmerRefreshThresholdIsMonotonicNeverBelowFloorAndBelowEntryTTL(t *testing.T) {
	prev := time.Duration(-1)
	for lastBuild := time.Duration(0); lastBuild <= 20*time.Minute; lastBuild += time.Millisecond {
		entryTTL := cache.ResolveDashboardTTL(cache.DashboardRangeOpen, lastBuild, cache.DashboardCacheTTL)
		threshold := dashboardWarmerRefreshThreshold(entryTTL, lastBuild)

		if threshold < dashboardWarmerFreshTTL {
			t.Fatalf("lastBuild=%v: threshold %v is below the %v floor", lastBuild, threshold, dashboardWarmerFreshTTL)
		}
		if threshold >= entryTTL {
			t.Fatalf("lastBuild=%v: threshold %v >= entryTTL %v", lastBuild, threshold, entryTTL)
		}
		if threshold < prev {
			t.Fatalf("lastBuild=%v: threshold %v is LESS than %v, the threshold computed for a SHORTER lastBuild — not monotonic",
				lastBuild, threshold, prev)
		}
		prev = threshold
	}
}

// TestDashboardWarmerRefreshThresholdAtThePerKeyDeadlineAndBeyond is the design doc's
// explicit "40s per-key deadline and beyond" requirement, pinned as its own test rather
// than folded into the sweep above, so a regression there has an unambiguous name.
//
// MUTATION CHECK: remove the half-TTL clamp — at lastBuild=200s (entryTTL capped at the
// 300s ceiling; raw 1.25×200+10=260s), the computed threshold (260s) would exceed half
// of entryTTL (150s), and this fails.
func TestDashboardWarmerRefreshThresholdAtThePerKeyDeadlineAndBeyond(t *testing.T) {
	for _, lastBuild := range []time.Duration{40 * time.Second, 60 * time.Second, 100 * time.Second, 200 * time.Second} {
		entryTTL := cache.ResolveDashboardTTL(cache.DashboardRangeOpen, lastBuild, cache.DashboardCacheTTL)
		threshold := dashboardWarmerRefreshThreshold(entryTTL, lastBuild)
		if half := entryTTL / 2; threshold > half {
			t.Errorf("lastBuild=%v (at/beyond the 40s per-key deadline): threshold %v exceeds half of entryTTL %v (half=%v) — the warmer would attempt a refresh on nearly every tick",
				lastBuild, threshold, entryTTL, half)
		}
		if threshold >= entryTTL {
			t.Errorf("lastBuild=%v: threshold %v >= entryTTL %v", lastBuild, threshold, entryTTL)
		}
	}
}
