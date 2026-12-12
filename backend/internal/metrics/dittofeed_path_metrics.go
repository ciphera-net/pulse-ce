package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The path every email takes through Dittofeed (plan an internal note,
// "Phase 5 step 2 and Waves 2–3: the build"): the outbox to Dittofeed, the messages routed through it, and the
// latency probe whose p95 is the ruled 30-second budget.
var (
	// MessagesRouted: where the chokepoint sent each message of a type that HAS a wave. `iris` is today's direct
	// path (its wave not released, or the bypass engaged); `dittofeed` a message stored and handed to Dittofeed (one
	// journey run); `repeat` a message already stored (a standing fact its notifier produces again each pass), which
	// starts nothing and sends nothing; `direct_after_route_failure` a routed message whose outbox write failed and
	// that was produced directly instead; `already_in_iris` a message whose dedup key Iris already held, so no journey
	// started for it (nothing to send). Until 09-11-2026 a repeat counted as `dittofeed`, so routed read higher than
	// what went to Dittofeed.
	MessagesRouted = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_messages_routed_total",
		Help: "Messages of moved types by route (iris|dittofeed|repeat|direct_after_route_failure|already_in_iris)",
	}, []string{"type", "route"})

	// DittofeedIrisLookups: the chokepoint asking Iris, before a message's first route, whether its dedup key is
	// already stored. `found` starts no journey; `not_found` and `error` route as before (an error is only ever the
	// old behaviour: a run whose produce Iris answers as a duplicate).
	DittofeedIrisLookups = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_dittofeed_iris_lookups_total",
		Help: "Iris dedup-key lookups before a message's first route, by outcome (found|not_found|error)",
	}, []string{"outcome"})

	// MessagesDelivered: what became of a routed message when it came back through the message path, or when the
	// safety net delivered it (`fallback`). Any `fallback` means Dittofeed did not hand a message back in time.
	MessagesDelivered = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_messages_delivered_total",
		Help: "Routed messages by outcome (produced|skipped|fallback|duplicate|failed)",
	}, []string{"type", "outcome"})

	// MessagesUndelivered / MessagesUndeliveredOldestAge: routed messages nothing has delivered yet.
	MessagesUndelivered = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_messages_undelivered",
		Help: "Messages routed through Dittofeed and not yet delivered",
	})
	MessagesUndeliveredOldestAge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_messages_undelivered_oldest_age_seconds",
		Help: "Age of the oldest routed message not yet delivered (0 when none)",
	})

	// DittofeedOutbox*: the first hop's no-loss claim, observable. The age gauge alerts; dead letters are producer
	// bugs a human reads.
	DittofeedOutboxDepth = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_dittofeed_outbox_depth",
		Help: "Events waiting to reach Dittofeed (dead letters excluded)",
	})
	DittofeedOutboxOldestAge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_dittofeed_outbox_oldest_age_seconds",
		Help: "Age of the oldest event waiting to reach Dittofeed (0 when none)",
	})
	DittofeedOutboxDeadLetters = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_dittofeed_outbox_dead_letters",
		Help: "Events Dittofeed refused for good (a 4xx), parked for a human",
	})
	DittofeedOutboxSends = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_dittofeed_outbox_sends_total",
		Help: "Outbox batches by outcome (ok|deferred|dead_lettered)",
	}, []string{"outcome"})

	// MessagesE2E: the probe, from the event's instant to its arrival back at the message path. The ruled budget is
	// 30 s p95 (05-11-2026).
	MessagesE2E = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_messages_e2e_seconds",
		Help:    "Latency probe: event instant to its arrival back at the message path, through the outbox and Dittofeed",
		Buckets: []float64{0.5, 1, 2, 3, 5, 7.5, 10, 15, 20, 30, 45, 60, 120, 300, 600},
	})
	MessagesProbesSent = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_messages_probes_sent_total",
		Help: "Latency probes written to the Dittofeed outbox",
	})
)
