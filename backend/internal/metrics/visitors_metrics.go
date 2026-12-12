package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// VisitorStateClosedDays counts the closed site-local days a Visitors read on per-day state
// (CH_READ_VISITORS, internal/database/visitors_state.go) served from ds_visit
// (source="state") or had to read raw from pulse.events (source="raw": never built, built while
// the day was open, a timezone or DefHash change not rebuilt yet, or older than the builder's
// backfill horizon). Raw is correct, only dearer: on the largest site one raw day costs what the
// whole 30-day read costs from state. A raw share that does not fall back to ~0 a few minutes after
// a deploy that moves DefHash is the builder falling behind, or a range reaching past
// DAYSTATE_BACKFILL_DAYS. Both cells are warmed below, so a first raw day is a 0→1 step.
var VisitorStateClosedDays = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_visitors_state_closed_days_total",
	Help: "Closed site-local days a Visitors read on per-day state served from state or read raw, cumulative",
}, []string{"source"})

func init() {
	for _, s := range []string{"state", "raw"} {
		VisitorStateClosedDays.WithLabelValues(s).Add(0)
	}
}
