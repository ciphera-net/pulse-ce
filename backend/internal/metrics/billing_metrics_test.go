package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// TestBillingMetricsRegistered asserts every billing metric registered with the
// default registry without a duplicate-registration panic. promauto panics at
// package init if two metrics share a name; simply importing the package (which
// happens by running this test) exercises that path, and here we additionally
// confirm each metric is usable.
func TestBillingMetricsRegistered(t *testing.T) {
	// Touch each metric so a nil/unregistered var would surface immediately.
	BillingWorkerLastSuccess.WithLabelValues("lifecycle").Set(0)
	BillingWorkerRuns.WithLabelValues("lifecycle", "success").Inc()
	BillingWorkerPanics.WithLabelValues("lifecycle").Inc()
	BillingWebhookEvents.WithLabelValues("payment.paid", "completed").Inc()
	BillingPayments.WithLabelValues("first", "paid").Inc()
	BillingPaymentAmountCents.WithLabelValues("first").Add(1000)
	BillingRefunds.WithLabelValues("refund_in", "pulse").Inc()
	BillingChargebacks.Inc()
	BillingOdooSyncBacklog.WithLabelValues("pending").Set(0)
	BillingOdooSyncOldestAge.Set(0)
	MollieBalanceSyncBacklog.WithLabelValues("pending").Set(0)
	MollieBalanceSyncOldestAge.Set(0)
	BillingSubscriptions.WithLabelValues("active").Set(0)
	BillingSubscriptionsRenewalOverdue.Set(0)
	BillingAlertEmails.WithLabelValues("payment_failed", "sent").Inc()
}

// TestBillingWorkerHeartbeat confirms the helper stamps the last-success gauge
// with a current (non-zero) timestamp for the named worker.
func TestBillingWorkerHeartbeat(t *testing.T) {
	BillingWorkerHeartbeat("odoo_sync")

	g, err := BillingWorkerLastSuccess.GetMetricWithLabelValues("odoo_sync")
	if err != nil {
		t.Fatalf("GetMetricWithLabelValues: %v", err)
	}
	m := &dto.Metric{}
	if err := g.(prometheus.Metric).Write(m); err != nil {
		t.Fatalf("write metric: %v", err)
	}
	if m.GetGauge().GetValue() <= 0 {
		t.Fatalf("heartbeat should set a positive unix timestamp, got %v", m.GetGauge().GetValue())
	}
}

// TestBillingRenewalRetryCellsWarmed: every outcome of pulse_billing_renewal_retries_total (migration 308) exists at 0
// from process start, so a rule on increase() of error or given_up sees the first one. Written out longhand from the
// outcomes the renewal tries record (internal/jobs/billing_renewal_retry.go and the payment webhook), not ranged over
// BillingRenewalRetryOutcomes: a test that reads the list it tests passes when an entry is deleted.
//
// MUTATION CHECK: drop an outcome from BillingRenewalRetryOutcomes, and its cell is reported missing.
func TestBillingRenewalRetryCellsWarmed(t *testing.T) {
	want := []string{"scheduled", "mollie_retries", "taken_over", "mollie_gave_up", "charged", "paid", "given_up", "no_mandate", "deferred",
		"stopped", "webhook_missed", "error"}
	got, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	present := map[string]bool{}
	for _, mf := range got {
		if mf.GetName() != "pulse_billing_renewal_retries_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "outcome" {
					present[lp.GetValue()] = true
				}
			}
		}
	}
	for _, o := range want {
		if !present[o] {
			t.Errorf("pulse_billing_renewal_retries_total{outcome=%q} is not warmed", o)
		}
	}
}

// TestBillingPayNowCellsWarmed: every outcome of pulse_billing_pay_now_total (migration 321) exists at 0 from process
// start, so a rule on increase() of error or webhook_missed sees the first one. Written out longhand, not ranged over
// BillingPayNowOutcomes: a test that reads the list it tests passes when an entry is deleted.
//
// MUTATION CHECK: drop an outcome from BillingPayNowOutcomes, and its cell is reported missing.
func TestBillingPayNowCellsWarmed(t *testing.T) {
	want := []string{"paid", "failed", "processing", "checkout", "refused", "error", "webhook_missed"}
	got, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	present := map[string]bool{}
	for _, mf := range got {
		if mf.GetName() != "pulse_billing_pay_now_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "outcome" {
					present[lp.GetValue()] = true
				}
			}
		}
	}
	for _, o := range want {
		if !present[o] {
			t.Errorf("pulse_billing_pay_now_total{outcome=%q} is not warmed", o)
		}
	}
}
