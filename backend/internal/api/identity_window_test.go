package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"testing"
	"time"
)

// The configurable visitor-identity window (decision 10-09-2026; menu
// confirmed 11-09-2026 as Session only · 24 hours · 7 days · 30 days).
// Design: an internal note

// 🔴 THE INVARIANT THE WHOLE FEATURE RESTS ON: adding this setting must re-mint
// NOBODY. An unconfigured site (identity_window_days = 0) has to derive exactly
// the visitor_id it derived before the column existed.
//
// The failure mode is silent and estate-wide — every returning reader on every
// site becoming a new person on deploy day, with no error anywhere and no way to
// undo it, because the IP the identity derives from is destroyed at ingest.
//
// So this recomputes the PRE-CHANGE construction inline and demands equality,
// rather than trusting that the `windowDays <= 0` branch still spells the month.
//
// MUTATION CHECK: make visitorWindowKey return anything else for 0 — even
// "w30-" + the same number of days — and this goes red.
func TestTheDefaultWindowDerivesTheIdentityItAlwaysDid(t *testing.T) {
	withLegacyIdentity(t)
	SetSessionSecret("identity-window-test-secret")
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}

	const domain, ip, ua = "example.com", "203.0.113.9", "Mozilla/5.0 (Macintosh)"

	// The construction as it stood before this change, spelled out here on
	// purpose: a test that called the new code twice could not catch a change to
	// the key both calls share.
	legacy := func() string {
		localNow := time.Now().In(loc)
		monthly := monthlySessionSecret([]byte(sessionSecret), localNow.Format("2006-01"))
		vmac := hmac.New(sha256.New, monthly)
		vmac.Write([]byte("visitor:v1"))
		return identityHash(vmac.Sum(nil), domain, ip, ua)
	}

	_, got := computeIdentity(context.Background(), "site-1", domain, ip, ua, loc, 0)
	if want := legacy(); got != want {
		t.Fatalf("the default window changed the visitor identity:\n  got  %s\n  want %s", got, want)
	}
	if got == "" {
		t.Fatal("the default window must still produce a visitor identity")
	}
}

// The session identity must be untouched by the window. Bounce rate, duration,
// funnels, rate limiting and every Cerberus conviction key on session_id, so a
// visitor-identity setting that moved it would silently re-partition all of them.
func TestTheWindowNeverMovesTheSessionIdentity(t *testing.T) {
	SetSessionSecret("identity-window-test-secret")
	loc := time.UTC
	var first string
	for _, w := range []int{IdentityWindowSessionOnly, 0, 1, 7, 30} {
		sid, _ := computeIdentity(context.Background(), "site-1", "example.com", "203.0.113.9", "UA", loc, w)
		if sid == "" {
			t.Fatalf("window %d produced no session identity", w)
		}
		if first == "" {
			first = sid
			continue
		}
		if sid != first {
			t.Fatalf("window %d changed session_id: %s != %s", w, sid, first)
		}
	}
}

// `Session only` writes no visitor identity at all, and the read paths already
// cope: the dedup key is COALESCE(MIN(visitor_id), session_id) per session.
func TestSessionOnlyWritesNoVisitorIdentity(t *testing.T) {
	SetSessionSecret("identity-window-test-secret")
	_, vid := computeIdentity(context.Background(), "site-1", "example.com", "203.0.113.9", "UA", time.UTC, IdentityWindowSessionOnly)
	if vid != "" {
		t.Fatalf("session-only must produce no visitor identity, got %q", vid)
	}
	// 🔴 nil, never a pointer to "". An empty-string visitor_id is a real SHARED
	// identity: every visitor on the site would carry it, and
	// COALESCE(MIN(visitor_id), session_id) would collapse the site to one person.
	if p := visitorIDPtr(vid); p != nil {
		t.Fatalf("an absent visitor identity must store NULL, got a pointer to %q", *p)
	}
	if p := visitorIDPtr("abc"); p == nil || *p != "abc" {
		t.Fatal("a real visitor identity must still be stored")
	}
}

