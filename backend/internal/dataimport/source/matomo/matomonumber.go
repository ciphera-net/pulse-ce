package matomo

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

// matomoNumber is a count as Matomo's Reporting API writes it — a JSON number in some reports and a
// JSON string of digits in others, for the SAME field name, and mixed inside one row: an
// Actions.getEntryPageUrls row carries `"entry_nb_uniq_visitors": 2` beside `"entry_nb_visits": "2"`
// (measured on both real captures, 27-09-2026; Matomo documents neither). Every count the adapter
// reads decodes through it, never through a bare int.
//
// 🔴 ONLY A NON-NEGATIVE WHOLE NUMBER DECODES. A fraction, an exponent, a sign, an empty string, a
// null in a field that is not a pointer, or anything past int64 is a decode error, which fails the
// step and is retried like any transient error. It is never coerced to 0: a count that silently read
// as zero would be a fabricated day. A field that may be ABSENT (entry_nb_visits on a page that was
// no visit's entry) is a *matomoNumber, so absent and zero stay different things.
type matomoNumber int64

// UnmarshalJSON accepts 12 or "12".
func (n *matomoNumber) UnmarshalJSON(b []byte) error {
	raw := bytes.TrimSpace(b)
	if len(raw) >= 2 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("matomo: a count is not a string of digits: %w", err)
		}
		raw = []byte(s)
	}
	if len(raw) == 0 {
		return fmt.Errorf("matomo: a count is empty")
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return fmt.Errorf("matomo: %q is not a whole count", truncateForError(raw))
		}
	}
	v, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return fmt.Errorf("matomo: %q is not a count Pulse can store: %w", truncateForError(raw), err)
	}
	*n = matomoNumber(v)
	return nil
}

// int64 is the count, for a pointer that may be nil: nil reads as 0 only where the caller decided
// absence means zero.
func (n *matomoNumber) int64() int64 {
	if n == nil {
		return 0
	}
	return int64(*n)
}

// truncateForError keeps an error naming a bad value short: the value came from a server the customer
// runs, and it lands in a log line.
func truncateForError(b []byte) string {
	const max = 32
	if len(b) > max {
		return string(b[:max]) + "…"
	}
	return string(b)
}
