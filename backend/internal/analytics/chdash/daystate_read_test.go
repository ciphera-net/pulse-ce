package chdash

import (
	"testing"
	"time"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-260 §6 — eligibility table, pure (no ClickHouse). evaluateDay/
// resolveOpenDayVerdict are the §4.6/§7 Q1/Q2 rules in isolation; the DB-backed
// equivalence suite (internal/analytics/daystate's own test package) proves the
// MERGED NUMBERS once eligibility has already said yes.
// ══════════════════════════════════════════════════════════════════════════

func mustDay(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func TestEvaluateDayEligibilityTable(t *testing.T) {
	day := mustDay(2026, 10, 3)
	now := day.Add(30 * time.Hour) // well into the next day

	base := DayMeta{
		Day: day, Found: true, BuiltLSN: 1000, BuiltCommitTime: now.Add(-time.Minute),
		TZ: "Europe/Brussels", DefHash: "abc123", DirtyLSN: 0,
	}

	cases := []struct {
		name       string
		m          DayMeta
		isOpen     bool
		now        time.Time
		wantOK     bool
		wantReason string
	}{
		{
			name: "clean day is eligible through the watermark",
			m:    base, now: now, wantOK: true,
		},
		{
			name:       "no meta row at all",
			m:          DayMeta{Day: day, Found: false},
			now:        now,
			wantReason: "no_meta",
		},
		{
			name: "tz mismatch",
			m: func() DayMeta {
				x := base
				x.TZ = "UTC"
				return x
			}(),
			now:        now,
			wantReason: "tz_mismatch",
		},
		{
			name: "def_hash mismatch (a deploy changed the derivation)",
			m: func() DayMeta {
				x := base
				x.DefHash = "different"
				return x
			}(),
			now:        now,
			wantReason: "def_hash_mismatch",
		},
		{
			name: "dirty but within the closed bound (5 min)",
			m: func() DayMeta {
				x := base
				x.DirtyLSN = x.BuiltLSN + 1
				x.BuiltCommitTime = now.Add(-4 * time.Minute)
				return x
			}(),
			now:    now,
			wantOK: true,
		},
		{
			name: "dirty and past the closed bound",
			m: func() DayMeta {
				x := base
				x.DirtyLSN = x.BuiltLSN + 1
				x.BuiltCommitTime = now.Add(-6 * time.Minute)
				return x
			}(),
			now:        now,
			wantReason: "stale_closed",
		},
		{
			name: "open day, dirty, within the 60s open bound",
			m: func() DayMeta {
				x := base
				x.DirtyLSN = x.BuiltLSN + 1
				x.BuiltCommitTime = now.Add(-30 * time.Second)
				return x
			}(),
			isOpen: true,
			now:    now,
			wantOK: true,
		},
		{
			name: "open day, dirty, past the 60s open bound (but inside the 5min closed bound)",
			m: func() DayMeta {
				x := base
				x.DirtyLSN = x.BuiltLSN + 1
				x.BuiltCommitTime = now.Add(-90 * time.Second)
				return x
			}(),
			isOpen:     true,
			now:        now,
			wantReason: "stale_open",
		},
		{
			name: "crossing flags nonzero does NOT gate eligibility (Q2 ruling)",
			m: func() DayMeta {
				x := base
				x.CrossingPrev, x.CrossingNext = 3, 5
				return x
			}(),
			now:    now,
			wantOK: true,
		},
		{
			name: "exactly at the closed bound boundary (5min) is still eligible",
			m: func() DayMeta {
				x := base
				x.DirtyLSN = x.BuiltLSN + 1
				x.BuiltCommitTime = now.Add(-DaystateClosedFreshnessBound)
				return x
			}(),
			now:    now,
			wantOK: true,
		},
		{
			name: "one nanosecond past the closed bound is ineligible",
			m: func() DayMeta {
				x := base
				x.DirtyLSN = x.BuiltLSN + 1
				x.BuiltCommitTime = now.Add(-DaystateClosedFreshnessBound - time.Nanosecond)
				return x
			}(),
			now:        now,
			wantReason: "stale_closed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := evaluateDay(tc.m, "Europe/Brussels", "abc123", tc.isOpen, tc.now, now)
			if v.Eligible != tc.wantOK {
				t.Fatalf("Eligible = %v, want %v (reason=%q)", v.Eligible, tc.wantOK, v.Reason)
			}
			if !tc.wantOK && v.Reason != tc.wantReason {
				t.Fatalf("Reason = %q, want %q", v.Reason, tc.wantReason)
			}
			if tc.wantOK && v.EffectiveAt.IsZero() {
				t.Fatal("eligible verdict must carry a non-zero EffectiveAt")
			}
		})
	}
}

// Mutation check (named in the task): removing the Q1 bound entirely (always eligible when
// dirty) must change behaviour — proven by asserting the ineligible case above actually depends
// on the bound, not on some other accidental condition.
func TestEvaluateDayStaleBoundIsLoadBearing(t *testing.T) {
	day := mustDay(2026, 10, 3)
	now := day.Add(30 * time.Hour)
	m := DayMeta{
		Day: day, Found: true, BuiltLSN: 1000, DirtyLSN: 1001,
		TZ: "UTC", DefHash: "h", BuiltCommitTime: now.Add(-time.Hour), // far past any bound
	}
	v := evaluateDay(m, "UTC", "h", false, now, now)
	if v.Eligible {
		t.Fatal("a day stale for an hour must not be eligible under the 5-minute closed bound — the bound is not being applied")
	}
	// Shrinking the staleness to just inside the bound must flip it to eligible, proving the
	// SAME function is bound-sensitive rather than unconditionally refusing dirty days.
	m.BuiltCommitTime = now.Add(-time.Minute)
	v = evaluateDay(m, "UTC", "h", false, now, now)
	if !v.Eligible {
		t.Fatal("a day stale for 1 minute must be eligible under the 5-minute closed bound")
	}
}

func TestResolveOpenDayVerdict(t *testing.T) {
	day := mustDay(2026, 10, 4)
	eligible := DayVerdict{Day: day, Eligible: true, EffectiveAt: day}

	t.Run("open-day mode on: pass the real verdict through unchanged", func(t *testing.T) {
		got := resolveOpenDayVerdict(eligible, "on")
		if !got.Eligible {
			t.Fatal("mode=on must not override an already-eligible verdict")
		}
	})

	t.Run("open-day mode off: always forced to a build, regardless of the real verdict", func(t *testing.T) {
		got := resolveOpenDayVerdict(eligible, "off")
		if got.Eligible {
			t.Fatal("mode=off must force the open day to on-demand build even if it read as fresh")
		}
		if got.Reason != "open_day_build" {
			t.Fatalf("Reason = %q, want open_day_build", got.Reason)
		}
	})

	t.Run("open-day mode empty (unset) behaves like off", func(t *testing.T) {
		got := resolveOpenDayVerdict(eligible, "")
		if got.Eligible {
			t.Fatal("an unset DAYSTATE_OPEN_DAY must default to off (always build), never silently trust a row")
		}
	})
}

func TestDaystateDaysEnumeratesSiteLocalMidnights(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	start := time.Date(2026, 3, 10, 0, 0, 0, 0, loc)
	end := time.Date(2026, 3, 13, 0, 0, 0, 0, loc).Add(-time.Microsecond) // 3 whole days
	days := DaystateDays(start, end, loc)
	if len(days) != 3 {
		t.Fatalf("len(days) = %d, want 3: %v", len(days), days)
	}
	for i, want := range []int{10, 11, 12} {
		if days[i].Day() != want || days[i].Month() != time.March || days[i].Location() != loc {
			t.Errorf("days[%d] = %v, want March %d in %v", i, days[i], want, loc)
		}
	}
}

func TestDaystateDaysAcrossDSTSpring(t *testing.T) {
	// 2026-03-29 is the EU spring-forward day (23 real hours) for Europe/Brussels. The walk must
	// still enumerate it as exactly one day, by Y/M/D, never miscounted by wall-clock duration.
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	start := time.Date(2026, 3, 28, 0, 0, 0, 0, loc)
	end := time.Date(2026, 3, 31, 0, 0, 0, 0, loc)
	days := DaystateDays(start, end, loc)
	if len(days) != 3 {
		t.Fatalf("len(days) = %d, want 3 (28,29,30): %v", len(days), days)
	}
	if days[1].Day() != 29 {
		t.Fatalf("days[1] = %v, want the 29th (the DST day) present and counted once", days[1])
	}
}

func TestDaystateDaysEmptyRange(t *testing.T) {
	loc := time.UTC
	start := time.Date(2026, 3, 10, 0, 0, 0, 0, loc)
	end := start // zero-width
	if got := DaystateDays(start, end, loc); len(got) != 0 {
		t.Fatalf("DaystateDays(empty) = %v, want none", got)
	}
}

func TestTruncateDimRowsLimitParams(t *testing.T) {
	rows := make([]daystateDimRow, 10)
	for i := range rows {
		rows[i] = daystateDimRow{Value: string(rune('a' + i))}
	}
	if got := truncateDimRows(rows, "$6", 3, 250); len(got) != 3 {
		t.Fatalf("$6 (ordinary limit): got %d rows, want 3", len(got))
	}
	if got := truncateDimRows(rows, "$7", 3, 250); len(got) != 10 {
		t.Fatalf("$7 (country_limit=250) over only 10 rows: got %d, want 10 (no truncation needed)", len(got))
	}
	if got := truncateDimRows(rows, "", 1, 1); len(got) != 10 {
		t.Fatalf("no limitParam (channel/language_group): got %d rows, want all 10 untouched", len(got))
	}
	if got := truncateDimRows(rows, "$6", 0, 250); len(got) != 10 {
		t.Fatalf("limit<=0 means unlimited: got %d, want 10", len(got))
	}
}

func TestBoolToUint8(t *testing.T) {
	if boolToUint8(true) != 1 {
		t.Fatal("boolToUint8(true) != 1")
	}
	if boolToUint8(false) != 0 {
		t.Fatal("boolToUint8(false) != 0")
	}
}

func TestRatioPtrAndDivPtr(t *testing.T) {
	if got := ratioPtr(1, 0, 100); got != nil {
		t.Fatalf("ratioPtr with zero denominator = %v, want nil", got)
	}
	if got := ratioPtr(1, 4, 100); got == nil || *got != 25 {
		t.Fatalf("ratioPtr(1,4,100) = %v, want 25", got)
	}
	if got := divPtr(10, 0); got != nil {
		t.Fatalf("divPtr with zero denominator = %v, want nil", got)
	}
	if got := divPtr(9, 3); got == nil || *got != 3 {
		t.Fatalf("divPtr(9,3) = %v, want 3", got)
	}
}

func TestRebindDaystateWallClockKeepsWallClockFields(t *testing.T) {
	// A ClickHouse-scanned "UTC-labelled wall clock" value — rebinding must change ONLY the
	// location, never the Y/M/D/H/M/S numbers (the same contract rebindWallClock documents for
	// the Postgres side; see that function's own doc comment in internal/database/stats.go).
	loc, err := time.LoadLocation("Asia/Tbilisi")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	in := time.Date(2026, 10, 3, 14, 30, 0, 0, time.UTC)
	got := rebindDaystateWallClock(in, loc)
	if got.Year() != 2026 || got.Month() != time.October || got.Day() != 3 || got.Hour() != 14 || got.Minute() != 30 {
		t.Fatalf("rebindDaystateWallClock changed the wall-clock fields: got %v", got)
	}
	if got.Location() != loc {
		t.Fatalf("rebindDaystateWallClock did not attach loc: got %v", got.Location())
	}
}

// TestDaystateDimMergeMaxMemoryBytesRaisesBelowSharedDefault pins
// daystateDimMergeMaxMemoryBytes' own contract (client.go): the dims card group's per-query cap
// is raised to the already-ops-approved ceiling whenever the shared config default sits below
// it, never lowered, and the "0 means use ClickHouse's own server default" and "already at or
// above the ceiling" cases pass through unchanged.
func TestDaystateDimMergeMaxMemoryBytesRaisesBelowSharedDefault(t *testing.T) {
	cases := []struct {
		name   string
		shared int64
		want   int64
	}{
		{"shared default (1 GiB) is raised to the ceiling", 1 << 30, daystateDimMergeMaxMemoryCeilingBytes},
		{"a shared value already at the ceiling is unchanged", daystateDimMergeMaxMemoryCeilingBytes, daystateDimMergeMaxMemoryCeilingBytes},
		{"a shared value ABOVE the ceiling is never lowered", daystateDimMergeMaxMemoryCeilingBytes + 1, daystateDimMergeMaxMemoryCeilingBytes + 1},
		{"zero (server default, no per-query override) passes through unchanged", 0, 0},
		{"negative (never produced by config.Load, defensive) passes through unchanged", -1, -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := &Client{maxQueryMemoryBytes: c.shared}
			if got := client.daystateDimMergeMaxMemoryBytes(); got != c.want {
				t.Errorf("daystateDimMergeMaxMemoryBytes() with shared=%d = %d, want %d", c.shared, got, c.want)
			}
		})
	}
}