// 🔴 civilDayNumber must be pure CALENDAR arithmetic. A site-local day is not
// 86400 seconds across a DST boundary, so an epoch-seconds division shifts every
// bucket edge and identities straddling the shift split or merge.
//
// ⚠️ THE FIRST VERSION OF THIS TEST PROVED NOTHING, and its own negative control
// said so. It read each date at local MIDDAY — where a one-hour shift never
// crosses the UTC day boundary, so `unix/86400` stayed contiguous as well and a
// green result distinguished nothing. Reading at EVERY local hour is what
// exposes it: in Brussels at local 01:30, the spring-forward makes 30 March map
// to 29 March in UTC, and the naive index repeats.
//
// Zones come in PAIRS per the house rule, and deliberately include a zone with
// no DST at all (Kolkata) so a break there would mean the walk itself is wrong.
func TestCivilDayNumberIsDSTProof(t *testing.T) {
	cases := []struct {
		zone    string
		y, m, d int // a civil date a day or two before a transition
	}{
		{"Europe/Brussels", 2026, 3, 28},     // spring forward on the 29th
		{"Europe/Brussels", 2026, 10, 24},    // fall back on the 25th
		{"America/Santiago", 2026, 9, 5},     // southern-hemisphere forward
		{"Australia/Lord_Howe", 2026, 10, 3}, // a THIRTY-minute shift
		{"Pacific/Chatham", 2026, 9, 26},     // 12:45 standard offset
		{"Asia/Kolkata", 2026, 3, 28},        // no DST — the control zone
	}

	naiveBrokeIn := map[string]bool{}
	for _, tc := range cases {
		loc, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Fatalf("load %s: %v", tc.zone, err)
		}
		// Every local hour, because which hour exposes an epoch division depends
		// on the zone's offset relative to UTC midnight.
		for hour := 0; hour < 24; hour++ {
			// 🔴 A SKIPPED LOCAL TIME IS NOT A DATE, and time.Date NORMALISES it
			// silently rather than erroring. Santiago springs forward AT MIDNIGHT,
			// so 2026-09-06 00:30 does not exist and time.Date hands back
			// 2026-09-05 23:30 — a different civil date than the one asked for.
			// The first version of this loop read that as civilDayNumber getting
			// the arithmetic wrong; it was the fixture asking for an instant that
			// has no civil date.
			//
			// Production can never do this: the only caller passes
			// time.Now().In(loc), which is a real instant and therefore always
			// has a real civil date. So a requested time that does not round-trip
			// is skipped, with the round-trip itself as the check.
			exists := func(offset int) (time.Time, bool) {
				want := time.Date(tc.y, time.Month(tc.m), tc.d+offset, hour, 30, 0, 0, loc)
				y, m, d := want.Date()
				h, mi, _ := want.Clock()
				norm := time.Date(tc.y, time.Month(tc.m), tc.d+offset, hour, 30, 0, 0, time.UTC)
				return want, y == norm.Year() && m == norm.Month() && d == norm.Day() && h == hour && mi == 30
			}
			t0, ok0 := exists(0)
			if !ok0 {
				continue
			}
			prev, prevNaive := civilDayNumber(t0), t0.Unix()/86400
			for i := 1; i <= 3; i++ {
				ti, ok := exists(i)
				if !ok {
					// The chain is broken by a non-existent local time; the
					// remaining comparisons in this hour would be meaningless.
					break
				}
				got := civilDayNumber(ti)
				if got != prev+1 {
					t.Errorf("%s %s %02d:30: civil day moved by %d, must be exactly 1",
						tc.zone, ti.Format("2006-01-02"), hour, got-prev)
				}
				prev = got

				if naive := ti.Unix() / 86400; naive != prevNaive+1 {
					naiveBrokeIn[tc.zone] = true
					prevNaive = naive
				} else {
					prevNaive = naive
				}
			}
		}
	}

	// 🔴 THE NEGATIVE CONTROL, and it has already earned its place: it failed the
	// first version of this test and sent me back to the fixture.
	if len(naiveBrokeIn) == 0 {
		t.Fatal("unix/86400 stayed contiguous on every date and hour here — this test " +
			"cannot distinguish calendar arithmetic from an epoch division, so it proves nothing")
	}
	if naiveBrokeIn["Asia/Kolkata"] {
		t.Error("the naive index broke in a zone with NO DST — the walk itself is wrong, " +
			"so the break elsewhere is not evidence about DST")
	}
	t.Logf("negative control: unix/86400 broke in %d of %d zones (%v)", len(naiveBrokeIn), len(cases), naiveBrokeIn)
}

