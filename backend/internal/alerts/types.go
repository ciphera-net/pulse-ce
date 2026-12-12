package alerts

import "github.com/ciphera/pulse-backend/internal/metrics"

// * Severity represents the urgency level of an alert.
type Severity int

const (
	Info     Severity = iota // Informational — no action required
	Warning                  // Noteworthy — may need attention soon
	Error                    // Something broke — action required
	Critical                 // System-level failure — immediate attention
)

// * String returns the human-readable severity label.
func (s Severity) String() string {
	switch s {
	case Info:
		return "INFO"
	case Warning:
		return "WARNING"
	case Error:
		return "ERROR"
	case Critical:
		return "CRITICAL"
	default:
		return "UNKNOWN"
	}
}

// * Color returns the hex color associated with each severity.
func (s Severity) Color() string {
	switch s {
	case Info:
		return "#3B82F6" // blue
	case Warning:
		return "#EAB308" // yellow
	case Error:
		return "#FD5E0F" // Pulse orange
	case Critical:
		return "#EF4444" // red
	default:
		return "#737373"
	}
}

// * Alert type constants identify what triggered the alert.
//
// ── 04-08-2026 CONSOLIDATION ─────────────────────────────────────────────────
// Eleven alert types were removed here and their protection moved to Prometheus
// rules or shown to already exist there. The audit with the full per-alert
// disposition table, the replacement expressions, and what detail each move
// costs is an internal note
//
// REMOVED — protection already existed elsewhere, verified before deletion:
//
//	server_started      → EndpointDown + ServiceDown + SksDeploymentNoReplicasAvailable
//	                      + SksWorkloadCrashLooping. This alone was 40 of the 43 alert
//	                      emails production sent in 18 days: one per pod start.
//	disk_usage_high     → DiskSpaceLow/Critical/DiskWillFillIn24Hours. It statfs'd "/"
//	                      from inside the container — the node overlay filesystem, i.e.
//	                      the same target the node rules watch, with one threshold
//	                      instead of three and no predictive rung.
//	ssl_cert_expiring   → SSLCertExpiringSoon (14d, blackbox-fed) for pulse.ciphera.net
//	                      and id.ciphera.net. It was also structurally broken: three
//	                      hosts shared one dedupe key and the healthy branch called
//	                      Resolve() unconditionally, so a genuinely expiring cert
//	                      produced one FIRED + one RESOLVED email every 6h forever and
//	                      the cooldown never engaged. Its third host, drop.ciphera.net,
//	                      has no DNS record at all — that service is long gone, so the
//	                      monitor had been dialling a dead name every 6h.
//	invoice_creation_failed → PulseBillingOdooSyncBacklogStuck, which has no attempt
//	                      threshold and so catches strictly more.
//
// MOVED — replaced by a Prometheus rule in workloads/prometheus/rules/pulse-app.yml:
//
//	event_buffer_overflow → PulseEventsDropped + PulseEventFlushRowFailures
//	refund_received       → PulseBillingRefundUnreconciled
//
// REMOVED — dead constants, never passed to Fire() anywhere. They cost 4 warmed
// series each in pulse_billing_alert_emails_total and made the alert surface look
// larger than it was:
//
//	payment_failed, new_signup, bunny_sync_recovered, gsc_sync_recovered,
//	uptime_monitor_recovered
//
// Still in-app and staying there — human work items (peppol_dispatch_required,
// mollie_fee_invoice_received, the OSS thresholds) and per-customer integration
// failures that carry a site ID a metric label cannot. See the audit §3.3.
// ─────────────────────────────────────────────────────────────────────────────
const (
	// Event pipeline.
	//
	// ⚠️ RENAMED 04-08-2026: this was `event_ingestion_stopped`, which is not what it
	// does. Its only fire site (internal/usagechecker) triggers when ONE ORGANIZATION
	// HITS 100% OF ITS PAGEVIEW CAP — a commercial event, not an ingestion outage. The
	// literal "ingestion stopped" condition is covered by PulsePipelineStalled in
	// workloads/prometheus/rules/pulse-app.yml, whose Grafana predecessor even recorded
	// that it "replaces the traffic-dependent Pulse Zero Events / Event Ingestion
	// Stopped pair". Anyone matching on the old name got these two exactly backwards.
	OrgPageviewCapReached = "org_pageview_cap_reached"

	// Install health — a connected site stopped sending events (fleet dark-site
	// early warning). Operator-facing ops alert, opt-in via INSTALL_HEALTH_ALERTS.
	InstallHealthStalled = "install_health_stalled"

	// BunnyCDN integration
	BunnySyncFailed    = "bunny_sync_failed"
	BunnyDecryptFailed = "bunny_decrypt_failed"

	// Google Search Console integration
	GSCSyncFailed   = "gsc_sync_failed"
	GSCTokenExpired = "gsc_token_expired"

	// Bing Webmaster Tools integration.
	//
	// BingAuthFailed is separate from BingSyncFailed because the two need different
	// humans. A sync failure is ours to look at; a rejected credential is the user's,
	// and the cause is specific — Bing issues ONE API key per ACCOUNT, so regenerating
	// it for another SEO tool silently breaks this connection. Collapsing them would
	// route a "paste your key again" message into an ops channel nobody can act on.
	BingSyncFailed    = "bing_sync_failed"
	BingAuthFailed    = "bing_auth_failed"
	BingDecryptFailed = "bing_decrypt_failed"
	// BingRowsSkipped: Bing sent some days with a date Pulse could not read; the rest were stored. Its own type, so its
	// 1h cooldown never suppresses a BingSyncFailed.
	BingRowsSkipped = "bing_rows_skipped"

	// Uptime monitoring. Stays in-app on a hard technical constraint, not preference:
	// pulse_uptime_status_transitions_total carries labels {from,to} and NOTHING ELSE,
	// so a Prometheus rule on it can report that some monitored site changed state but
	// never which one. Moving it would turn an actionable alert into an unactionable
	// number. Adding a site label would fix that and add unbounded cardinality, which
	// is presumably why it is not there.
	UptimeMonitorDown = "uptime_monitor_down"

	// Performance
	// * VALUE unchanged by the PageSpeed->Performance rename, but NOT for the reason
	// * first written here. That comment claimed Prometheus rules and Alertmanager
	// * routes match on this string and that renaming it would silently stop the alert
	// * routing. Checked: "pagespeed_check_failed" appears NOWHERE in Infra/. Every
	// * live consumer aggregates by outcome and never selects type —
	// *   alerts.yml:  increase(pulse_billing_alert_emails_total{job="pulse-backend",outcome="failed"}[15m]) > 0
	// *   Grafana:     sum by (outcome) (increase(pulse_billing_alert_emails_total[15m]))
	// *
	// * What this string actually is: the `type` LABEL VALUE on
	// * pulse_billing_alert_emails_total (see allAlertTypes below, which pre-warms the
	// * cells). So renaming it breaks no routing — it forks the series, leaving history
	// * under the old label value and new samples under the new one with nothing
	// * joining them. That is the whole cost, and it is why the value stays for now.
	// *
	// * ⚠️ Do not read this as a landmine. Renaming it is a cheap, deliberate act
	// * whenever someone wants it; the overstated version of this comment is exactly
	// * how a temporary compatibility shim becomes permanent.
	PerformanceCheckFailed = "pagespeed_check_failed"

	// Billing.
	//
	// BillingWebhookFailed now has ONE fire site, not two. The webhook-retry-exhausted
	// path was removed — PulseBillingWebhookFailures already covers it and fires on the
	// FIRST failure where the email waited for N attempts. What remains is the orphaned-
	// subscription path in billing_handlers.go: an upgrade rolled back after its Mollie
	// subscription was created, which the code itself describes as "state and money have
	// diverged silently". That one keeps its email because the email names the org and
	// the orphaned subscription ID, and PulseBillingStateDivergence — which now counts
	// it via pulse_billing_state_divergence_total — structurally cannot.
	BillingWebhookFailed = "billing_webhook_failed"
	NewSubscription      = "new_subscription"
	SubscriptionCanceled = "subscription_canceled"
	// Chargeback fires when Mollie reports a chargeback against a payment — the
	// subscription is force-canceled and entitlements drop to free; ops must
	// reconcile the disputed funds.
	Chargeback = "chargeback"
	// OSSThresholdApproaching fires when calendar-year cross-border EU B2C revenue
	// reaches 80% of the €10,000 OSS registration threshold — early warning that
	// the flat-BE-VAT simplification is nearing its legal limit.
	OSSThresholdApproaching = "oss_threshold_approaching"
	// OSSThresholdReached fires when that revenue reaches or exceeds €10,000 — the
	// point at which OSS registration + destination VAT rates become mandatory.
	OSSThresholdReached = "oss_threshold_reached"
	// MollieBalanceSyncFailed fires when a Mollie balance transaction fails to book
	// into the Odoo MOL1 bank journal for five consecutive attempts — the ledger
	// mirror is stuck and manual reconciliation may be required.
	MollieBalanceSyncFailed = "mollie_balance_sync_failed"
	// MollieJournalMissing fires (once per run) when the Odoo bank journal named by
	// ODOO_MOLLIE_JOURNAL_CODE cannot be found — a config problem that parks every
	// due balance transaction as pending until the journal exists.
	MollieJournalMissing = "mollie_journal_missing"
	// MollieFeeInvoiceReceived fires when a new Mollie monthly fee invoice has been
	// booked as a DRAFT vendor bill in Odoo — a human must validate its intra-EU
	// reverse-charge tax (grids 88/55/59) before posting.
	MollieFeeInvoiceReceived = "mollie_fee_invoice_received"
	// PeppolDispatchRequired fires after a domestic BE-B2B invoice syncs to Odoo —
	// the BE B2B e-invoicing mandate (in force 01-01-2026) requires dispatch via
	// Peppol, which is a one-click send from the Odoo invoice.
	PeppolDispatchRequired = "peppol_dispatch_required"

	// Database
	DBConnectionFailed = "db_connection_failed"

	// Infrastructure. disk_usage_high and ssl_cert_expiring were removed 04-08-2026 —
	// see the block comment above. PartitionCreationFailed deliberately stays alongside
	// PulsePartitionHeadroomLow: that rule's own description at alerts.yml:310 names this
	// email as its companion, because a transient creation failure that self-heals on the
	// next run fires this and never moves the headroom gauge.
	PartitionCreationFailed = "partition_creation_failed"
	PartitionDropFailed     = "partition_drop_failed"
	RetentionPurgeFailed    = "retention_purge_failed"
)

