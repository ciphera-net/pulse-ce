package chdash

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// TestRegisterPoolMetricsExportsEachPool (PUL-96): two clients register their pools in one registry under their own
// names, each family carries the pool label, the bound is the client's MaxOpenConns, and a name registered twice is
// refused rather than silently merged.
//
// Mutation: export MaxIdleClosed (or anything but MaxOpenConnections) as the bound, or drop the pool label, and this
// fails.
func TestRegisterPoolMetricsExportsEachPool(t *testing.T) {
	open := func(maxOpen int) *Client {
		c := Open(Config{
			Addr: []string{closedLocalAddr(t)}, Database: "default",
			MaxOpenConns: maxOpen, MaxIdleConns: maxOpen, ConnMaxLifetime: time.Minute, DialTimeout: time.Second,
		})
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	reg := prometheus.NewRegistry()
	if err := open(4).RegisterPoolMetrics(reg, "customer"); err != nil {
		t.Fatal(err)
	}
	if err := open(2).RegisterPoolMetrics(reg, "jobs"); err != nil {
		t.Fatal(err)
	}
	if err := open(1).RegisterPoolMetrics(reg, "jobs"); err == nil {
		t.Fatal("a pool name registered twice was accepted")
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*dto.MetricFamily{}
	for _, f := range families {
		byName[f.GetName()] = f
	}
	for _, name := range []string{"pulse_chdash_pool_max_open", "pulse_chdash_pool_in_use", "pulse_chdash_pool_waits_total", "pulse_chdash_pool_wait_seconds_total"} {
		f := byName[name]
		if f == nil || len(f.GetMetric()) != 2 {
			t.Fatalf("%s: %v, want one series per pool (2)", name, f)
		}
	}
	bound := map[string]float64{}
	for _, m := range byName["pulse_chdash_pool_max_open"].GetMetric() {
		for _, l := range m.GetLabel() {
			if l.GetName() == "pool" {
				bound[l.GetValue()] = m.GetGauge().GetValue()
			}
		}
	}
	if bound["customer"] != 4 || bound["jobs"] != 2 {
		t.Fatalf("pool bounds = %v, want customer 4 and jobs 2 (each client's MaxOpenConns)", bound)
	}
}
