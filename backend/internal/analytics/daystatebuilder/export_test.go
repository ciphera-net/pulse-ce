package daystatebuilder

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// BuildChunkLocked is the loop's own build path (buildChunk), for the lock test.
func (l *Loop) BuildChunkLocked(ctx context.Context, in daystate.BuildChunkInput) (daystate.BuildChunkResult, error) {
	return l.buildChunk(ctx, in)
}

// SetSiteEventsLockWait bounds a build's wait for the site's events lock, until restore.
func SetSiteEventsLockWait(d time.Duration) (restore func()) {
	prev := siteEventsLockWait
	siteEventsLockWait = d
	return func() { siteEventsLockWait = prev }
}

// OrphanPassTimeout is the deadline GCPass gives the orphan pass, for the pulse_daystate identity test.
const OrphanPassTimeout = orphanPassTimeout
