package database

import (
	"testing"
	"time"
)

// hoursEvery returns the starts of every hour from `from`, `n` of them, `step` apart.
func hoursEvery(from time.Time, n int, step time.Duration) []time.Time {
	out := make([]time.Time, n)
	for i := range out {
		out[i] = from.Add(time.Duration(i) * step)
	}
	return out
}

// TestQuietAfterHours: a site's threshold is twice its longest quiet spell of the 30 days before its last active hour,
// 24 to 168 hours, and 168 while the site is under a week old. The cases are the shapes measured on production
// (an internal note): a store with events every hour, a small site with spells of days.
// MUTATION CHECKS: drop the 30-day bound and the "older spell" case reads 100 hours; drop the young-site rule and the
// "three days old" case reads 24; drop either clamp and the busy or the "200 hours" case leaves 24..168.
func TestQuietAfterHours(t *testing.T) {
	last := time.Date(2026, 11, 10, 16, 0, 0, 0, time.UTC)
	long := last.AddDate(0, -3, 0) // a site with months of history
	withSpell := func(spellHours int, startsBeforeLast time.Duration) []time.Time {
		// Every hour for the 40 days before last, except a spell of spellHours hours starting startsBeforeLast before it.
		hours := hoursEvery(last.Add(-40*24*time.Hour), 40*24+1, time.Hour)
		gapFrom := last.Add(-startsBeforeLast)
		var out []time.Time
		for _, h := range hours {
			if h.After(gapFrom) && !h.After(gapFrom.Add(time.Duration(spellHours)*time.Hour)) {
				continue
			}
			out = append(out, h)
		}
		return out
	}
	for _, c := range []struct {
		name  string
		first time.Time
		hours []time.Time
		want  int
	}{
		{"no hours at all: the longest wait", long, nil, QuietAfterMaxHours},
		{"an event every hour: the least wait", long, hoursEvery(last.Add(-30*24*time.Hour), 30*24+1, time.Hour), QuietAfterMinHours},
		{"a 30-hour spell 5 days ago: twice it", long, withSpell(30, 5*24*time.Hour), 60},
		{"a 100-hour spell: twice it is past the most, so the most", long, withSpell(100, 10*24*time.Hour), QuietAfterMaxHours},
		{"an 11-hour spell: twice it is under a day, so a day", long, withSpell(11, 3*24*time.Hour), QuietAfterMinHours},
		{"a 100-hour spell that began 35 days before the last hour is outside the month", long, withSpell(100, 35*24*time.Hour), QuietAfterMinHours},
		{"three days old: no rhythm yet, the longest wait", last.Add(-3 * 24 * time.Hour), hoursEvery(last.Add(-3*24*time.Hour), 73, time.Hour), QuietAfterMaxHours},
		{"a day an hour for 8 days: a 23-hour spell, twice it", last.Add(-8 * 24 * time.Hour), hoursEvery(last.Add(-8*24*time.Hour), 9, 24*time.Hour), 46},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := QuietAfterHours(c.first, c.hours); got != c.want {
				t.Errorf("QuietAfterHours = %d, want %d", got, c.want)
			}
		})
	}

	// The order of the hours does not matter, and an hour given twice is one hour.
	hours := withSpell(30, 5*24*time.Hour)
	shuffled := append([]time.Time{hours[len(hours)-1], hours[0]}, hours[1:len(hours)-1]...)
	shuffled = append(shuffled, hours[7])
	if got := QuietAfterHours(long, shuffled); got != 60 {
		t.Errorf("unsorted, with a repeat: %d, want 60", got)
	}
}

// TestSiteQuietAfter: a measured threshold is the site's own; an unmeasured one (NULL) is the longest wait.
func TestSiteQuietAfter(t *testing.T) {
	if got := (&Site{}).QuietAfter(); got != QuietAfterMaxHours*time.Hour {
		t.Errorf("unmeasured: %s, want %s", got, QuietAfterMaxHours*time.Hour)
	}
	h := 36
	if got := (&Site{QuietAfterHours: &h}).QuietAfter(); got != 36*time.Hour {
		t.Errorf("measured 36: %s", got)
	}
}
