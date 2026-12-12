package features

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// BetaFeaturesField is the custom context field a beta's opt-in strategy constrains on:
// `betaFeatures IN [true]` opens the beta to every team that switched beta features on in
// Settings → Team → Beta (ruling 02-11-2026: a beta is on from day one for the Ciphera team
// and for those teams; an internal note). It must exist
// in Unleash under exactly this name, as OrgIDField does.
const BetaFeaturesField = "betaFeatures"

// OptIns is the set of teams that switched beta features on. The truth is
// organizations.beta_features_enabled in Postgres; this is the copy each replica keeps, so a flag
// check stays a map lookup with no query. Run refreshes it on the cadence of the Unleash rules, and
// Set applies a change at once on the replica that made it, so that replica's next /me already
// follows; the other replica follows when OptInBus announces the change (Kick), or at its next
// refresh when the announcement is lost.
//
// The zero value is an empty set, ready to use. A nil *OptIns is an empty set too (tools and tests
// that never opt anyone in).
type OptIns struct {
	set atomic.Pointer[map[string]struct{}]

	kickOnce sync.Once
	kick     chan struct{}
}

// kicks is the channel Kick fills and Run drains. One slot: any number of kicks while a read runs
// add up to one more read after it.
func (o *OptIns) kicks() chan struct{} {
	o.kickOnce.Do(func() { o.kick = make(chan struct{}, 1) })
	return o.kick
}

// Kick asks Run to read the set again now instead of at the next tick, because a replica changed
// a team's switch (OptInBus). It never blocks. Reads stay one at a time on Run's goroutine, so a
// read that started before the change was committed is always followed by one that started after
// it, and the later answer is the one kept.
func (o *OptIns) Kick() {
	if o == nil {
		return
	}
	select {
	case o.kicks() <- struct{}{}:
	default:
	}
}

// Has reports whether the team switched beta features on.
func (o *OptIns) Has(orgID string) bool {
	if o == nil || orgID == "" {
		return false
	}
	m := o.set.Load()
	if m == nil {
		return false
	}
	_, ok := (*m)[orgID]
	return ok
}

// Set records one team's switch at once, without waiting for the next refresh. Copy on write, so a
// reader never sees a half-built map.
//
// A refresh whose read started before the team's write committed can still swap in a set without
// it; the next refresh, at most one interval later, brings it back.
func (o *OptIns) Set(orgID string, on bool) {
	if o == nil || orgID == "" {
		return
	}
	for {
		old := o.set.Load()
		next := make(map[string]struct{})
		if old != nil {
			for id := range *old {
				next[id] = struct{}{}
			}
		}
		if on {
			next[orgID] = struct{}{}
		} else {
			delete(next, orgID)
		}
		if o.set.CompareAndSwap(old, &next) {
			metrics.FeatureBetaTeams.Set(float64(len(next)))
			return
		}
	}
}

// replace swaps in the set as the database has it.
func (o *OptIns) replace(ids []string) {
	next := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		next[id] = struct{}{}
	}
	o.set.Store(&next)
	metrics.FeatureBetaTeams.Set(float64(len(next)))
}

// Run reads the set at once, then every `every` and on every Kick, until ctx ends. A failed read
// keeps the set it has and is counted (pulse_feature_beta_refresh_errors_total): a database blip
// must not close every opted-in team's betas until it passes, and the next read heals it.
func (o *OptIns) Run(ctx context.Context, load func(context.Context) ([]string, error), every time.Duration) {
	refresh := func() {
		ids, err := load(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			metrics.FeatureBetaRefreshErrorsTotal.Inc()
			slog.Warn("features: could not read the teams that switched beta features on; keeping the last set", "error", err)
			return
		}
		o.replace(ids)
	}
	refresh()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			refresh()
		case <-o.kicks():
			refresh()
		}
	}
}
