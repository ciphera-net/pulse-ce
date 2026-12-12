package daystatebuilder

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
)

// siteEventsLockWait bounds how long one build waits for an exclusive holder of the site's events lock
// (a site reset's first phase, a page-rule rewrite window, a retention or whole-site delete: seconds
// each). Past it the build fails like any other build failure and the next sweep tries again; the
// builder is single-threaded, so a long wait would hold every other site back. A var for the test.
var siteEventsLockWait = 30 * time.Second

// buildChunk is the ONLY way the loop builds (the sweep and the collector's re-home): BuildChunk under
// the site's events lock in shared mode (database.WithSiteEventsLockShared, Phase 4 §4A.13).
//
// WHY. A site reset deletes the site's per-day state pointers and then its events, holding the same
// lock exclusively. A build in flight across those two steps would have read the pre-reset events and
// would write its state, pointer last, after the reset deleted the pointers: readers would then serve
// the pre-reset numbers from it with nothing marking them stale. In shared mode builds of different
// sites (and of one site) never wait for each other; a reset waits for the build in flight, and no build
// of the site starts while the reset runs. Before the ingest cut nothing takes the lock exclusively.
// TestEveryLoopBuildRunsUnderTheSiteEventsLock fails if a build is added that does not come through here.
func (l *Loop) buildChunk(ctx context.Context, in daystate.BuildChunkInput) (res daystate.BuildChunkResult, err error) {
	err = database.WithSiteEventsLockShared(ctx, l.pg(), in.SiteID, siteEventsLockWait, func(ctx context.Context) error {
		res, err = l.Builder.BuildChunk(ctx, in)
		return err
	})
	return res, err
}
