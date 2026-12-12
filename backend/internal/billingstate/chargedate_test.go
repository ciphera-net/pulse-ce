package billingstate

import (
	"encoding/json"
	"testing"
	"time"
)

// TestChargeDate_HasNoTimeOfDayToGetWrong is the property the type exists for.
//
// The 15-08-2026 incident had two halves and this is the display one: a stored
// instant of 2026-08-15T23:24:01Z rendered as "Sun, 16/08/2026" on the customer's
// billing page, because a local-day formatter east of UTC reads the next day. The
// same column read 15-08 to the renewal guard. One column, two dates.
//
// A calendar date has no time-of-day, so there is no instant to shift — the string
// is identical no matter what the process's local zone is. This test sets TZ to the
// two extremes to prove it, because pinning one sign is half a guard: the recorded
// case before this one was a customer WEST of UTC seeing a date a day EARLY, and a
// negative-offset-only test cannot see the opposite sign.
func TestChargeDate_HasNoTimeOfDayToGetWrong(t *testing.T) {
	d := NewChargeDate(2026, time.August, 15)

	for _, zone := range []string{"UTC", "Pacific/Kiritimati", "Pacific/Midway", "America/New_York", "Europe/Brussels"} {
		t.Run(zone, func(t *testing.T) {
			loc, err := time.LoadLocation(zone)
			if err != nil {
				t.Skipf("zone %s unavailable: %v", zone, err)
			}
			orig := time.Local
			time.Local = loc
			t.Cleanup(func() { time.Local = orig })

			if got := d.String(); got != "2026-08-15" {
				t.Errorf("under %s: String() = %q, want 2026-08-15", zone, got)
			}
			b, err := json.Marshal(d)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(b) != `"2026-08-15"` {
				t.Errorf("under %s: JSON = %s, want \"2026-08-15\"", zone, b)
			}
		})
	}
}

// TestChargeDate_TheIncidentInstantResolvesToItsUTCDay: the stored instant from the
// incident, read as a calendar date, must be 15-08 — the day Mollie charged — and
// not the 16-08 the billing page displayed.
func TestChargeDate_TheIncidentInstantResolvesToItsUTCDay(t *testing.T) {
	instant := time.Date(2026, 8, 15, 23, 24, 1, 369274000, time.UTC)
	if got := ChargeDateFromTime(instant).String(); got != "2026-08-15" {
		t.Errorf("got %q, want 2026-08-15 (the day Mollie charged, not the local day a viewer east of UTC sees)", got)
	}
	// The same instant read in a UTC+14 zone is 16-08 locally, which is exactly the
	// string the customer's billing page showed. ChargeDateFromTime must not.
	kiritimati, err := time.LoadLocation("Pacific/Kiritimati")
	if err != nil {
		t.Skip("Pacific/Kiritimati unavailable")
	}
	if local := instant.In(kiritimati).Format("2006-01-02"); local != "2026-08-16" {
		t.Fatalf("fixture check: expected the local day under UTC+14 to be 2026-08-16, got %s", local)
	}
	if got := ChargeDateFromTime(instant.In(kiritimati)).String(); got != "2026-08-15" {
		t.Errorf("reading the same instant through a UTC+14 zone gave %q; the calendar date is a property of the instant, not the reader", got)
	}
}

func TestChargeDate_ZeroIsAbsenceNotAnEpoch(t *testing.T) {
	var zero ChargeDate

	if !zero.IsZero() {
		t.Error("the zero value must report IsZero")
	}
	// "" and not "0000-01-01": a missing date must not read as a real one in a log.
	if got := zero.String(); got != "" {
		t.Errorf("String() = %q, want empty", got)
	}
	if !zero.DueAt().IsZero() || !zero.StartOfDayUTC().IsZero() {
		t.Error("resolving an absent date must produce the zero instant, not the Go epoch")
	}
	// The whole point: absence is never late.
	if zero.IsOverdueAt(time.Now().AddDate(100, 0, 0), 36*time.Hour) {
		t.Error("an absent schedule must never read as overdue — NULL means no scheduled charge, not overdue since year zero")
	}
	b, err := json.Marshal(zero)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(b) != "null" {
		t.Errorf("JSON = %s, want null", b)
	}
	v, err := zero.Value()
	if err != nil {
		t.Fatalf("Value: %v", err)
	}
	if v != nil {
		t.Errorf("Value() = %v, want nil so the column stays NULL", v)
	}
}

