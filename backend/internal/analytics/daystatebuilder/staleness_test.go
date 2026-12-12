package daystatebuilder

import (
	"testing"
	"time"
)

func TestIsStale(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	fresh := MetaSnapshot{Exists: true, BuiltLSN: 100, TZ: "Europe/Brussels", DefHash: "h1", BuiltAt: now.Add(-10 * time.Minute)}

	cases := []struct {
		name           string
		meta           MetaSnapshot
		markerLSN      uint64
		tz, defHash    string
		settling       bool
		openDay        bool
		openDayEnabled bool
		now            time.Time
		wantStale      bool
		wantReason     StaleReason
	}{
		{
			name: "no meta row at all", meta: MetaSnapshot{Exists: false}, markerLSN: 0,
			tz: "Europe/Brussels", defHash: "h1", now: now,
			wantStale: true, wantReason: StaleReasonNoMeta,
		},
		{
			name: "fresh, no marker, no change", meta: fresh, markerLSN: 50,
			tz: "Europe/Brussels", defHash: "h1", now: now,
			wantStale: false, wantReason: StaleReasonFresh,
		},
		{
			name: "timezone changed — never debounced", meta: fresh, markerLSN: 0,
			tz: "America/New_York", defHash: "h1", now: now,
			wantStale: true, wantReason: StaleReasonTimezone,
		},
		{
			name: "def hash changed — never debounced", meta: fresh, markerLSN: 0,
			tz: "Europe/Brussels", defHash: "h2", now: now,
			wantStale: true, wantReason: StaleReasonDefHash,
		},
		{
			name: "marker newer than built_lsn, settled tier (no debounce)",
			meta: fresh, markerLSN: 101, tz: "Europe/Brussels", defHash: "h1",
			settling: false, now: now,
			wantStale: true, wantReason: StaleReasonMarker,
		},
		{
			name:      "marker newer than built_lsn, settling tier, inside 5-min debounce",
			meta:      MetaSnapshot{Exists: true, BuiltLSN: 100, TZ: "Europe/Brussels", DefHash: "h1", BuiltAt: now.Add(-1 * time.Minute)},
			markerLSN: 101, tz: "Europe/Brussels", defHash: "h1", settling: true, now: now,
			wantStale: false, wantReason: StaleReasonDebounced,
		},
		{
			name:      "marker newer than built_lsn, settling tier, past 5-min debounce",
			meta:      MetaSnapshot{Exists: true, BuiltLSN: 100, TZ: "Europe/Brussels", DefHash: "h1", BuiltAt: now.Add(-6 * time.Minute)},
			markerLSN: 101, tz: "Europe/Brussels", defHash: "h1", settling: true, now: now,
			wantStale: true, wantReason: StaleReasonMarker,
		},
		{
			name:      "marker newer, open day, flag ON, inside 30s debounce",
			meta:      MetaSnapshot{Exists: true, BuiltLSN: 100, TZ: "Europe/Brussels", DefHash: "h1", BuiltAt: now.Add(-15 * time.Second)},
			markerLSN: 101, tz: "Europe/Brussels", defHash: "h1", settling: true, openDay: true, openDayEnabled: true, now: now,
			wantStale: false, wantReason: StaleReasonDebounced,
		},
		{
			name:      "marker newer, open day, flag ON, past 30s debounce",
			meta:      MetaSnapshot{Exists: true, BuiltLSN: 100, TZ: "Europe/Brussels", DefHash: "h1", BuiltAt: now.Add(-61 * time.Second)},
			markerLSN: 101, tz: "Europe/Brussels", defHash: "h1", settling: true, openDay: true, openDayEnabled: true, now: now,
			wantStale: true, wantReason: StaleReasonMarker,
		},
		{
			name:      "marker newer, open day, flag OFF — falls back to settling debounce",
			meta:      MetaSnapshot{Exists: true, BuiltLSN: 100, TZ: "Europe/Brussels", DefHash: "h1", BuiltAt: now.Add(-61 * time.Second)},
			markerLSN: 101, tz: "Europe/Brussels", defHash: "h1", settling: true, openDay: true, openDayEnabled: false, now: now,
			wantStale: false, wantReason: StaleReasonDebounced,
		},
		{
			name:      "no marker, open day, flag ON, past 30s floor — still re-touched",
			meta:      MetaSnapshot{Exists: true, BuiltLSN: 100, TZ: "Europe/Brussels", DefHash: "h1", BuiltAt: now.Add(-61 * time.Second)},
			markerLSN: 0, tz: "Europe/Brussels", defHash: "h1", settling: true, openDay: true, openDayEnabled: true, now: now,
			wantStale: true, wantReason: StaleReasonMarker,
		},
		{
			name:      "no marker, open day, flag ON, inside 30s floor — fresh",
			meta:      MetaSnapshot{Exists: true, BuiltLSN: 100, TZ: "Europe/Brussels", DefHash: "h1", BuiltAt: now.Add(-15 * time.Second)},
			markerLSN: 0, tz: "Europe/Brussels", defHash: "h1", settling: true, openDay: true, openDayEnabled: true, now: now,
			wantStale: false, wantReason: StaleReasonFresh,
		},
		{
			name:      "no marker, settled day, no floor — fresh indefinitely",
			meta:      MetaSnapshot{Exists: true, BuiltLSN: 100, TZ: "Europe/Brussels", DefHash: "h1", BuiltAt: now.Add(-720 * time.Hour)},
			markerLSN: 0, tz: "Europe/Brussels", defHash: "h1", settling: false, now: now,
			wantStale: false, wantReason: StaleReasonFresh,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stale, reason := IsStale(c.meta, c.markerLSN, c.tz, c.defHash, c.settling, c.openDay, c.openDayEnabled, c.now)
			if stale != c.wantStale || reason != c.wantReason {
				t.Errorf("IsStale() = (%v, %q), want (%v, %q)", stale, reason, c.wantStale, c.wantReason)
			}
		})
	}
}

