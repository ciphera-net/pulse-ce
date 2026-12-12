package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The edge spool's replay (internal/spool, PUL-87): what a bunny.net standby kept while the origin was unreachable,
// fed back into ingest. Every replica lists the spool on every tick (the gauges below), and one replica at a time
// replays it (the counters).
var (
	// SpoolReplayConfigured is 1 when this process has the spool's storage zone and signing key and runs the replay,
	// 0 when they are unset (the replay is then off, and a spool would fill with nothing draining it).
	SpoolReplayConfigured = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_spool_replay_configured",
		Help: "1 when the edge spool replay is configured and running in this process, else 0",
	})
	// SpoolStorageUp is 1 when the last listing of the spool's storage zone succeeded: a 0 that lasts means a future
	// outage's events would be kept by the standby and never replayed (a rotated password, a deleted zone).
	SpoolStorageUp = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_spool_storage_up",
		Help: "1 when the last listing of the edge spool's storage zone succeeded, else 0",
	})
	// SpoolPending is how many objects the spool held at the last listing.
	SpoolPending = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_spool_pending_objects",
		Help: "Objects in the edge spool at the last listing",
	})
	// SpoolOldestAge is the age of the oldest object at the last listing, 0 when the spool is empty.
	SpoolOldestAge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_spool_oldest_object_age_seconds",
		Help: "Age in seconds of the oldest object in the edge spool at the last listing (0 when empty)",
	})
	// SpoolReplayObjects counts objects by kind (event, engagement, or none when unreadable) and outcome: stored,
	// refused, expired, bad, coalesced, retry, read_error, delete_error.
	SpoolReplayObjects = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_spool_replay_objects_total",
		Help: "Edge spool objects handled by the replay, by kind and outcome",
	}, []string{"kind", "outcome"})
	// SpoolReplayPasses counts ticks by outcome: ran, lock_held, skipped_disabled, error, lock_error.
	SpoolReplayPasses = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_spool_replay_passes_total",
		Help: "Edge spool replay ticks by outcome: ran, lock_held, skipped_disabled, error, lock_error",
	}, []string{"outcome"})
	// SpoolReplayLastTick is stamped at the end of every tick, skipped ones included: the job is alive.
	SpoolReplayLastTick = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_spool_replay_last_tick_timestamp_seconds",
		Help: "Unix time of the end of the last edge spool replay tick (a skipped tick included)",
	})
)

func init() {
	// * Pre-warmed: a cell born on its first increment is invisible to increase().
	for _, kind := range []string{"event", "engagement", "none"} {
		for _, outcome := range []string{"stored", "refused", "expired", "bad", "coalesced", "retry", "read_error", "delete_error"} {
			SpoolReplayObjects.WithLabelValues(kind, outcome)
		}
	}
	for _, outcome := range []string{"ran", "lock_held", "skipped_disabled", "error", "lock_error"} {
		SpoolReplayPasses.WithLabelValues(outcome)
	}
}
