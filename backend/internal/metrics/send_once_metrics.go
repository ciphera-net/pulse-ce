package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// SendOnceOutcomes is every value pulse_ingest_send_once_total's `outcome` takes
// (internal/sendonce, tracker 1.10.0):
//
//   - first: an event's key was claimed; the event goes on to be stored (or dropped as before).
//   - repeat: the key was already claimed, so this send is a retry of an event that was answered;
//     it gets the same answer and nothing is stored. This is the number of duplicates removed.
//   - error: the claim could not be written; the event is stored anyway (fail open).
//   - aborted: the request ended before the claim's write did (the client left).
//   - released: a claim was given back by an exit that kept nothing (429, 503, 500).
//   - release_error: a claim could not be given back; that event's own retries are then answered
//     as repeats until the claim expires, so the event is lost. Worth an alert if it ever moves.
var SendOnceOutcomes = []string{"first", "repeat", "error", "aborted", "released", "release_error"}

// SendOnce counts the ingest handler's idempotency-key claims, by outcome.
var SendOnce = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_send_once_total",
	Help: "Ingest idempotency-key claims by outcome; repeat counts retried sends answered without storing them, release_error claims that could not be given back",
}, []string{"outcome"})

func init() {
	// * Every cell warmed at zero, as identity_metrics.go explains: a series that first appears
	// * on the day something goes wrong reads as "never happened" before it.
	for _, o := range SendOnceOutcomes {
		SendOnce.WithLabelValues(o).Add(0)
	}
}
