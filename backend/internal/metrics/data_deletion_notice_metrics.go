package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The data-deletion notice (internal/retentionnotice, 28-11-2026): the email 30 days before a site's oldest data is
// first deleted under its plan's period.
var (
	DataDeletionNoticeLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_data_deletion_notice_last_success_timestamp_seconds",
		Help: "Unix time of the last completed pass of the data-deletion notice",
	})

	// * outcome is produced (the notice was handed to the chokepoint; a repeat is the chokepoint's no-op), would_notify
	// * (due, on a pass that only reads: a kill switch engaged or not yet known), no_recipient (due, and nobody can
	// * export the site's data) or failed (a read or the produce failed; retried on the next pass).
	DataDeletionNoticeOutcomes = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_data_deletion_notice_total",
		Help: "Data-deletion notices by outcome",
	}, []string{"outcome"})
)

// DataDeletionNoticeOutcomeNames is every outcome label, warmed at start so each is a measured zero from the first scrape.
var DataDeletionNoticeOutcomeNames = []string{"produced", "would_notify", "no_recipient", "failed"}
