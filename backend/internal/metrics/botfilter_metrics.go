package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The bot filter's end-of-visit loop (internal/botfiltersettle). Design:
// an internal note

// BotfilterSettleRuns counts loop ticks by outcome: ok, error, other_replica (the lease was held by
// another replica, which ran the pass), lock_error (the lease could not be checked, nothing ran).
var BotfilterSettleRuns = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_botfilter_settle_runs_total",
	Help: "Bot filter end-of-visit loop ticks, by outcome",
}, []string{"outcome"})

// BotfilterSettleLastSuccess is the Unix time of the last pass that completed on this pod. While it
// is stale, bots are counted: BotfilterSettleStalled reads the max over pods.
var BotfilterSettleLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_botfilter_settle_last_success_timestamp_seconds",
	Help: "Unix time of the last completed bot filter end-of-visit pass on this pod",
})

// BotfilterHoldsWritten counts holds the loop wrote, by rule, and releases (rule="released").
var BotfilterHoldsWritten = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_botfilter_holds_written_total",
	Help: "Visits the bot filter's end-of-visit rules held, by rule (released = a hold taken back)",
}, []string{"rule"})

// BotfilterFiltered counts what the bot filter filtered, by stage (ingest: a request dropped before it
// was stored) and rule. The end-of-visit stage is BotfilterHoldsWritten.
var BotfilterFiltered = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_botfilter_filtered_total",
	Help: "Requests the bot filter filtered, by stage and rule",
}, []string{"stage", "rule"})

// BotfilterListAge is the age in seconds of a bot filter list (network: the datacenter ranges), from
// its build time, set when the list is loaded and refreshed on every reload check.
var BotfilterListAge = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_botfilter_list_age_seconds",
	Help: "Age of the bot filter's lists, from their build time",
}, []string{"list"})
