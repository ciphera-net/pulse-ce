package database

import "time"

// civilDay is t's calendar day as UTC midnight: a date column comes back at midnight in some zone, an instant is
// read in UTC by its caller first.
func civilDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}
