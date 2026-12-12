package jobs

import "time"

// mustTime parses an RFC 3339 time for a test, and panics on a bad one.
func mustTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}