// A window key must be stable within its bucket and different across the edge —
// otherwise the setting either never rotates or rotates every day.
func TestVisitorWindowKeyBucketsByCivilDate(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}
	day := func(d int) time.Time { return time.Date(2026, time.September, d, 12, 0, 0, 0, loc) }

	// windowDays = 0 is the calendar month, whatever the day.
	if got, want := visitorWindowKey(day(1), 0), "2026-09"; got != want {
		t.Fatalf("month key: got %q want %q", got, want)
	}
	if visitorWindowKey(day(1), 0) != visitorWindowKey(day(30), 0) {
		t.Fatal("the calendar month must be one bucket for the whole month")
	}
	if visitorWindowKey(day(30), 0) == visitorWindowKey(time.Date(2026, time.October, 1, 12, 0, 0, 0, loc), 0) {
		t.Fatal("the calendar month must change at the 1st")
	}

	// windowDays = 1 is one bucket per civil day.
	seen := map[string]bool{}
	for d := 1; d <= 5; d++ {
		k := visitorWindowKey(day(d), 1)
		if seen[k] {
			t.Fatalf("a 1-day window reused bucket %q across days", k)
		}
		seen[k] = true
	}

	// windowDays = 7: exactly seven consecutive civil dates share a bucket, and
	// the eighth does not. Found by walking, not by asserting a chosen edge —
	// the grid's phase is an implementation detail and hard-coding it would pin
	// the wrong thing.
	start, runs := day(1), 0
	k0 := visitorWindowKey(start, 7)
	for i := 0; i < 40; i++ {
		if visitorWindowKey(day(1+i), 7) == k0 {
			runs++
		}
	}
	if runs < 1 || runs > 7 {
		t.Fatalf("a 7-day window held %d of 40 consecutive days in one bucket; must be 1..7", runs)
	}
	// and the bucket 7 days after any date is always a different one
	for d := 1; d <= 10; d++ {
		if visitorWindowKey(day(d), 7) == visitorWindowKey(day(d+7), 7) {
			t.Fatalf("day %d and day %d landed in the same 7-day bucket", d, d+7)
		}
	}

	// Two different window lengths must never collide with each other or with a
	// month string — a collision would silently merge two sites' worth of
	// identities if one changed its setting.
	keys := map[string]int{}
	for _, w := range []int{0, 1, 7, 30} {
		k := visitorWindowKey(day(11), w)
		if prev, dup := keys[k]; dup {
			t.Fatalf("window %d and window %d produced the same key %q", prev, w, k)
		}
		keys[k] = w
	}
}

// Changing the window must actually change the identity — the whole point.
func TestChangingTheWindowReMintsTheVisitorIdentity(t *testing.T) {
	withLegacyIdentity(t)
	SetSessionSecret("identity-window-test-secret")
	loc := time.UTC
	seen := map[string]int{}
	for _, w := range []int{0, 1, 7, 30} {
		_, vid := computeIdentity(context.Background(), "site-1", "example.com", "203.0.113.9", "UA", loc, w)
		if prev, dup := seen[vid]; dup {
			t.Fatalf("windows %d and %d derived the SAME visitor identity — the setting would do nothing", prev, w)
		}
		seen[vid] = w
	}
}
