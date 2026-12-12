package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// WordPressConnectTotal counts the answers of the WordPress plugin's "Connect to Pulse" surface (internal/api
// wordpress_connect.go; an internal note §2.15), by step and outcome.
//
// 🔴 Two labels and no other (review S11): no host, no site, no team, no plugin version, no token. Every cell the
// handlers can write is in WordPressConnectOutcomes and is warmed at zero, so increase() sees the first of each.
var WordPressConnectTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_wordpress_connect_total",
	Help: "Answers of the WordPress plugin's Connect to Pulse routes, by step (authorize|preview|read|approve|cancel|token|status|revoke) and outcome",
}, []string{"step", "outcome"})

// WordPressConnectOutcomes is every (step, outcome) the surface writes. rate_limited is the step's own limit;
// rate_limited_malformed and rate_limited_unknown are the per-address limits a refused call spends when Pulse does
// not recognise its credential: token_malformed (no code parses), token_unknown (a well-formed code Pulse does not
// hold) and status_unknown (a token that does not parse or names no live connection).
var WordPressConnectOutcomes = map[string][]string{
	"authorize": {"ok", "not_public", "invalid", "paused", "rate_limited", "unavailable"},
	"preview":   {"ok", "request_expired", "rate_limited", "unavailable"},
	"read": {"new", "yours", "limit", "taken", "pending_deletion", "no_permission", "not_public", "no_team",
		"not_available", "request_expired", "unavailable"},
	"approve": {"created", "ok", "outcome_changed", "invalid_request", "no_permission", "not_available",
		"request_expired", "unavailable"},
	"cancel": {"ok", "request_expired", "rate_limited", "unavailable"},
	"token": {"ok", "invalid_request", "unsupported_grant_type", "invalid_grant", "code_used", "rate_limited",
		"rate_limited_malformed", "rate_limited_unknown", "unavailable"},
	"status": {"ok", "invalid_request", "invalid_token", "rate_limited", "rate_limited_unknown", "unavailable"},
	"revoke": {"ok", "noop", "invalid_request", "rate_limited", "unavailable"},
}

func init() {
	for step, outcomes := range WordPressConnectOutcomes {
		for _, o := range outcomes {
			WordPressConnectTotal.WithLabelValues(step, o).Add(0)
		}
	}
}
