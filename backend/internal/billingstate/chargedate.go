package billingstate

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"
)

// ChargeDateLayout is the only textual form a ChargeDate ever takes: the calendar
// date, ISO-ordered, with no time and no zone. It is what Mollie's wire format uses
// (mollie.ShortDate marshals "2006-01-02"), what Postgres DATE stores, and what
// travels to the browser.
const ChargeDateLayout = "2006-01-02"

// ChargeDate is a calendar date: a day, with no time-of-day and no timezone.
//
// 🔴 The unexported field is the entire point of this type, not an accident of
// style. A billing date is a fact about the schedule, not about where the reader is
// sitting — and every previous attempt to carry one as a time.Time has produced the
// same defect. Rendering an instant with a LOCAL-day formatter shows a different
// date to different viewers: pulse-frontend's formatDate.ts records a customer in
// New York shown 14/05 for a plan renewing 15/05, and on 15-08-2026 the billing page
// showed "RENEWS Sun, 16/08/2026" for a stored 2026-08-15T23:24:01Z — a day late,
// for a charge Mollie had already taken that morning. One column, two dates.
//
// Because the value here has no time-of-day, it cannot render on the wrong day in
// any timezone. That is a stronger guarantee than a convention nobody can enforce at
// review time. Turning one into an instant requires naming WHICH instant you mean —
// DueAt or StartOfDayUTC — and those two functions are the only ones that do it.
type ChargeDate struct {
	// y/m/d rather than a time.Time so there is no instant to accidentally hand to
	// a formatter, and no location field to be wrong.
	y int
	m time.Month
	d int
}

// NewChargeDate builds a ChargeDate from calendar parts, normalising overflow the
// way time.Date does (month 13 becomes January of the next year).
func NewChargeDate(year int, month time.Month, day int) ChargeDate {
	t := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	return ChargeDate{y: t.Year(), m: t.Month(), d: t.Day()}
}

// ChargeDateFromTime reads the calendar date an instant falls on IN UTC.
//
// Use it only where the source is already UTC-anchored: a Mollie ShortDate (which
// parses with time.Parse and is therefore UTC), or a DATE column read back through
// lib/pq. Handing it a local-zone instant re-introduces exactly the ambiguity this
// type exists to remove.
func ChargeDateFromTime(t time.Time) ChargeDate {
	u := t.UTC()
	return ChargeDate{y: u.Year(), m: u.Month(), d: u.Day()}
}

// ParseChargeDate parses the canonical "YYYY-MM-DD" form.
func ParseChargeDate(s string) (ChargeDate, error) {
	t, err := time.Parse(ChargeDateLayout, s)
	if err != nil {
		return ChargeDate{}, fmt.Errorf("parse charge date %q: %w", s, err)
	}
	return ChargeDateFromTime(t), nil
}

// IsZero reports whether this is the zero value — which is NOT a date, and must
// never be treated as one. A NULL next_charge_on means "no scheduled charge"
// (grants, free tier, canceled) and is represented as *ChargeDate(nil) by callers,
// never as a zero ChargeDate standing in for an epoch.
func (c ChargeDate) IsZero() bool { return c.y == 0 && c.m == 0 && c.d == 0 }

// String returns the canonical "YYYY-MM-DD". The zero value returns "" rather than
// a plausible-looking "0000-01-01", so a missing date can never be mistaken for a
// real one in a log line.
func (c ChargeDate) String() string {
	if c.IsZero() {
		return ""
	}
	return fmt.Sprintf("%04d-%02d-%02d", c.y, int(c.m), c.d)
}

// DueAt resolves this date to the instant a charge scheduled on it stops being
// "not yet" and starts being "late": the END of the day, in UTC.
//
// Why UTC and not a billing timezone: every defensible resolution of "which instant
// is the end of day D" differs by at most ~14 hours, and RenewalGracePeriod is 36.
// The choice therefore cannot change any behaviour that depends on it — so take the
// anchor-free one, and say so here rather than leaving a reader to wonder.
//
// Why not the site timezone: billing is org-scoped and an org has many sites; a site
// timezone is per-site AND mutable, so re-anchoring billing history on a settings
// change is precisely the daily_stats landmine (07-08-2026: a timezone change
// silently re-bucketed 45 of 98 days of frozen rows).
func (c ChargeDate) DueAt() time.Time {
	if c.IsZero() {
		return time.Time{}
	}
	return time.Date(c.y, c.m, c.d, 23, 59, 59, 999_999_999, time.UTC)
}

// StartOfDayUTC resolves this date to the instant a period BEGINS: the start of the
// day, in UTC.
//
// This is a different question from DueAt and the distinction is load-bearing: a
// deadline pins when lateness starts, a boundary pins where a period begins. An
// invoice whose service period ran to the last nanosecond of a day would print an
// end date one day later than the day it means.
func (c ChargeDate) StartOfDayUTC() time.Time {
	if c.IsZero() {
		return time.Time{}
	}
	return time.Date(c.y, c.m, c.d, 0, 0, 0, 0, time.UTC)
}

// IsOverdueAt reports whether a charge scheduled on this date is late as of now,
// once the given grace period has elapsed. The single definition of "overdue" in
// the codebase.
//
// grace is a parameter rather than a constant because this package is the shared
// VOCABULARY, deliberately free of policy — how long we wait before calling a
// renewal late is a billing decision and lives with the other billing decisions in
// internal/billing (RenewalGracePeriod).
func (c ChargeDate) IsOverdueAt(now time.Time, grace time.Duration) bool {
	if c.IsZero() {
		return false
	}
	return now.After(c.DueAt().Add(grace))
}

// Equal compares two calendar dates.
func (c ChargeDate) Equal(o ChargeDate) bool { return c == o }

// MarshalJSON emits the canonical date string, so the value reaches the browser as
// "2026-09-15" and not as an instant. This is what removes the client-side half of
// the defect: with no time component there is no `new Date(...)` round-trip to get
// wrong, and the weekday can be computed from the calendar date itself.
func (c ChargeDate) MarshalJSON() ([]byte, error) {
	if c.IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(c.String())
}

// UnmarshalJSON accepts the canonical date string or null.
func (c *ChargeDate) UnmarshalJSON(b []byte) error {
	var s *string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("charge date: %w", err)
	}
	if s == nil || *s == "" {
		*c = ChargeDate{}
		return nil
	}
	parsed, err := ParseChargeDate(*s)
	if err != nil {
		return err
	}
	*c = parsed
	return nil
}

// Scan reads a Postgres DATE. lib/pq hands back a time.Time at midnight UTC.
func (c *ChargeDate) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*c = ChargeDate{}
		return nil
	case time.Time:
		*c = ChargeDateFromTime(v)
		return nil
	case []byte:
		parsed, err := ParseChargeDate(string(v))
		if err != nil {
			return err
		}
		*c = parsed
		return nil
	case string:
		parsed, err := ParseChargeDate(v)
		if err != nil {
			return err
		}
		*c = parsed
		return nil
	default:
		return fmt.Errorf("charge date: cannot scan %T", src)
	}
}

// Value writes a Postgres DATE as its canonical string. The zero value writes NULL,
// so "no scheduled charge" stays NULL in the column rather than becoming a sentinel
// epoch that every consumer then has to remember to special-case.
func (c ChargeDate) Value() (driver.Value, error) {
	if c.IsZero() {
		return nil, nil
	}
	return c.String(), nil
}
