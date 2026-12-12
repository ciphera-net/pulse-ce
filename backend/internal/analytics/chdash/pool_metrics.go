package chdash

import (
	"github.com/prometheus/client_golang/prometheus"
)

// RegisterPoolMetrics exports this client's connection pool under pool (PUL-96): its bound, the connections in use,
// and how often and how long a read waited for a free connection (database/sql's own counts, read at scrape time).
// cmd/server runs three pools on the pulse_dashboard user (customer requests, in-process jobs, Cerberus); a pool's
// waits are the measure of whether it is too small for what runs on it, and nothing else shows them: a read that
// waits for a connection only answers later.
func (c *Client) RegisterPoolMetrics(reg prometheus.Registerer, pool string) error {
	labels := prometheus.Labels{"pool": pool}
	collectors := []prometheus.Collector{
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name:        "pulse_chdash_pool_max_open",
			Help:        "The ClickHouse dashboard client's connection bound, by pool",
			ConstLabels: labels,
		}, func() float64 { return float64(c.db.Stats().MaxOpenConnections) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name:        "pulse_chdash_pool_in_use",
			Help:        "ClickHouse dashboard client connections in use, by pool",
			ConstLabels: labels,
		}, func() float64 { return float64(c.db.Stats().InUse) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name:        "pulse_chdash_pool_waits_total",
			Help:        "Reads that waited for a free ClickHouse dashboard connection, by pool",
			ConstLabels: labels,
		}, func() float64 { return float64(c.db.Stats().WaitCount) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name:        "pulse_chdash_pool_wait_seconds_total",
			Help:        "Seconds reads spent waiting for a free ClickHouse dashboard connection, by pool",
			ConstLabels: labels,
		}, func() float64 { return c.db.Stats().WaitDuration.Seconds() }),
	}
	for _, col := range collectors {
		if err := reg.Register(col); err != nil {
			return err
		}
	}
	return nil
}
