package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// DemoResponseCache counts the demo site's public answers by where they came from (PUL-97, internal/api's
// demo_response_cache.go): hit (served from the pod's cache), miss (computed and offered to the cache), waited (served
// the answer another request was computing) and uncached (waited, found nothing kept, computed alone). hit + waited
// over all four is the share of demo requests that cost no read.
var DemoResponseCache = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_demo_response_cache_total",
	Help: "The demo site's public answers by outcome: hit, miss, waited, uncached",
}, []string{"outcome"})

func init() {
	// Every cell exists from boot, so rate() and any alert on it see a series before its first increment
	// (warming_test.go has the history).
	for _, outcome := range []string{"hit", "miss", "waited", "uncached"} {
		DemoResponseCache.WithLabelValues(outcome).Add(0)
	}
}