// allAlertTypes is every STATIC alert-type constant — the full domain of the
// pulse_billing_alert_emails_total{type} label. It is the single source of truth
// used to pre-warm that metric (see init below). Dynamic per-caller cooldown keys
// (Alert.DedupeKey, e.g. per-invoice Peppol) are deliberately NOT here: they never
// reach the metric label, only the cooldown map, so the label domain stays bounded.
// A new alert-type constant MUST be added here so its cells warm on first scrape.
var allAlertTypes = []string{
	OrgPageviewCapReached,
	InstallHealthStalled,
	BunnySyncFailed, BunnyDecryptFailed,
	GSCSyncFailed, GSCTokenExpired,
	BingSyncFailed, BingAuthFailed, BingDecryptFailed, BingRowsSkipped,
	UptimeMonitorDown,
	PerformanceCheckFailed,
	BillingWebhookFailed, NewSubscription, SubscriptionCanceled, Chargeback,
	OSSThresholdApproaching, OSSThresholdReached,
	MollieBalanceSyncFailed, MollieJournalMissing, MollieFeeInvoiceReceived,
	PeppolDispatchRequired,
	DBConnectionFailed,
	PartitionCreationFailed, PartitionDropFailed, RetentionPurgeFailed,
}

// alertEmailOutcomes is the outcome domain of pulse_billing_alert_emails_total{outcome}.
var alertEmailOutcomes = []string{"sent", "failed", "suppressed", "skipped"}

