package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// PUL-21 step 2 (an internal note §6): how
// each lookup of other people's avatar seeds was answered.
//
//   - ok:    id-backend answered; the copies in Redis now mirror it.
//   - stale: id-backend failed; Redis's last good copies were served.
//   - miss:  id-backend failed and no copy existed; those people are drawn
//     from their user id (their default avatar) until it recovers.
//
// A sustained stale/miss rate means people are being drawn with an old or
// default avatar. Nothing breaks — a members list never fails because of this
// — which is exactly why it is counted rather than left silent.
var AvatarSeedLookupTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_avatar_seed_lookup_total",
	Help: "Lookups of other people's avatar seeds by outcome (ok|stale|miss)",
}, []string{"outcome"})

func init() {
	// Warmed at zero, so increase() sees the first stale or miss.
	for _, o := range []string{"ok", "stale", "miss"} {
		AvatarSeedLookupTotal.WithLabelValues(o).Add(0)
	}
}
