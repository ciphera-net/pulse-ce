package chjourneys

import (
	"context"
	"time"
)

// Test seams for the external test package (compiled into tests only).

// SetBeforePointerHook makes s run f between a write's data rows and its pointer.
func SetBeforePointerHook(s *Store, f func()) { s.beforePointer = f }

// SetBeforeDeleteHook makes s run f before each table's delete; an error fails that delete.
func SetBeforeDeleteHook(s *Store, f func(table string) error) { s.beforeDelete = f }

// SetMaxWriteAge overrides how long a write may run before WriteDayRows refuses to publish it.
func SetMaxWriteAge(s *Store, d time.Duration) { s.maxWriteAge = d }

// WriteBatchRows exposes the insert batch size to the guard test.
const WriteBatchRows = writeBatchRows

// WriteDayRowsAtVersion writes r with its pointer stamped version AS GIVEN — a write from a replica
// whose clock is ahead (or behind) — which WriteDayRows itself never does.
func WriteDayRowsAtVersion(ctx context.Context, s *Store, r DayRows, version uint64) (uint64, error) {
	return s.writeDayRows(ctx, r, version)
}