// TestChargeDate_DueAtAndStartOfDayAreDifferentQuestions guards the distinction the
// design turns on: a deadline pins when lateness starts, a boundary pins where a
// period begins. Collapsing them would print an invoice period ending a day late.
func TestChargeDate_DueAtAndStartOfDayAreDifferentQuestions(t *testing.T) {
	d := NewChargeDate(2026, time.September, 15)

	start := d.StartOfDayUTC()
	if want := time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC); !start.Equal(want) {
		t.Errorf("StartOfDayUTC = %v, want %v", start, want)
	}
	due := d.DueAt()
	if want := time.Date(2026, 9, 15, 23, 59, 59, 999_999_999, time.UTC); !due.Equal(want) {
		t.Errorf("DueAt = %v, want %v", due, want)
	}
	if !due.After(start) {
		t.Error("DueAt must be after StartOfDayUTC — they answer different questions")
	}
	// Both must be UTC regardless of the process zone.
	if start.Location() != time.UTC || due.Location() != time.UTC {
		t.Errorf("resolution must be UTC-anchored: start=%v due=%v", start.Location(), due.Location())
	}
}

func TestChargeDate_IsOverdueAtBoundary(t *testing.T) {
	d := NewChargeDate(2026, time.August, 15)
	const grace = 36 * time.Hour
	boundary := d.DueAt().Add(grace) // 2026-08-17 11:59:59.999999999Z

	for _, tc := range []struct {
		name string
		now  time.Time
		want bool
	}{
		{"the morning of the charge", d.StartOfDayUTC().Add(9 * time.Hour), false},
		{"the last nanosecond of the charge day", d.DueAt(), false},
		{"one nanosecond into the grace", d.DueAt().Add(time.Nanosecond), false},
		{"one nanosecond before the grace expires", boundary.Add(-time.Nanosecond), false},
		{"exactly at the grace boundary", boundary, false},
		{"one nanosecond past the grace", boundary.Add(time.Nanosecond), true},
		{"a day past the grace", boundary.Add(24 * time.Hour), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := d.IsOverdueAt(tc.now, grace); got != tc.want {
				t.Errorf("IsOverdueAt(%v) = %v, want %v", tc.now.Format(time.RFC3339Nano), got, tc.want)
			}
		})
	}
}

func TestChargeDate_RoundTrips(t *testing.T) {
	t.Run("parse and print", func(t *testing.T) {
		d, err := ParseChargeDate("2026-09-15")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if got := d.String(); got != "2026-09-15" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("json", func(t *testing.T) {
		var d ChargeDate
		if err := json.Unmarshal([]byte(`"2026-09-15"`), &d); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !d.Equal(NewChargeDate(2026, time.September, 15)) {
			t.Errorf("got %v", d)
		}
	})

	t.Run("json null is absence", func(t *testing.T) {
		d := NewChargeDate(2026, time.September, 15)
		if err := json.Unmarshal([]byte(`null`), &d); err != nil {
			t.Fatalf("unmarshal null: %v", err)
		}
		if !d.IsZero() {
			t.Error("null must clear the value, not leave the previous one")
		}
	})

	t.Run("scan a DATE as lib/pq returns it", func(t *testing.T) {
		var d ChargeDate
		// lib/pq hands back a time.Time at midnight UTC for a DATE column.
		if err := d.Scan(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if got := d.String(); got != "2026-09-15" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("scan NULL", func(t *testing.T) {
		d := NewChargeDate(2026, time.September, 15)
		if err := d.Scan(nil); err != nil {
			t.Fatalf("scan nil: %v", err)
		}
		if !d.IsZero() {
			t.Error("scanning NULL must clear the value")
		}
	})

	t.Run("value is the canonical string", func(t *testing.T) {
		v, err := NewChargeDate(2026, time.September, 15).Value()
		if err != nil {
			t.Fatalf("value: %v", err)
		}
		if v != "2026-09-15" {
			t.Errorf("Value() = %v, want 2026-09-15", v)
		}
	})

	t.Run("a malformed string is an error, not a zero date", func(t *testing.T) {
		if _, err := ParseChargeDate("15/09/2026"); err == nil {
			t.Error("want an error — silently yielding the zero value would turn a parse bug into 'no scheduled charge'")
		}
	})
}

func TestChargeDate_NormalisesOverflow(t *testing.T) {
	// Month 13 is January of the next year, matching time.Date. The downgrade path
	// builds NewChargeDate(year, month+1, 1) and must not produce a month-13 date in
	// December.
	got := NewChargeDate(2026, time.Month(13), 1)
	if want := NewChargeDate(2027, time.January, 1); !got.Equal(want) {
		t.Errorf("NewChargeDate(2026, 13, 1) = %v, want %v", got, want)
	}
}