// init pre-warms pulse_billing_alert_emails_total{type,outcome} to 0 for every
// static alert type × outcome, so the series exist from the first Prometheus scrape
// (design FIX 3). A CounterVec cell born lazily at value 1 is empirically never
// tripped by increase(...)>0 (no prior sample to diff), so without warming
// PulseBillingAlertDeliveryFailing would miss a first-ever send failure. Add(0) is
// idempotent — it creates the cell without counting. This package owns the type
// constants and already imports metrics, so warming lives here with no import cycle.
func init() {
	for _, t := range allAlertTypes {
		for _, oc := range alertEmailOutcomes {
			metrics.BillingAlertEmails.WithLabelValues(t, oc).Add(0)
		}
	}
}

// * Alert represents a single alert event to be sent to the dev team.
//
// Type is BOTH the metric label (pulse_billing_alert_emails_total{type}) and the
// default cooldown/state key. DedupeKey optionally overrides ONLY the cooldown key,
// leaving Type as the static metric label: a caller that needs a finer-grained
// cooldown bucket than its alert type (e.g. per-invoice Peppol dispatch) sets a
// dynamic DedupeKey without leaking that unbounded cardinality into the `type`
// metric label. When DedupeKey is empty the cooldown keys on Type, unchanged.
type Alert struct {
	Type     string
	Severity Severity
	Title    string
	Details  string
	// DedupeKey overrides the cooldown/state key when non-empty; Type still drives
	// the metric label. Leave empty for the common case (cooldown keyed by Type).
	DedupeKey string
}

// dedupeKey returns the key the Alerter cools down / tracks state on: DedupeKey
// when set, else Type. The metric label always uses Type, never this — so a
// dynamic DedupeKey (per-invoice, per-org, …) never inflates metric cardinality.
func (a Alert) dedupeKey() string {
	if a.DedupeKey != "" {
		return a.DedupeKey
	}
	return a.Type
}
