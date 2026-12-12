package botfilter

import (
	"testing"
	"time"
)

// square_window_foreign_clock: a nearly square window on a computer together with a clock zone the
// visitor's country does not use. The shapes come from the measurements of 26-11-2026: the crawler family
// with a 1280x1200 window and a Shanghai clock from Singapore (same UTC offset, so clock_mismatch agrees),
// and the people with square windows, who keep their own country's zone.
func TestSquareWindowForeignClock(t *testing.T) {
	at := time.Date(2026, 11, 26, 14, 0, 0, 0, time.UTC)
	crawler := Visit{Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1280, ViewportH: 1200,
		Language: "en-US", Timezone: "Asia/Shanghai", Country: "SG"},
		Start: at, Pageviews: 1, EngagedSeconds: 4, MaxScroll: 100}
	cases := []struct {
		name string
		edit func(Visit) Visit
		want Rule
	}{
		{"the crawler family: square window, Shanghai clock from Singapore", func(v Visit) Visit { return v }, SquareWindowForeignClock},
		{"another of its windows", func(v Visit) Visit { v.Device.ViewportW, v.Device.ViewportH = 1366, 1366; return v }, SquareWindowForeignClock},
		{"engaged and scrolled through three pages, still both signals", func(v Visit) Visit {
			v.Pageviews, v.EngagedSeconds, v.InputSeen, v.InputReported = 3, 90, true, true
			return v
		}, SquareWindowForeignClock},
		{"a square window with the country's own zone", func(v Visit) Visit { v.Device.Timezone = "Asia/Singapore"; return v }, None},
		{"a Shanghai clock in China", func(v Visit) Visit { v.Device.Country = "CN"; return v }, None},
		{"a foreign zone in a wide window", func(v Visit) Visit { v.Device.ViewportW, v.Device.ViewportH = 1920, 969; return v }, None},
		{"a window 12% from square is not square", func(v Visit) Visit { v.Device.ViewportW, v.Device.ViewportH = 1364, 1200; return v }, None},
		{"a square window under 900 pixels", func(v Visit) Visit { v.Device.ViewportW, v.Device.ViewportH = 850, 850; return v }, None},
		{"a phone is never judged by its window (D2)", func(v Visit) Visit { v.Device.Type, v.Device.OS = "mobile", "Android"; return v }, None},
		{"a zone it cannot place says nothing (India's old alias, in India)", func(v Visit) Visit {
			v.Device.Timezone, v.Device.Country = "Asia/Calcutta", "IN"
			return v
		}, None},
		{"no country says nothing", func(v Visit) Visit { v.Device.Country = ""; return v }, None},
		{"a snapped window with the home zone", func(v Visit) Visit {
			v.Device.ViewportW, v.Device.ViewportH, v.Device.Timezone, v.Device.Country = 960, 950, "Europe/Amsterdam", "NL"
			return v
		}, None},
	}
	for _, c := range cases {
		if got := CheckVisit(c.edit(crawler)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// * A one-page visit whose clock offset also disagrees is clock_mismatch's, which comes first.
	far := crawler
	far.Device.Country = "BR"
	if got := CheckVisit(far); got != ClockMismatch {
		t.Errorf("an offset mismatch on one page: got %q, want clock_mismatch first", got)
	}
	// * Rule 9 reads one visit's own facts, so it holds the visit before it is over too.
	if got := CheckEarly(crawler); got != SquareWindowForeignClock || !SquareWindowForeignClock.Early() {
		t.Errorf("CheckEarly on rule 9's shape: got %q, want square_window_foreign_clock", got)
	}
	if RuleForVerdictID(SquareWindowForeignClock.VerdictID()) != SquareWindowForeignClock || !SquareWindowForeignClock.Valid() ||
		SquareWindowForeignClock.AtArrival() || !SquareWindowForeignClock.AfterVisit() {
		t.Fatal("square_window_foreign_clock must be a rule judged after the visit, with its own verdict id")
	}
}