// TestIsStaleTimezoneAndDefHashNeverDebounced is a MUTATION check: if timezone/def_hash
// mismatches were ever moved below the debounce check (a plausible-looking refactor —
// "just check everything together"), a day built under the wrong timezone would be
// served as fresh for up to 5 minutes. Proven by construction here: a meta row that is
// BOTH inside the debounce window AND tz-mismatched must still report stale/timezone.
func TestIsStaleTimezoneAndDefHashNeverDebounced(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	justBuilt := MetaSnapshot{Exists: true, BuiltLSN: 100, TZ: "America/New_York", DefHash: "h1", BuiltAt: now.Add(-1 * time.Second)}

	stale, reason := IsStale(justBuilt, 0, "Europe/Brussels", "h1", true, false, false, now)
	if !stale || reason != StaleReasonTimezone {
		t.Fatalf("timezone mismatch inside the debounce window must still be stale: got (%v, %q)", stale, reason)
	}

	justBuilt.TZ = "Europe/Brussels"
	stale, reason = IsStale(justBuilt, 0, "Europe/Brussels", "h2", true, false, false, now)
	if !stale || reason != StaleReasonDefHash {
		t.Fatalf("def_hash mismatch inside the debounce window must still be stale: got (%v, %q)", stale, reason)
	}
}

// TestDebounceWindow_MutationGuard pins the three window values directly — if
// SettlingDebounce or OpenDayDebounce's constants are ever changed, or the settled-day
// "no floor" (0) return is ever removed, this fails immediately rather than only
// showing up as a flaky timing difference in TestIsStale above.
func TestDebounceWindow_MutationGuard(t *testing.T) {
	if got := debounceWindow(true, false, false); got != SettlingDebounce {
		t.Errorf("settling debounce = %v, want %v", got, SettlingDebounce)
	}
	if got := debounceWindow(true, true, true); got != OpenDayDebounce {
		t.Errorf("open-day debounce = %v, want %v", got, OpenDayDebounce)
	}
	if got := debounceWindow(true, true, false); got != SettlingDebounce {
		t.Errorf("open day with flag off must fall back to settling debounce, got %v", got)
	}
	if got := debounceWindow(false, false, false); got != 0 {
		t.Errorf("settled day debounce = %v, want 0 (no floor)", got)
	}
}
