package eventstore

import "time"

// SetClock pins the clock a Store stamps rewrite versions and dirty-marker lsns with.
func SetClock(s *Store, now func() time.Time) { s.now = now }

// MarkerSkew is the skew every dirty marker's lsn carries.
func MarkerSkew() time.Duration { return defaultMarkerSkew }

// SetMaxWindowRows bounds the rewrite's windows (tests force many windows over a small fixture).
func SetMaxWindowRows(s *Store, n uint64) { s.maxWindowRows = n }

// DefaultMaxWindowRows is the rewrite's production window bound.
const DefaultMaxWindowRows = defaultMaxWindowRows
