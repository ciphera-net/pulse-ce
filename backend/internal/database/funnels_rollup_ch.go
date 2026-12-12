package database

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ─── funnel_daily: the rollup writer's day read, from either engine (PULSE-333 phase 2) ────────
//
// QueryFunnelDayStatsTx is the funnels rollup writer's (internal/aggregator's writeOneFunnelDay)
// only read of raw Postgres `events` for funnel step matching. The LIVE funnel reads
// (funnelDayStatsRouted, above) already route this identical computation through ClickHouse under
// CHFunnelsSurface, with WaitForWatermark's ordinary FRESHNESS TOLERANCE — fine for an interactive
// card, which simply shows slightly-behind numbers while the CDC catches up.
//
// This writer cannot share that tolerant wait. WriteKindRollupForDay's conviction self-heal
// (rollups.go's finishRollupWrite) clears a day's dirty mark only when the write it just did
// reflects every commit up to the write's OWN readStart — exactly the property PULSE-333 phase 1
// established for page_daily (database.PageDailyCHArm's doc comment: "the writer's conviction
// self-heal trusts that its read holds every commit before readStart EXACTLY"). A tolerant wait
// would let the write clear dirty_since while still missing a conviction that landed inside the
// tolerance window, and nothing would ever re-mark it. So the writer gets its OWN surface
// (CHFunnelDailySurface / CH_READ_FUNNEL_DAILY) and its OWN arm, built from the SAME ClickHouse
// statement the live reads use (database.FunnelDayCHSQL, via chdash.FunnelDayStatsCH) but waiting
// EXACTLY (chdash's WaitForWatermarkExact) — chdash.Client.FunnelDayStatsCHExact /
// FunnelDailyCHArm.

// CHFunnelDailySurface is the CH_READ_<SURFACE> name the funnels rollup writer registers —
// CH_READ_FUNNEL_DAILY. Deliberately distinct from CHFunnelsSurface (CH_READ_FUNNELS), which
// gates the live funnel reads: the two can be flipped independently, and the writer's correctness
// requirement (exact watermark) is stricter than the live reads' (tolerant).
const CHFunnelDailySurface = "funnel_daily"

// FunnelDailyCHArm reads one site-local day's funnel step stats on ClickHouse, complete as of
// snapshotAt EXACTLY (no freshness tolerance) — installed at boot (SetFunnelDailyCHArm). steps is
// always the funnel's current, full step set and visits its own visits (Funnel.VisitFilters, nil for
// every visit); the writer never applies a page's filters (funnel_daily is built without them,
// QueryFunnelDayStatsTx's own contract), only what the funnel itself is.
type FunnelDailyCHArm func(ctx context.Context, siteID string, steps []FunnelStep, visits []DimensionFilter, dayStart, dayEnd, snapshotAt time.Time) (*FunnelDayRollup, error)

var (
	funnelDailyCHArmMu sync.RWMutex
	funnelDailyCHArm   FunnelDailyCHArm
)

// SetFunnelDailyCHArm installs the ClickHouse arm (cmd/server at boot). nil uninstalls.
func SetFunnelDailyCHArm(a FunnelDailyCHArm) {
	funnelDailyCHArmMu.Lock()
	funnelDailyCHArm = a
	funnelDailyCHArmMu.Unlock()
}

func currentFunnelDailyCHArm() FunnelDailyCHArm {
	funnelDailyCHArmMu.RLock()
	defer funnelDailyCHArmMu.RUnlock()
	return funnelDailyCHArm
}

var errFunnelDailyCHUnconfigured = errors.New("funnel_daily: no ClickHouse arm installed")
