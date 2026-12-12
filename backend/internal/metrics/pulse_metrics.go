package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Event Pipeline
var (
	EventsEnqueued = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_events_enqueued_total",
		Help: "Total events added to the event buffer",
	})

	EventsDropped = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_events_dropped_total",
		Help: "Total events dropped due to buffer full",
	})

	TestEventsDropped = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_test_events_dropped_total",
		Help: "Total synthetic test/verification events dropped before persistence",
	})

	// MCPToolCalls counts every MCP tool call by tool, outcome and the kind of
	// credential behind it (api_key | mcp_grant). outcome is one of ok,
	// invalid_request, not_found, rate_limited, unavailable, server_error.
	// an internal note §4.6.
	MCPToolCalls = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_mcp_tool_calls_total",
		Help: "MCP tool calls by tool, outcome and principal kind",
	}, []string{"tool", "outcome", "principal"})

	// MCPAuth counts /mcp authentication decisions by outcome (ok | rejected |
	// unavailable) and credential shape (api_key | grant | unknown). A request
	// with no bearer at all is answered by the SDK before the verifier runs, so
	// it is not counted here.
	// A rise in rejected with credential=api_key is a stale or revoked
	// integration; with credential=unknown it is someone guessing.
	MCPAuth = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_mcp_auth_total",
		Help: "MCP authentication outcomes by credential shape",
	}, []string{"outcome", "credential"})

	// MCPOAuth counts the MCP authorization server's decisions by endpoint
	// (authorize | token_code | token_refresh | register | revoke | approve |
	// deny), outcome, and the kind of client (cimd | dcr | preregistered |
	// unknown). an internal note §4.6.
	MCPOAuth = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_mcp_oauth_total",
		Help: "MCP authorization server decisions by endpoint, outcome and client kind",
	}, []string{"endpoint", "outcome", "client_kind"})

	// MCPCIMDFetch counts client-metadata-document fetches by host (only the
	// allowlisted hosts, or "refused" for any other) and outcome.
	MCPCIMDFetch = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_mcp_cimd_fetch_total",
		Help: "MCP client metadata document fetches by host and outcome",
	}, []string{"host", "outcome"})

	// MCPGrantRevocations counts connections ended, by reason. refresh_reuse
	// and code_replay are theft signals; a rise in either is worth a look.
	MCPGrantRevocations = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_mcp_grant_revocations_total",
		Help: "MCP connections revoked, by reason",
	}, []string{"reason"})

	EventsFlushed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_events_flushed_total",
		Help: "Total events flushed to database",
	}, []string{"status"})

	EventBufferQueueDepth = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_eventbuffer_queue_depth",
		Help: "Current number of events in the buffer",
	})

	EventBufferFlushDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_eventbuffer_flush_duration_seconds",
		Help:    "Time to flush a batch of events to the database",
		Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
	})

	EventBufferBatchSize = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_eventbuffer_batch_size",
		Help:    "Number of events per flush batch",
		Buckets: []float64{1, 5, 10, 25, 50, 100, 250, 500, 1000},
	})

	// EventFlushFailures counts WHOLE-BATCH losses in flushBatch — every path where a
	// batch of up to 100 events is discarded before any row is persisted.
	//
	// stage = begin   — BeginTx failed; nothing was attempted (buffer.go)
	// stage = prepare — PrepareContext failed; nothing was attempted
	// stage = commit  — every row inserted, then the commit was rejected; all rolled back
	//
	// WHY THIS EXISTS. All three paths returned early, BEFORE EventsFlushed was recorded,
	// so a total-batch loss moved no counter at all — not even EventsFlushed{status="failed"}.
	// The `prepare` path additionally had no alert either: it logged and returned silently.
	// Found by the 04-08-2026 alerting audit; see
	// an internal note §3.2.
	//
	// 🔁 PULSE-353 (07-10-2026): a failure is no longer necessarily a loss. A batch refused for a
	// TRANSIENT reason (no connection, a primary shutting down, a standby reached mid-failover)
	// is held and retried, so this now counts failed ATTEMPTS — stage insert = the connection
	// went away mid-batch. What is actually lost is pulse_events_lost_total.
	EventFlushFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_event_flush_failures_total",
		Help: "Failed event flush attempts by transaction stage (a transient failure is retried)",
	}, []string{"stage"}) // stage: begin|prepare|insert|commit

	// EventsLost counts events the buffer gave up on (PULSE-353): rejected = the database
	// refused the batch for a reason a retry would repeat; retry_full = the retry queue already
	// held its bound (a long outage); shutdown = still held when the process stopped.
	EventsLost = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_events_lost_total",
		Help: "Events the ingest buffer gave up writing, by reason",
	}, []string{"reason"})

	// EventRetryQueueEvents is how many events are held for a retry after a transient failure.
	EventRetryQueueEvents = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_event_retry_queue_events",
		Help: "Events held by the ingest buffer for a retry after a transient database failure",
	})

	// EngagementUpdates counts engagement beacons through internal/engagementbuffer (PULSE-351)
	// by outcome: accepted (a new event entered the buffer), merged (folded into an event already
	// held), applied / applied_quarantined (rows written to events / quarantined_events),
	// not_found (no row appeared within the missing grace), dropped_full (buffer at MaxEntries),
	// dropped_shutdown (unwritten when the process stopped). The dropped_* outcomes are losses.
	EngagementUpdates = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_engagement_updates_total",
		Help: "Engagement beacons through the engagement buffer, by outcome",
	}, []string{"outcome"})

	// EngagementBufferEntries is the number of events the engagement buffer holds unwritten. It
	// grows while Postgres is unavailable and drains when it returns.
	EngagementBufferEntries = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_engagement_buffer_entries",
		Help: "Events with engagement updates held in the buffer, unwritten",
	})

	// EngagementFlushFailures counts engagement batch writes that failed and were kept for retry.
	EngagementFlushFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_engagement_flush_failures_total",
		Help: "Engagement buffer batch writes that failed (updates kept and retried)",
	})

	// EngagementFlushSeconds is the duration of one engagement batch write.
	EngagementFlushSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_engagement_flush_seconds",
		Help:    "Duration of one engagement buffer batch write",
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	})

	// RetentionPurgeFailures counts failures of the 24h retention purge, per step.
	// The consequence of a silent failure here is data retained past its configured
	// retention window — a GDPR exposure, not merely unbounded table growth. Before
	// 04-08-2026 the internal/retention package emitted NO metrics whatsoever.
	// Scope note: ROW-DELETION steps only. Partition drops are counted by
	// PartitionDropFailures below, not here — the two are deliberately DISJOINT so one
	// underlying fault increments exactly one counter and raises exactly one alert.
	RetentionPurgeFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_retention_purge_failures_total",
		Help: "Retention row-deletion purge failures by step",
	}, []string{"step"}) // step: journey|journey_clickhouse|journey_clickhouse_gc|bunny|pagespeed|api_key_usage|uptime_checks|retention_watermark|event_deletion|retention_mirror|barry_turns

	// PartitionDropFailures counts failures to drop expired partitions.
	//
	// 🔁 CORRECTED 05-11-2026. This comment claimed expired-partition dropping was "currently
	// implemented TWICE" by internal/partition/partition_manager.go and internal/retention/purge.go,
	// and that deduplicating the two was an un-taken follow-up. It had been wrong since the day it
	// was written: the duplicate was removed in the SAME commit (04-08-2026), as purgeAll's own note
	// and dropExpiredPartitions' both record. Measured on production 05-11-2026: every series carries
	// worker="partition_manager" and no series has ever carried worker="retention_purger".
	//
	// THE `worker` LABEL IS KEPT ANYWAY, and is not decoration: internal/partition is the sole
	// owner of the drop, so a second value appearing means a second worker has started dropping
	// partitions behind its back — visible here rather than silently folded into the existing
	// counts. Dropping the label would also break anything already querying the series.
	//
	// ⚠️ EVERY `table` LABEL THE DROP LOOP CAN EMIT MUST BE WARMED in init() below. An unwarmed
	// cell is born at 1 on its first failure, and increase() takes a series' first observed sample
	// as its baseline — so the first failure of that table raises nothing. internal/partition's
	// TestEveryDropTargetHasAWarmedCell is what holds the two lists together; it is in that package
	// because only internal/partition can see dropTargets(), which is the authority on the label set.
	// GSCFineSync counts the Search Console sync's passes over the finer tables (gsc_totals and gsc_rows, migration
	// 294; the Search page's rebuild), by outcome: ok or failed. A failed pass does not move the connection to
	// `error` (today's page does not read these tables), so this counter is how a failing one is seen.
	GSCFineSync = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_gsc_fine_sync_total",
		Help: "Search Console sync passes over the finer tables (gsc_totals, gsc_rows), by outcome",
	}, []string{"outcome"}) // outcome: ok|failed

	// GSCIndexChecks counts the daily index check's pages (gsc_index_checks, migration 295), by outcome: ok (Google
	// answered), error (the page's check or the day's step failed), quota (Google's quota for the property was spent
	// and the rest of the day's pages wait).
	GSCIndexChecks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_gsc_index_checks_total",
		Help: "Search Console daily index check pages, by outcome",
	}, []string{"outcome"}) // outcome: ok|error|quota

	PartitionDropFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_partition_drop_failures_total",
		Help: "Failures to drop expired partitions, by attempting worker and partitioned table",
	}, []string{"worker", "table"}) // worker: partition_manager — table: gsc|gsc_countries|gsc_devices|gsc_daily|quarantine (+events without the ingest cut)

	// ── Notifications v2 email delivery ──────────────────────────────────────
	//
	// Until 18-08-2026 this path carried NO metric of any kind. Both dispatchers
	// logged a slog.Warn and wrote a 'failed' row to notification_deliveries, and
	// nothing read either one. Relay's Vault Transit key was rebuilt on
	// 2026-07-29 07:43 UTC and every notification email failed from that minute
	// on — twenty days, 100% failure, zero pages, discovered only by someone
	// reading the table by hand. A database row is an audit record; it was never
	// a signal.

	// Phase 2 R1: the seven pulse_notification_* series that lived here —
	// emails_total, the three digest-claim counters, delivery_record_failures,
	// recipient_unknown, digest_receipts_aged_out — are DELETED with their
	// writers (the dispatchers, the digest job, RecordDelivery). Leaving the
	// declarations would export frozen zeros forever, and the alert rules that
	// read them would watch a number that structurally cannot move — the
	// silent-rule shape this file's own comments warn about. The producer
	// path's replacements are in iris_metrics.go (pulse_iris_produce_total,
	// the outbox depth/age pair, the ghost counter); delivery-side truth now
	// lives in Iris's iris_email_dispatch_total.

	// RelaySuppressionClearFailures counts re-subscribes pulse accepted from a
	// user but could not carry through to relay.
	//
	// ⚠️ THIS IS THE COUNTER FOR A DIVERGENCE NOTHING ELSE CAN SEE. When a user
	// moves a category from in_app_only/off back to an email mode, pulse saves
	// that immediately and then asks relay to clear the matching suppression.
	// The save is deliberately NOT rolled back if the clear fails: relay's own
	// preference lookups fail open for the same reason, and a relay outage must
	// not block a settings save. The cost is a window where pulse's UI says
	// "email on" and relay still withholds every one of those emails — invisible
	// from both sides, and self-healing only if that user happens to toggle the
	// setting again. A non-zero value here is the only evidence it happened.
	//
	// A plain Counter, not a Vec: it needs no warming to exist from the first
	// scrape, which is the whole hazard the Vec cells above are warmed against.
	RelaySuppressionClearFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_relay_suppression_clear_failures_total",
		Help: "Re-subscribes saved in pulse that relay did not accept; those users stay unreachable until they toggle the setting again",
	})
)

// warmEventPipelineMetrics pre-creates every CounterVec cell above at 0 so the series exist
// from the first Prometheus scrape.
//
// WHY THIS IS NOT OPTIONAL. A CounterVec cell is created lazily on first use. Until then the
// series does not exist, so a rule written against it matches nothing and is PERMANENTLY
// SILENT — and once the cell is finally born, its first observed sample is already 1, so
// increase() finds no rise to report and stays silent anyway.
//
// This is not hypothetical. On 04-08-2026 a pre-flight query against live Prometheus found
// pulse_events_flushed_total{status="failed"} absent while {status="success"} existed, which
// blocked shipping the rule that depends on it. The same class of defect made
// increase(pulse_billing_alert_emails_total[18d]) undercount actual alert volume by 93%.
// See the header of Infra/Kubernetes/workloads/prometheus/rules/pulse-app.yml and the
// permanently-silent-rule precedent at the top of rules/cnpg-backups.yml:
// "An alert written against those would be permanently silent, which is worse than no alert."
//
// Add(0) is idempotent: it creates the cell without counting anything.
// A NEW LABEL VALUE ON ANY METRIC ABOVE MUST BE ADDED HERE.
func init() {
	for _, status := range []string{"success", "failed"} {
		EventsFlushed.WithLabelValues(status).Add(0)
	}

	for _, outcome := range []string{"memo", "ready", "waited", "stale", "error", "canceled"} {
		CHWatermarkWaitTotal.WithLabelValues(outcome).Add(0)
	}
	for _, outcome := range []string{"hit", "learned", "learn_failed", "evicted", "full"} {
		CHSetupSchemaTotal.WithLabelValues(outcome).Add(0)
	}
	for _, stage := range []string{"begin", "prepare", "insert", "commit"} {
		EventFlushFailures.WithLabelValues(stage).Add(0)
	}
	for _, outcome := range []string{"accepted", "merged", "applied", "applied_quarantined", "not_found", "dropped_full", "dropped_shutdown"} {
		EngagementUpdates.WithLabelValues(outcome).Add(0)
	}
	for _, reason := range []string{"rejected", "retry_full", "shutdown"} {
		EventsLost.WithLabelValues(reason).Add(0)
	}
	// `api_key_usage` is the standalone APIKeyUsagePurger (internal/retention/
	// api_key_usage_purge.go), not a step of the per-site Purger — it purges on a
	// global window rather than sites.data_retention_months. It is warmed here for
	// the same reason as the rest: without the cell the series does not exist and a
	// rule written against it is permanently silent.
	// `uptime_checks` is the standalone UptimeChecksPurger (internal/retention/
	// uptime_checks_purge.go), added for the same reason and on the same global-window
	// model as api_key_usage. Warmed here for the same reason as the rest — and this
	// one is the case the comment above is about: uptime_checks had no retention job at
	// all until the purger shipped, so its failure cell has never existed and a rule
	// written against it would have been permanently silent.
	// The per-person visits rollup steps (visit_rollup, visitor_presence_days,
	// visitor_month_presence, visitor_month_presence_zero) went with those tables (09/10-10-2026).
	// `journey` was the Postgres session_flows / path_transitions step, retired with those tables
	// (11-10-2026); it stays warmed at 0 so a rule or panel written against it keeps a series.
	// `event_deletion` is the EventDeletionWorker (internal/retention/event_deletions.go); its failure
	// counter was incremented from the first day but never warmed, so production had no such series
	// (measured 19-10-2026) and PulseRetentionPurgeFailing could not see a first failure.
	// `retention_mirror` is the RetentionMirror (internal/retention/retention_mirror.go): it deletes
	// nothing, but the readers outside the server cut at the column it keeps.
	for _, step := range []string{"journey", "journey_clickhouse", "journey_clickhouse_gc", "bunny", "pagespeed", "api_key_usage", "uptime_checks",
		"retention_watermark", "event_deletion", "retention_mirror", "barry_turns"} {
		RetentionPurgeFailures.WithLabelValues(step).Add(0)
	}
	// Only partition_manager remains: internal/retention's duplicate copy of the
	// partition-drop logic was removed 04-08-2026 (it called the same SQL functions on its
	// own 24h ticker). The `worker` label is kept rather than dropped so the series stays
	// stable for anything already querying it, and so a second worker reappearing is
	// visible rather than silently folded into the existing counts.
	//
	// `quarantine` joined the table set when the drop loop was rewritten — quarantined_events
	// partitions are dropped on their own shorter retention window and, until then, had no
	// failure metric at all.
	// `events` left the set with Phase 4 §4A.15 (Postgres `events` holds only pre-cut rows and is dropped
	// whole after a backup-retention cycle).
	// 🔴 `gsc_daily` was MISSING from this list for 85 days. It joined partition.dropTargets() on
	// 12-08-2026 (gsc_daily arrived as its own partitioned table) while this list was last written
	// on 04-08-2026, and nothing tied the two together: warming_test.go's expected set is written
	// out longhand, so it agreed with this list rather than with the drop loop. Measured on
	// production 05-11-2026 — four table cells existed, gsc_daily was absent — which means
	// PulsePartitionDropFailing could not have seen a FIRST failure of
	// drop_expired_partitions_gsc_daily: the cell would have been born at 1 and increase() had no
	// rise to report, so the GDPR-exposure alert would have stayed silent until the table failed a
	// second time a day later. Exactly the `event_deletion` defect above, one table over.
	// internal/partition's TestEveryDropTargetHasAWarmedCell now fails if they drift again.
	for _, table := range []string{"gsc", "gsc_countries", "gsc_devices", "gsc_daily", "gsc_totals", "gsc_rows", "quarantine"} {
		PartitionDropFailures.WithLabelValues("partition_manager", table).Add(0)
	}

	// The finer Search Console tables' sync: a first failure must be a 0 to 1 step.
	for _, outcome := range []string{"ok", "failed"} {
		GSCFineSync.WithLabelValues(outcome).Add(0)
	}
	for _, outcome := range []string{"ok", "error", "quota"} {
		GSCIndexChecks.WithLabelValues(outcome).Add(0)
	}

	for _, reason := range IngestDropReasons {
		IngestDropped.WithLabelValues(reason).Add(0)
	}

	for _, reason := range []string{"embedded", "missing", "parse", "rejected_shrink"} {
		CerberusIPClassLoadFailures.WithLabelValues(reason).Add(0)
	}
	// * The install-silence notifier's decisions (internal/installsilent).
	// * Warmed for the reason at the top of this function and for one that was
	// * MEASURED on staging 14-09-2026: a shadow pass left silent_shadow at 1,
	// * the pod was restarted, and the cell was GONE. A CounterVec cell exists
	// * only once some code path has touched that label value, so every restart
	// * erases every decision nobody has made yet.
	// * `error` is the load-bearing one — PulseInstallSilentNotifierStale's
	// * description sends the operator to it first, and an absent series makes
	// * "no errors" and "no such metric" indistinguishable at exactly the moment
	// * somebody is debugging. `*_before_floor` matters for the same reason in
	// * the other direction: a floor that suppressed nothing and a floor whose
	// * series was never born look identical, and the floor is the control that
	// * makes enabling this notifier a decision rather than a blast.
	for _, decision := range []string{
		"silent_produced", "silent_shadow", "silent_before_floor",
		"recovered_produced", "recovered_shadow", "recovered_before_floor",
		"error",
	} {
		InstallSilentDecisions.WithLabelValues(decision).Add(0)
	}
	// * Its threshold measurements, for the same reason: `error` absent and
	// * `error` at zero must not look alike.
	for _, outcome := range []string{"changed", "unchanged", "error"} {
		InstallSilentThresholds.WithLabelValues(outcome).Add(0)
	}
	// * The rejected-events notifier's decisions, warmed for the reasons given
	// * directly above — the install watcher shipped with none of its cells
	// * warmed and the omission was found only by querying live Prometheus.
	for _, decision := range []string{"produced", "shadow", "before_floor", "cleared", "error"} {
		RejectedEventsDecisions.WithLabelValues(decision).Add(0)
	}
	// * The dashboard warmer's outcome cells (PULSE-201). `skipped_replica` in
	// * particular must exist before the replica is ever unhealthy for any length of
	// * time, or the first outage the warmer backs off for has no baseline to rise from.
	// * `skipped_inflight`/`skipped_busy` (PULSE-235 round 2 finding 3): a key already building
	// * this pod, and a due key with no free concurrency slot this tick, respectively.
	// * `skipped_backoff` (finding 4): a key still inside the window a previous failure set.
	// * `skipped_yield` (PULSE-313): the ClickHouse live-concurrency gate had no slot a background
	// * build may take (it never waits and never takes the last one), so the warm was skipped.
	for _, outcome := range []string{
		"ok", "error", "skipped_fresh", "skipped_lock", "skipped_replica", "skipped_site",
		"skipped_inflight", "skipped_busy", "skipped_backoff", "skipped_yield",
	} {
		DashboardWarmerTotal.WithLabelValues(outcome).Add(0)
	}
	// * The two failure reasons (PULSE-235 round 2 finding 4) — warmed for the same reason as
	// * every other outcome vocabulary above: a dashboard built on "the series exists" would miss
	// * a site stuck failing for one reason while never alerting on the other.
	for _, reason := range []string{"error", "timeout"} {
		DashboardWarmerFailuresTotal.WithLabelValues(reason).Add(0)
	}
}

// IngestDropReasons is every reason an event reaches ingestion and is not stored.
// Adding a drop path without adding it here leaves that path invisible, which is the state
// session-dedup was in for the whole life of the system.
//
// `over_hard_ceiling` (15-08-2026) is the one reason here that does NOT answer 202 — it is
// the 402 backstop, and it is the ONLY quota condition that refuses an event. Warming it
// matters more than most: it fires for the first time on the day a customer first runs
// away, which is exactly the sample an unwarmed increase() cannot see.
//
// 🔴 `site_rate_limit` and `session_rate_limit` were MISSING from this list until
// 14-09-2026, so two of the eight reasons the recorder can write had no Prometheus cell
// at all: a rule against either was permanently silent, and once the first one fired its
// first observed sample would already have been non-zero, leaving increase() with no rise
// to report. Found while building the customer-facing /sites/:id/ingest-health surface,
// which publishes `site_rate_limit` as one of its three causes — the per-site Postgres
// ledger had been recording it all along while the fleet-level signal did not exist.
// The authority for this vocabulary is internal/ingestdrops/recorder.go:40-56, and
// TestIngestDropReasons_MatchTheMetricWarmingList now pins this list against it in BOTH
// directions. Nothing did before, which is how two of eight went missing unnoticed.
var IngestDropReasons = []string{"quarantined", "session_dedup", "page_rule_exclude", "test_traffic", "retired_event", "over_hard_ceiling", "site_rate_limit", "session_rate_limit",
	"bot_known_bot", "bot_automation", "bot_datacenter", "bot_impossible_device"}

// Ingest: the stored columns' fill and the events not stored
var (
	// EventColumnFillRate is the fraction of rows in the last 24h with a non-NULL value in a
	// given column, sampled hourly from production by internal/dataquality.
	//
	// It exists because the two realised write-only-column bugs were DEPLOYMENT-TIME facts with
	// green CI: raw_referrer was missing from the async buffer's INSERT for four months, and
	// revenue still has zero non-NULL values across 708 custom events. In both cases the column,
	// the struct field and the tests were all fine. Only the data knew.
	//
	// Alert: PulseEventColumnWriteOnly — rate == 0 AND rows_24h > 100, for 6h.
	EventColumnFillRate = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pulse_event_column_fill_rate",
		Help: "Fraction of rows in the last 24h with a non-NULL value, by table and column",
	}, []string{"table", "column"})

	// EventColumnRows24h is the denominator for the above. Without it a quiet night looks
	// identical to a broken writer.
	EventColumnRows24h = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pulse_event_column_rows_24h",
		Help: "Rows written to an event table in the last 24h, the denominator for fill rate",
	}, []string{"table"})

	// IngestDropped counts events that reached ingestion and were deliberately not stored
	// in `events`, by reason.
	//
	// All but one of these paths answer the caller with the SAME response as a stored event,
	// so this counter is the only place the difference is visible. Before it existed, the
	// session-dedup path dropped traffic with no event row, no quarantine row and no reason
	// string anywhere — it appeared in no inventory of the detection system, despite being
	// gated on the site's bot-filtering setting. The exception is `over_hard_ceiling`, which
	// answers 402; it is counted here so that every not-stored event has exactly one home.
	IngestDropped = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_ingest_dropped_total",
		Help: "Events that reached ingestion and were not stored in events, by reason",
	}, []string{"reason"})

	// IngestDropFlushFailures counts failed flushes of the PER-SITE drop table
	// (site_ingest_drops, D5). The counts themselves are retained and retried, so a
	// transient failure loses nothing — but a sustained non-zero rate means the
	// per-site breakdown is stale while `IngestDropped` above keeps rising, and the
	// two would silently disagree about what an operator can see.
	//
	// 🔴 Deliberately NOT labelled by site. The whole point of D5 is that per-site
	// facts live in Postgres and not in a label whose cardinality grows with the
	// customer base; a failure metric that reintroduced that label would undo it.
	IngestDropFlushFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_ingest_drop_flush_failures_total",
		Help: "Failed flushes of accumulated per-site ingest drop counts",
	})

	// IngestDropRecorderOverflows counts occasions where the in-memory recorder hit
	// its key ceiling and discarded per-site counts.
	//
	// It should be flat at zero. Reaching the ceiling needs a database outage long
	// enough to accumulate 50,000 distinct (site, hour, reason) buckets, and the
	// consequence is that the instrument built to make silent drops visible has
	// itself started dropping silently — so it is counted rather than merely logged.
	IngestDropRecorderOverflows = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_ingest_drop_recorder_overflows_total",
		Help: "Times the in-memory ingest drop recorder discarded counts at its key ceiling",
	})
)

// Dashboard Cache
var (
	CacheHits = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_cache_hits_total",
		Help: "Dashboard cache hits",
	}, []string{"cache_type"})

	CacheMisses = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_cache_misses_total",
		Help: "Dashboard cache misses",
	}, []string{"cache_type"})

	// CacheStaleWritesRejected counts a SetDashboard call refused by its own compare-and-set
	// (review follow-up, PULSE-223 major finding 1) because the entry already cached carries a
	// NEWER SnapshotAt than the one being offered — a slower build losing to a faster, more
	// current one, not a failure: the newer entry simply stays.
	CacheStaleWritesRejected = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_cache_stale_writes_rejected_total",
		Help: "Cache writes refused by a compare-and-set because a newer entry was already cached",
	}, []string{"cache_type"})

	// DashboardCacheTTLSeconds is the TTL cache.ResolveDashboardTTL decided for every
	// SetDashboard write, by class (PULSE-235, cost-proportional open-range TTL) — recorded
	// whether or not the compare-and-set actually wrote, since the decision itself is what
	// production needs to verify: the busiest site's open-range entries should cluster near the
	// 300s ceiling while small sites stay pinned at classMinimum (60s unfiltered / 30s
	// filtered). "live" always lands in the 5s bucket, "closed" always in the 300s bucket — both
	// included so a drift in either would show up here too, not just in "open".
	DashboardCacheTTLSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "pulse_dashboard_cache_ttl_seconds",
		Help:    "TTL assigned to a dashboard cache entry on write, by range class",
		Buckets: []float64{5, 30, 60, 90, 120, 180, 240, 300},
	}, []string{"class"})
)

// Real-time Tracking
var (
	RealtimeActiveVisitors = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_realtime_active_visitors",
		Help: "Current active visitor count across all sites",
	})

	RealtimeSessionsTracked = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_realtime_sessions_tracked_total",
		Help: "Total sessions added to real-time tracking",
	})
)

// Aggregation
var (
	AggregatorCycleDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_aggregator_cycle_duration_seconds",
		Help:    "Time for a full aggregation cycle",
		Buckets: []float64{1, 5, 10, 30, 60, 120, 300},
	})

	AggregatorSitesProcessed = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_aggregator_sites_processed_total",
		Help: "Total sites aggregated",
	})

	AggregatorLockAcquisitions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_aggregator_lock_acquisitions_total",
		Help: "Distributed lock acquisitions",
	}, []string{"status"})
)

// Rate Limiting
var (
	RateLimitBlocked = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_ratelimit_blocked_events_total",
		Help: "Events rejected by rate limiter",
	})

	RateLimitDuplicates = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_ratelimit_duplicate_events_total",
		Help: "Duplicate events detected and dropped",
	})

	// EntitledLimitLoadFailures counts failures to load an organization's
	// entitlement for the dynamic per-site ingest limit (PULSE-166). Not labeled by
	// org: organization_id is unbounded cardinality, and this counter exists to
	// answer "is the billing lookup healthy", not "which org" — the log line next
	// to each increment (ratelimit.EntitledSiteLimiter, once per org per TTL)
	// carries the orgID for that.
	EntitledLimitLoadFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_entitled_limit_load_failures_total",
		Help: "Failures to load an organization's entitlement for the dynamic per-site ingest rate limit; falls back to the cached or floor value",
	})
)

// GeoIP Resolution
var (
	GeoLookups = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_geo_lookups_total",
		Help: "GeoIP lookups by resolution level",
	}, []string{"result"}) // result: "full" (country+region+city), "country_only", "empty"
)

// Uptime Monitoring
var (
	UptimeChecks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_uptime_checks_total",
		Help: "Uptime checks performed",
	}, []string{"status"})

	UptimeCheckDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_uptime_check_duration_seconds",
		Help:    "HTTP response time for uptime checks",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
	})

	UptimeStatusTransitions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_uptime_status_transitions_total",
		Help: "Monitor status changes",
	}, []string{"from", "to"})

	// UptimeAlertSends counts each try of a check's Slack, Discord and webhook alerts (the Uptime module's phase 7) by
	// destination kind and outcome: sent; retry (tried again later); dead (its last try failed, or the answer was final);
	// unsealable (the address could not be opened with the app key: left waiting, never counted against the
	// destination); expired (dropped unsent after 12 hours, kind "all"); test (a member's Send a test, by its result).
	UptimeAlertSends = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_uptime_alert_sends_total",
		Help: "Tries of a check's Slack, Discord and webhook alerts, by destination kind and outcome",
	}, []string{"kind", "outcome"})

	// UptimeAlertsSwitchedOff counts the destinations Pulse switched off after 20 failed sends in a row.
	UptimeAlertsSwitchedOff = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_uptime_alerts_switched_off_total",
		Help: "Slack, Discord and webhook destinations switched off after 20 failed sends in a row, by kind",
	}, []string{"kind"})
)

// Partition Management
var (
	PartitionHeadroomMonths = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pulse_partition_headroom_months",
		Help: "Whole months between now and the furthest existing partition, per partitioned table.",
	}, []string{"table"})

	// PartitionHeadroomLastSuccess is the freshness signal for the gauge above, and it
	// exists because that gauge cannot report its own writer dying.
	//
	// 🔴 PartitionHeadroomMonths is recomputed ONLY inside a partition-maintenance pass
	// (24h ticker). So a live pod whose manager has stopped keeps exporting its LAST
	// computed value forever — a healthy-looking 4 while real headroom decays — and
	// PulsePartitionHeadroomLow/Critical stay silent for as long as that pod lives. The
	// other direction is silent too: a pod that restarts and never completes a pass
	// leaves the Vec with no children, so min() over an empty vector yields nothing and
	// the comparison fires nothing either. Measured 02-11-2026; see the Bunny audit §78.30.
	//
	// 🔑 DELIBERATELY A PLAIN Gauge, NOT A GaugeVec. promauto registers it eagerly, so it
	// exports 0 from the first scrape, which makes `time() - gauge > threshold` cover BOTH
	// failure modes with one rule: never-stamped reads as 0 (an enormous difference, so it
	// fires) and stopped-advancing reads as stale. A GaugeVec would export nothing until a
	// child was set and would need a companion absent() rule — which is the right idiom
	// there (BillingWorkerLastSuccess is a Vec and has exactly that pair) but is one more
	// rule than this needs. The inverse mistake is what made PulseRefundIntentGaugeStale
	// unable to fire: absent() on an eagerly-registered plain Gauge is never true.
	//
	// Stamped at the END of a reportHeadroom that actually read rows — not at the end of
	// the maintenance pass, because the pass completing says nothing about whether the
	// headroom query succeeded (it logs and returns on error).
	PartitionHeadroomLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_partition_headroom_last_success_timestamp_seconds",
		Help: "Unix timestamp of the last successful partition-headroom computation (freshness for pulse_partition_headroom_months)",
	})
)

// --- Cerberus network classification ---------------------------------------

var (
	// CerberusIPClassBuiltAt is when the network-class artefact in force was assembled.
	//
	// Alert above ~14 days. A prefix table nobody notices has gone stale does not fail — it just
	// gets slowly wronger, classifying newly-allocated hosting ranges as `unknown` and then, if
	// somebody later "fixes" unknown to mean residential, as people.
	CerberusIPClassBuiltAt = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_cerberus_ipclass_built_at_seconds",
		Help: "Unix time at which the network-class artefact in force was built",
	})

	// CerberusIPClassEntries is the number of prefixes in force.
	//
	// Alert on a drop of more than 20% between reloads. A truncated fetch produces a valid, small
	// artefact, and installing one would reclassify most of the internet as `unknown` silently.
	// The loader already refuses such a candidate; this is what makes the refusal visible.
	CerberusIPClassEntries = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_cerberus_ipclass_entries",
		Help: "Prefixes in the network-class table currently in force",
	})

	// CerberusIPClassLoadFailures counts refused or failed loads, by why.
	CerberusIPClassLoadFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_cerberus_ipclass_load_failures_total",
		Help: "Network-class artefact loads that failed or were refused",
	}, []string{"reason"})
)

// Site captures (the scroll-depth card's imagery — daily sweep, 19-08-2026).
// Both gauges exist so the sweep CANNOT fail silently: LIGHTHOUSE_RUNNER_URL
// unset means the sweep never starts and the first series never appears
// (caught by an absent() rule); a wedged sweep stops advancing it; a healthy
// sweep that cannot keep imagery fresh shows up in the second.
var (
	CaptureSweepLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_capture_sweep_last_success_timestamp_seconds",
		Help: "Unix time of the last COMPLETED capture sweep pass (advanced every tick, even when nothing was due)",
	})

	CaptureStaleActiveSites = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_capture_stale_active_sites",
		Help: "Active sites with no successful desktop capture attempt in the staleness window (48h), excluding deleted sites and sites whose own certificate or own HTTP refusal is the cause",
	})

	// * INFRA-75: stale sites whose latest attempt failed on the SITE's own
	// * certificate (name mismatch / expired). The customer's to fix; kept out of
	// * the paging gauge above and watched here only for becoming widespread,
	// * which would mean the fault is ours after all.
	CaptureStaleSiteCertFaultSites = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_capture_stale_site_cert_fault_sites",
		Help: "Active stale sites whose latest desktop capture failed on the site's own certificate (COMMON_NAME_INVALID / DATE_INVALID)",
	})

	// * INFRA-143: stale sites whose latest attempt rendered but the site answered
	// * with an HTTP error (bot wall 403, CDN 520). Kept out of the paging gauge
	// * and watched only for becoming widespread, which would mean OUR egress is
	// * being blocked.
	CaptureStaleSiteRefusedSites = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_capture_stale_site_refused_sites",
		Help: "Active stale sites whose latest desktop capture was refused because the page answered with an HTTP error status",
	})

	// * 27-11-2026: stale sites whose latest attempt rendered with HTTP 200 and the
	// * paint guard refused it (most content bands painted nothing: the site holds
	// * its content back from a full-page render). Kept out of the paging gauge and
	// * watched only for becoming widespread, which would mean OUR renderer broke.
	CaptureStaleSitePaintRefusedSites = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_capture_stale_site_paint_refused_sites",
		Help: "Active stale sites whose latest desktop capture was refused by the paint guard (rendered, but most content bands painted nothing)",
	})

	// * 01-12-2026: stale sites that have never had a good capture and whose latest
	// * attempt failed in the runner's DNS lookup with ENOTFOUND (the domain has no
	// * address). Kept out of the paging gauge; an established site's DNS failure is
	// * not, because that is what our DNS breaking looks like.
	CaptureStaleSiteNeverResolvedSites = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_capture_stale_site_never_resolved_sites",
		Help: "Active stale sites that have never had a good desktop capture and whose domain has no address (the runner's lookup answered ENOTFOUND)",
	})

	// * Captures Chrome rendered but which did not PAINT what the page holds —
	// * refused rather than stored (04-09-2026). A sustained rate means a site
	// * is defeating the render strategy; the freshness gauges above cannot see
	// * this, because a hole in an image is perfectly fresh.
	CaptureRejected = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_capture_rejected_total",
		Help: "Captures refused because bands the DOM says hold content painted nothing",
	})

	// * Captures stored WITHOUT a grade. The guard above cannot fire on these,
	// * so this climbing is the guard going blind — the failure mode that made
	// * a shadow rule look enforcing elsewhere in this estate.
	CaptureUngraded = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_capture_ungraded_total",
		Help: "Captures stored with no quality grade (runner could not grade, or predates grading)",
	})
)

// * internal/api/lifecycle_messages.go — the lifecycle messages Dittofeed decided are due
// * (POST /internal/lifecycle/v1/messages). type is one of the four lifecycle types or "other"; outcome is
// * produced | skipped | refused | error; reason is the skip or refusal reason (jobs.Skip*, "malformed",
// * "no_such_workspace"), empty otherwise. Every label is from a fixed set.
var LifecycleMessages = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_lifecycle_messages_total",
	Help: "Lifecycle messages Dittofeed asked for, by type, outcome and reason",
}, []string{"type", "outcome", "reason"})

// * internal/jobs/lifecycle_feed_job — the lifecycle feed into Dittofeed (the engine that decides when a
// * lifecycle message is due). Per WORKSPACE, like the facts it carries.
var (
	// * 1 once the feed has started on this pod (Dittofeed configured). The staleness alert keys on it, so a
	// * feed that is configured and has NEVER completed a pass (a wrong key) pages too: the heartbeat alone
	// * starts at 0, which the producer-heartbeat rules' `> 0` guard reads as "not running here".
	LifecycleFeedEnabled = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_lifecycle_feed_enabled",
		Help: "1 when the lifecycle feed runs on this pod (Dittofeed configured), absent or 0 otherwise",
	})

	// * Advances on every COMPLETED pass, including one with nothing to send, and while the kill switch is
	// * engaged on purpose (alive and deliberately idle; pulse_feature_kill_switch_engaged says which).
	LifecycleFeedLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_lifecycle_feed_last_success_timestamp_seconds",
		Help: "Unix time of the last completed lifecycle feed pass (advanced when nothing changed)",
	})

	// * outcome is sent | unchanged | error. unchanged is the steady state: the traits Dittofeed holds are
	// * current and were sent less than a day ago.
	LifecycleFeedIdentifies = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_lifecycle_feed_identifies_total",
		Help: "Workspaces the lifecycle feed considered, by outcome: sent to Dittofeed, unchanged, or error",
	}, []string{"outcome"})

	// * outcome is erased | error.
	LifecycleFeedErasures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_lifecycle_feed_erasures_total",
		Help: "Deleted workspaces the lifecycle feed erased in Dittofeed, by outcome",
	}, []string{"outcome"})

	// * Deleted workspaces Dittofeed still holds after the last pass: a lifecycle_feed_state row whose
	// * workspace is gone. Non-zero for more than a pass or two means the erasure keeps failing.
	LifecycleFeedErasuresPending = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_lifecycle_feed_erasures_pending",
		Help: "Deleted workspaces whose erasure in Dittofeed has not been confirmed yet, after the last pass",
	})

	// * outcome is erased | error | refused. Users Dittofeed holds that are no workspace, found by the hourly stray
	// * sweep (an erased workspace's id that a journey run already in flight wrote under again). error counts the users of
	// * a batch Dittofeed did not erase (read again next pass); refused counts the strays of a sweep that found more than it
	// * erases on its own and erased none (the cap: a bad read or a bug until shown otherwise). Each is warmed to 0 at
	// * start, so increase() sees the first one.
	LifecycleFeedStrayUsers = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_lifecycle_feed_stray_users_total",
		Help: "Dittofeed users that are no workspace, found by the lifecycle feed's stray sweep, by outcome: erased, error, or refused (over the cap)",
	}, []string{"outcome"})

	// * The workspace traffic pass's site reads (the segment facts "size" and "custom events in use", migration 261),
	// * by outcome: ok | error. A site's error leaves its workspace's last measurement in place.
	WorkspaceTrafficSiteReads = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_workspace_traffic_site_reads_total",
		Help: "Sites the workspace traffic pass read for their last 30 days, by outcome",
	}, []string{"outcome"})

	// * The same pass's read of Iris's reach answer (the segment fact "a member's mail is not arriving", iris#128),
	// * by outcome: ok | error. An error leaves the last answer in place.
	WorkspaceReachReads = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_workspace_reach_reads_total",
		Help: "Reads of Iris's unreachable-members answer by the workspace traffic pass, by outcome",
	}, []string{"outcome"})
)

// * The first-conversion sweep's reads of a watched goal (copy round 9, N5; migration 262), by outcome: none (no
// * conversion in the window: the cursor moved on), converted (recorded and emailed), replaced (the goal changed under
// * the read: read again next pass), error (the read or its site failed: read again next pass).
var GoalFirstConversionChecks = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_goal_first_conversion_checks_total",
	Help: "Watched goals read by the first-conversion sweep, by outcome",
}, []string{"outcome"})

// GoalFirstConversionCheckOutcomes is GoalFirstConversionChecks' label set, every cell warmed at start.
var GoalFirstConversionCheckOutcomes = []string{"none", "converted", "replaced", "error"}

func init() {
	for _, o := range []string{"ok", "error"} {
		WorkspaceTrafficSiteReads.WithLabelValues(o).Add(0)
		WorkspaceReachReads.WithLabelValues(o).Add(0)
	}
	for _, o := range GoalFirstConversionCheckOutcomes {
		GoalFirstConversionChecks.WithLabelValues(o).Add(0)
	}
	for _, o := range []string{"erased", "error", "refused"} {
		LifecycleFeedStrayUsers.WithLabelValues(o).Add(0)
	}
}

// * internal/installsilent — the customer-facing "tracking script went quiet"
// * notifier. Two instruments: a heartbeat and a decision counter.
var (
	// * Advances on every COMPLETED pass, including one that found nobody — an
	// * idle notifier is healthy, and a gauge that only moved when work happened
	// * would report a quiet fortnight as a stall.
	InstallSilentLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_install_silent_last_success_timestamp_seconds",
		Help: "Unix time of the last completed install-silent pass (advanced even when no site was silent or recovered)",
	})

	// * decision is silent_produced | silent_shadow | silent_before_floor |
	// * recovered_produced | recovered_shadow | recovered_before_floor | error.
	// * `*_shadow` climbing while `*_produced` stays flat is the dark launch
	// * working, not a fault.
	InstallSilentDecisions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_install_silent_decisions_total",
		Help: "Silence episodes the notifier handled, by what was decided about each",
	}, []string{"decision"})

	// * outcome is changed | unchanged (per site, each pass that measured it) |
	// * error (per pass whose measurement failed; the stored thresholds stood).
	// * A steady `error` means the "went quiet" rule runs on thresholds that no
	// * longer move with the sites.
	InstallSilentThresholds = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_install_silent_thresholds_total",
		Help: "Quiet-threshold measurements of the install-silent notifier, by outcome",
	}, []string{"outcome"})
)

// * internal/pagedecaywatch — "some of your pages are losing traffic". Same two
// * instruments again.
var (
	// * Advances on every COMPLETED pass, including an idle one — the lesson
	// * from the lifecycle nudge, which shipped a metric and no alert and so
	// * could not be seen to have stopped.
	PageDecayLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_page_decay_last_success_timestamp_seconds",
		Help: "Unix time of the last completed page-decay pass (advanced even when no page was decayed)",
	})

	// * decision is produced | shadow | before_floor | duplicate | closed |
	// * unwatched | error, counted PER PAGE.
	// *
	// * 🔑 `unwatched` is the one to read first, and here it dominates by
	// * construction: the backtest judged 18 of 954 paths — 1.9% — with 757
	// * blocked as quiet_page and 179 as short_history. A detector that judges
	// * almost nothing produces the same silence as one with nothing to report,
	// * and this counter is what separates them.
	// *
	// * ⚠️ `produced` counts PAGES, not mails. One mail carries every page whose
	// * episode opened in a pass, so produced climbs faster than the number of
	// * notifications — which is the batching working, not a duplicate.
	PageDecayDecisions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_page_decay_decisions_total",
		Help: "Pages the decay detector handled, by what was decided about each",
	}, []string{"decision"})
)

// * internal/analystwatchjob — Analyst's weekly watcher (PUL-78). Same two instruments.
var (
	// * Advances on every completed pass, an idle one included, and on a pass a kill switch skipped.
	AnalystWatchLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_analyst_watch_last_success_timestamp_seconds",
		Help: "Unix time of the last completed Analyst watcher pass (advanced even when no week was due)",
	})

	// * outcome is opened | continued | closed | steady | not_judged_<reason> (no_history, zero_week,
	// * below_floor, fleet_reset, site_hold) | held_fleet | error, counted per site-week recorded (held_fleet per
	// * week held). 🔑 Read not_judged_* first: on today's fleet most sites are below the floor, and a watcher
	// * that judges almost nothing is as silent as one with nothing to report.
	AnalystWatchDecisions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_analyst_watch_decisions_total",
		Help: "Site-weeks the Analyst watcher recorded, by outcome",
	}, []string{"outcome"})
)

// * internal/rejectedevents — "some of your events were not counted". Same two
// * instruments as the install watcher, for the same reasons.
var (
	// * Advances on every COMPLETED pass, including one that found nobody.
	RejectedEventsLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_rejected_events_last_success_timestamp_seconds",
		Help: "Unix time of the last completed rejected-events pass (advanced even when no site was affected)",
	})

	// * decision is produced | shadow | before_floor | cleared | error.
	// * `shadow` climbing while `produced` stays flat is the dark launch
	// * working, not a fault; `cleared` is an episode ending, which is not
	// * announced to anyone and is visible only here.
	RejectedEventsDecisions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_rejected_events_decisions_total",
		Help: "Rejection episodes the notifier handled, by what was decided about each",
	}, []string{"decision"})
)

// * internal/api's dashboard warmer (PULSE-201): keeps open "Today" dashboards' cache
// * entries warm from the read replica, off the request path, so a request landing the
// * instant an entry expires finds a fresh one instead of triggering the dashboard's
// * 21-query fan-out itself.
var (
	// * outcome is ok | error | skipped_fresh | skipped_lock | skipped_replica | skipped_site.
	// * No site label: a per-site cardinality on a metric this low-level would scale with the
	// * customer base, and every other dashboard-warmer signal here is already per-pass, not
	// * per-site — a stuck SITE is a job for the logs (the WARN on error names it), not a rule.
	DashboardWarmerTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_dashboard_warmer_total",
		Help: "Dashboard warmer passes over a Today-dashboard key, by outcome",
	}, []string{"outcome"})

	// * Only a successful build observes here — an early skip has no build to time, and an
	// * error's elapsed time is already in the WARN log line next to what failed.
	DashboardWarmerBuildSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_dashboard_warmer_build_seconds",
		Help:    "Time the warmer's own dashboard fan-out build took, per key, on success",
		Buckets: []float64{0.25, 0.5, 1, 2, 4, 8, 12, 16, 20, 25, 30},
	})

	// * Keys the most recent pass considered, AFTER the 50-per-pass cap — the number the
	// * warmer actually acted on, not the registry's raw size (a WARN log line carries the
	// * dropped count when the cap bites, which is the rarer and more actionable signal).
	DashboardWarmerKeys = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_dashboard_warmer_keys",
		Help: "Today-dashboard keys the most recent warmer pass considered",
	})

	// * PULSE-224 — the Today single-pass build. outcome is ok | ineligible | fallback_error |
	// * fallback_timeout | shadow_match | shadow_mismatch. "ineligible" is not a failure (the
	// * request shape or data simply does not qualify, spec §1.1) and is never logged.
	DashboardTodaySinglePassTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_dashboard_today_single_pass_total",
		Help: "Today dashboard single-pass builds, by outcome",
	}, []string{"outcome"})

	// * Only an attempted (ok or fallback_*) build observes here — "ineligible" never reaches the
	// * statement at all, so timing it would understate how expensive a REAL attempt is.
	DashboardTodaySinglePassSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_dashboard_today_single_pass_seconds",
		Help:    "Wall-clock time of one Today single-pass statement attempt (success or failure)",
		Buckets: []float64{0.25, 0.5, 1, 2, 3, 4, 6, 8, 12, 15, 20},
	})

	// * Time spent waiting on the pod-wide semaphore (TODAY_SINGLE_PASS_CONCURRENCY) BEFORE the
	// * statement starts — separated from the above so a concurrency-starved pod is visible on
	// * its own axis rather than hiding inside the statement's own latency.
	DashboardTodaySinglePassWaitSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_dashboard_today_single_pass_wait_seconds",
		Help:    "Time a Today single-pass build waited for the pod-wide concurrency semaphore",
		Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10},
	})

	// * PULSE-236 — the ClickHouse dashboard engine's shadow comparison. result is
	// * equal | mismatch | ingest_skew | ch_error | ch_memory_limit | ch_timeout | ch_busy |
	// * ch_config | ch_unavailable | ch_too_many_rows | skipped_watermark | skipped_busy |
	// * skipped_unavailable (chShadowCompareResult's own doc comment has the full "ch_" prefix
	// * convention). ch_too_many_rows (PULSE-254) is the row-count guard's own pre-flight refusal.
	// * skipped_busy (gate fixer, step 3a) is chDashboardShadowSem itself having no free slot —
	// * renamed from skipped_watermark, which this used to share with the UNRELATED case of
	// * GetDashboardCH's own watermark wait going stale; the two causes are now distinguishable.
	// * ingest_skew (step 3b) is a headline/card-count mismatch fully explained by rows that
	// * landed after the Postgres build's own snapshot — see classifyShadowSkew's doc comment.
	// * Only an ELIGIBLE build (DASHBOARD_ENGINE shadow mode's own sample) ever increments this —
	// * a request the engine was never going to serve is not a comparison.
	DashboardEngineCompareTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_dashboard_engine_compare_total",
		Help: "Shadow-mode comparisons of the ClickHouse dashboard engine against the Postgres per-card build, by result",
	}, []string{"result"})

	// * DASHBOARD_ENGINE=clickhouse's own fallback to Postgres. reason is
	// * busy | stale_watermark | timeout | memory_limit | too_many_rows | config | unavailable |
	// * ch_error (chFallbackReason's own doc comment has the full set and where each one comes
	// * from) — the ways an eligible attempt can fail without the request itself being at fault
	// * (an ineligible request never reaches the engine at all, so it is never counted here,
	// * mirroring DashboardTodaySinglePassTotal's own "ineligible is not a failure" convention).
	// * busy (gate fixer, step 2) is acquireDashboardCHLiveSlot's own CLICKHOUSE_LIVE_CONCURRENCY
	// * gate having no free slot within DASHBOARD_CH_QUEUE_WAIT. too_many_rows (PULSE-254) is
	// * chdash's own row-count guard refusing a range before any setup stage ran — not a
	// * misconfiguration, logged at WARN like every other reason here except config.
	DashboardEngineFallbackTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_dashboard_engine_fallback_total",
		Help: "DASHBOARD_ENGINE=clickhouse builds served by the Postgres per-card path, by reason (since PUL-16 only shapes ClickHouse cannot answer yet: daystate_ineligible; a background build turned away is counted as busy)",
	}, []string{"reason"})

	// DashboardEngineErrorTotal counts dashboard builds that FAILED on ClickHouse and were returned
	// to the caller as an error (PUL-16): the Postgres per-card fan-out is no longer a fallback for
	// an eligible request. reason is chFallbackReason's vocabulary, which since the ingest cut also
	// holds imported_not_ready: an import's ClickHouse copy still being made, a request told to wait
	// rather than a ClickHouse failure (a query that means ClickHouse leaves it out).
	DashboardEngineErrorTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_dashboard_engine_error_total",
		Help: "Dashboard builds that failed on ClickHouse and were returned as an error (no Postgres fallback), by reason",
	}, []string{"reason"})

	// * Time a live (request-path or warmer) ClickHouse dashboard build waited for a free
	// * CLICKHOUSE_LIVE_CONCURRENCY slot (acquireDashboardCHLiveSlot) — including the zero-wait
	// * case, so while the gate is enabled this histogram's count is "every live attempt", not
	// * only the contended ones (a disabled gate, CLICKHOUSE_LIVE_CONCURRENCY<=0, records
	// * nothing — there is no wait to measure). Separated from DashboardEngineFallbackTotal the
	// * same way DashboardTodaySinglePassWaitSeconds is separated from
	// * DashboardTodaySinglePassSeconds: a gate-starved pod is visible on its own axis rather
	// * than hiding inside the ClickHouse query's own latency.
	DashboardEngineCHGateWaitSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_dashboard_engine_ch_gate_wait_seconds",
		Help:    "Time a live ClickHouse dashboard build waited for the pod-wide CLICKHOUSE_LIVE_CONCURRENCY semaphore",
		Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}, // 2.5, 5: PUL-16 queue wait 5s
	})

	// * PULSE-236 task 4 — set by internal/analytics/chdash.Client.setAvailable, from EITHER the
	// * background availability probe or a real query's own outcome (recordQueryAvailability):
	// * 1 once ClickHouse has answered at least once (a probe or a query), 0 until then and
	// * again on any later connection-class failure. Distinct from
	// * pulse_dashboard_engine_fallback_total{reason="unavailable"} (a per-build COUNT of
	// * fallbacks this state caused) — this is the current STATE itself, so an alert can fire on
	// * "has been 0 for N minutes" rather than reconstructing state from a counter's rate.
	DashboardEngineAvailable = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_dashboard_engine_available",
		Help: "Whether the ClickHouse dashboard engine is currently believed reachable (1) or not (0)",
	})

	// * PULSE-308 — every chdash.Client.WaitForWatermark call, by how it ended. memo: a watermark
	// * already observed within the trust window covered the snapshot, so the watermark was
	// * not read at all. ready: the first read was already past the snapshot. waited: it took
	// * one or more 50 ms polls. stale: the budget ran out (the caller falls back to Postgres).
	// * error: the watermark read itself failed. canceled: the caller's context ended mid-wait. memo / (memo + ready + waited) is the share of
	// * waits the one-snapshot-per-request change removed; waited is the share still paying the
	// * CDC lag.
	CHWatermarkWaitTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_chdash_watermark_wait_total",
		Help: "ClickHouse CDC watermark waits, by outcome (memo|ready|waited|stale|error|canceled)",
	}, []string{"outcome"})

	// * PUL-29 — every ClickHouse setup stage (CREATE TEMPORARY TABLE … AS) a dashboard, Pages
	// * table or UTM build runs, by how its table was created (chdash setup_stage.go). hit: from the
	// * cached column list, then INSERT … SELECT, so the SELECT is analysed once; learned: the
	// * first build of a statement in this process ran CREATE … AS and cached the table's columns;
	// * learn_failed: that DESCRIBE failed (nothing cached, the stage itself succeeded); evicted: an
	// * INSERT on a cached column list failed and the entry was dropped; full: the cache is at its
	// * cap and the statement ran CREATE … AS without being cached. hit / all is the share of stages
	// * that skip the second analysis (~150 ms of ClickHouse CPU per build, measured 15-10-2026).
	CHSetupSchemaTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_chdash_setup_schema_total",
		Help: "ClickHouse temporary-table setup stages, by how the table was created (hit|learned|learn_failed|evicted|full)",
	}, []string{"outcome"})

	// * DashboardWarmerPassSeconds times runPass itself — the DISPATCH loop (listing the
	// * registry, then evaluating every key: a cheap Redis/Postgres read per key, never the
	// * 21-query build), NOT the builds it may start (round-2 review finding 3). Those run in
	// * their own goroutines and outlive this call; this histogram is what proves the tick
	// * scheduler (Run) is never blocked by one — it should stay small and steady regardless of
	// * how long any individual build takes. A creeping value here means the EVALUATION side
	// * (site lookups, TTL reads) is slow, which is a different problem than a slow build.
	DashboardWarmerPassSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_dashboard_warmer_pass_seconds",
		Help:    "Time runPass itself takes to evaluate every registered key and dispatch due builds, excluding the builds it starts",
		Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 5},
	})

	// * DashboardWarmerInflight is the current count of builds this pod has a slot held for
	// * (w.sem), i.e. dispatched by evaluateKey and not yet returned from buildAndCache. Bounded
	// * by dashboardWarmerConcurrency (2) by construction — this gauge is what shows whether the
	// * pod is routinely AT that cap (every slot busy, due keys backing up to "skipped_busy")
	// * versus mostly idle.
	DashboardWarmerInflight = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_dashboard_warmer_inflight",
		Help: "Dashboard warmer builds this pod currently has a concurrency slot held for",
	})

	// * DashboardWarmerFailuresTotal counts a key's build ending in a real failure or a timeout
	// * (PULSE-235 round 2, finding 4) — the signal the warmer's per-key backoff keys off of.
	// * reason is error | timeout. Deliberately NOT incremented for skipped_replica (the replica
	// * going away mid-build is the gate working, not this site's own failure — see
	// * buildAndCache's own comment).
	DashboardWarmerFailuresTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_dashboard_warmer_failures_total",
		Help: "Dashboard warmer builds that failed or timed out, by reason, each triggering a per-key backoff",
	}, []string{"reason"})

	// * PULSE-236 Track F1 — the ClickHouse read router (internal/database's routeRead, "beside
	// * resolveRollupDispatch"; plan doc an internal note
	// * §2 F1). surface is the analytics.WithSurface tag; engine is "postgres" | "clickhouse".
	// * result, for engine="clickhouse", is ok | error — whether THAT attempt succeeded. For
	// * engine="postgres" it is one of FOUR values, deliberately not just ok|error, so a
	// * fallback is distinguishable from the surface simply being off:
	// *   ok | error             — mode is "off" (or ClickHouse was never attempted this call
	// *                             for any other reason): the normal, no-ClickHouse-involved
	// *                             Postgres leaf outcome, same as before this surface existed.
	// *   fallback_ok | fallback_error — ClickHouse was configured "on" for this surface but
	// *                             this attempt did not use it (ineligible, unavailable, or a
	// *                             real ClickHouse error) and the Postgres leaf ran IN ITS
	// *                             PLACE. A climbing fallback_error (or a falling
	// *                             fallback_ok+fallback_error share of total) is Track F1's own
	// *                             health signal for a surface already turned "on".
	// * A leaf whose ctx carries no surface tag (analytics.SurfaceFrom returns ok=false — every
	// * leaf before its own surface is migrated) never increments this at all: it is invisible
	// * to the router by construction, the same "ineligible/untagged is not an attempt"
	// * convention DashboardTodaySinglePassTotal and DashboardEngineFallbackTotal already use.
	// AnalyticsReadFallbackTotal names WHY a surface that is "on" served Postgres instead of
	// ClickHouse (PULSE-296): reason is database.chreadErrorClass's fixed vocabulary (timeout,
	// canceled, row_guard, watermark_stale, memory_limit, unconfigured, busy, other) plus
	// "unavailable" (the engine was believed unreachable, so ClickHouse was never asked).
	AnalyticsReadFallbackTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_analytics_read_fallback_total",
		Help: "Reads on an \"on\" ClickHouse surface served by Postgres instead, by surface and reason",
	}, []string{"surface", "reason"})

	// AnalyticsReadIneligibleTotal counts analytics reads served by Postgres because the request's
	// SHAPE has no ClickHouse arm yet (analytics.WithIneligible, PUL-16 Phase 2): an interval,
	// range, filter set or imported-history span the surface's ClickHouse arm does not cover. Not a
	// fallback (nothing was tried on ClickHouse) and, before this counter, invisible: an ineligible
	// read's ctx carried no surface tag, so routeRead ran the leaf without counting anything.
	// surface is the CH_READ_<SURFACE> name, or one of the fixed names of a read with no surface
	// (dashboard_per_card: the dashboard's own per-card fan-out, also counted on
	// pulse_dashboard_engine_fallback_total{reason="ineligible_shape"}). Phase 2 is done when this
	// reads zero.
	AnalyticsReadIneligibleTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_analytics_read_ineligible_total",
		Help: "Analytics reads served by Postgres because the request shape has no ClickHouse arm yet, by surface",
	}, []string{"surface"})

	// AnalyticsReadErrorTotal counts reads on an "on" ClickHouse surface that FAILED and were
	// returned to the caller as an error (PUL-16): since the Postgres read fallback was removed a
	// ClickHouse failure is a failed read, never a silent Postgres one. class is the same
	// vocabulary as AnalyticsReadFallbackTotal's reason. AnalyticsReadFallbackTotal now counts only
	// the shapes ClickHouse cannot answer yet (daystate_ineligible), which Postgres still serves as
	// their only implementation until they get a ClickHouse arm.
	AnalyticsReadErrorTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_analytics_read_error_total",
		Help: "Reads on an \"on\" ClickHouse surface that failed and were returned as an error (no Postgres fallback), by surface and class",
	}, []string{"surface", "class"})

	AnalyticsReadTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_analytics_read_total",
		Help: "ClickHouse read router attempts, by surface, engine and result",
	}, []string{"surface", "engine", "result"})

	// * Timed independently per engine for the SAME surface: a live "on" attempt's clickhouse
	// * timing is on the request's own critical path (what the caller actually waited); its
	// * postgres timing, when present, is the FALLBACK's own cost on top of that — the two
	// * histograms together are what show whether a surface's fallback path is itself fast
	// * enough to serve, not just whether it is rare. A shadow-mode clickhouse observation is
	// * off the response path entirely (same convention as chShadowTimeout/
	// * shadowCompareDashboardEngine) and is observed here purely for comparison against the
	// * live "on" clickhouse timings of the same surface once it gets there.
	AnalyticsReadSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "pulse_analytics_read_seconds",
		Help:    "ClickHouse read router attempt latency, by surface and engine",
		Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 4, 8, 15, 30},
	}, []string{"surface", "engine"})

	// * PULSE-236 Track F2 — the generic full-response shadow comparison every router surface's
	// * shadow-mode attempt runs (chread_dispatch.go's runCHReadShadowCompare, ShadowDiff +
	// * ClassifyShadowDiff; plan doc
	// * an internal note §2 F2). This generalises
	// * DashboardEngineCompareTotal above (dashboard-build-specific) to every surface the
	// * router carries. result is equal | mismatch | ingest_skew | ch_error | skipped_busy |
	// * skipped_live_busy — deliberately a SMALLER set than DashboardEngineCompareTotal's own
	// * ch_* reason zoo (chShadowCompareResult's own doc comment): this metric has no
	// * chdash-specific error classification of its own (it is generic over any T, with no
	// * chdash.Client import — see chread_dispatch.go's own header), so a ClickHouse arm failure
	// * during a shadow attempt is always "ch_error" here regardless of WHY it failed; a surface
	// * that wants its own fallback-REASON breakdown already has one via
	// * DashboardEngineFallbackTotal/AnalyticsReadTotal's engine="clickhouse" result="error"
	// * samples. Only a SAMPLED (config.CHReadShadowSample) AND Available() attempt ever
	// * increments this — an attempt skipped by the sample rate or by Available()==false is not a
	// * comparison and leaves no sample, the same "ineligible/untagged is not an attempt"
	// * convention AnalyticsReadTotal's own doc comment states. skipped_busy is chreadShadowSem
	// * itself having no free slot, mirroring DashboardEngineCompareTotal's own "skipped_busy"
	// * label exactly (gate fixer, step 3a) rather than inventing a second name for the identical
	// * condition. skipped_live_busy (PULSE-291) is the DIFFERENT condition of a Track A shadow
	// * attempt declining the dashboard's own live-concurrency gate (CLICKHOUSE_LIVE_CONCURRENCY)
	// * to keep a slot free for live traffic — never counted as ch_error (ClickHouse itself was
	// * never called) and never merged into skipped_busy (a different semaphore, a different
	// * reason: "ClickHouse too busy with other shadow work" vs "the live gate had no headroom to
	// * spare").
	AnalyticsReadCompareTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_analytics_read_compare_total",
		Help: "ClickHouse read router shadow-mode comparisons against the served Postgres result, by surface and result",
	}, []string{"surface", "result"})

	// * PULSE-282 Track A F4 — chdash.SharedBuildStore's own cache outcome, independent of any one
	// * surface's AnalyticsReadTotal above (a single build can serve the dashboard AND one or more
	// * "lists" reads; this counts the BUILD, not each reader). outcome:
	// *   hit           — an unexpired entry already covered the requested (key, minLimit).
	// *   miss_build_ok | miss_build_error — no usable entry existed (first request for this key,
	// *                   an expired entry, or one built at a SMALLER limit than this request
	// *                   needs — SharedBuildStore.GetOrBuild's "limit escalation" case) and the
	// *                   supplied BuildFunc ran, succeeding or failing.
	// *   joined        — this call arrived while an equal-or-larger build for the identical key
	// *                   was already in flight (singleflight) and shared its outcome rather than
	// *                   starting a second ClickHouse attempt.
	// *   joined_error  — same as "joined" above, except the build this call shared FAILED. Counted
	// *                   separately from miss_build_error (F4 review major finding 3) because a
	// *                   singleflight follower never calls BuildFunc itself and never touches
	// *                   acquireDashboardCHLiveSlot — every one of potentially several waiting
	// *                   callers for this key gets the identical error for a reason that is the
	// *                   LEADER's own (its ctx, its chTimeout), not its own request's. A site
	// *                   whose joined_error rate tracks its miss_build_error rate 1:1 is paying
	// *                   for exactly as many failures as it is having; a MUCH higher joined_error
	// *                   rate means this new cross-request coupling is itself amplifying a small
	// *                   number of leader failures into a larger number of visible ones.
	// *   evicted       — the store was at its bound (sharedBuildMaxEntries) and this entry was
	// *                   dropped to make room for a new one (SharedBuildStore.evictLocked).
	DashboardSharedBuildTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_dashboard_shared_build_total",
		Help: "F4 shared ClickHouse dashboard build cache outcomes, by result",
	}, []string{"result"})
)

// WarmDashboardSharedBuild creates every pulse_dashboard_shared_build_total cell at zero, once at
// boot — same reasoning as WarmAnalyticsRead's own doc comment (a counter's first real sample
// must never also be its cell's birth, or an increase() query over the deploy boundary lies).
func WarmDashboardSharedBuild() {
	for _, r := range []string{"hit", "miss_build_ok", "miss_build_error", "joined", "joined_error", "evicted"} {
		DashboardSharedBuildTotal.WithLabelValues(r).Add(0)
	}
}

// WarmAnalyticsRead creates every pulse_analytics_read_* cell for the router's surfaces, at zero,
// once at boot. The surfaces are known only in cmd/server (knownCHReadSurfaces), so this cannot
// live in init() beside the fixed-vocabulary warmers; the label values are fixed (routeRead's
// chreadResult* constants, runCHReadShadowCompare's comparison results). Unwarmed, a surface's
// first shadow mismatch would be its cell's first sample, increase() would find no rise, and a
// "shadow clean" reading before a flip would be wrong (TestCounterVecCellsAreWarmed's header).
func WarmAnalyticsRead(surfaces []string) {
	for _, s := range surfaces {
		for _, r := range []string{"ok", "error", "fallback_ok", "fallback_error"} {
			AnalyticsReadTotal.WithLabelValues(s, "postgres", r).Add(0)
		}
		for _, r := range []string{"ok", "error"} {
			AnalyticsReadTotal.WithLabelValues(s, "clickhouse", r).Add(0)
		}
		for _, r := range []string{"equal", "mismatch", "ingest_skew", "ch_error", "skipped_busy", "skipped_live_busy"} {
			AnalyticsReadCompareTotal.WithLabelValues(s, r).Add(0)
		}
		for _, e := range []string{"postgres", "clickhouse"} {
			AnalyticsReadSeconds.WithLabelValues(s, e)
		}
		// * imported_not_ready is database.ImportedNotReadyClass: an import's ClickHouse copy not ready yet.
		for _, r := range []string{"timeout", "canceled", "row_guard", "watermark_stale", "memory_limit", "unconfigured", "busy", "other", "unavailable", "imported_not_ready"} {
			AnalyticsReadErrorTotal.WithLabelValues(s, r).Add(0)
		}
		AnalyticsReadFallbackTotal.WithLabelValues(s, "daystate_ineligible").Add(0)
		AnalyticsReadFallbackTotal.WithLabelValues(s, "filtered_over_budget").Add(0)
	}
}

// ─── PULSE-260: the ClickHouse day-state read path ───────────────────────────────────────────

var (
	// DaystateReadTotal counts every DASHBOARD_CH_DAYSTATE-eligible attempt by outcome:
	// served_state (every requested day already eligible, no on-demand build needed),
	// served_with_build (exactly one day — open or closed — built on demand before merging),
	// ineligible_shape (the request shape itself does not qualify — never reaches chdash at
	// all, counted at the decision layer, dashboard_engine_daystate.go), fallback_too_many_days
	// (more than one day needed an on-demand build), fallback_row_budget (the one day that did
	// exceeded the row-count cap), fallback_error (any other error from GetDashboardDaystate).
	DaystateReadTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_daystate_read_total",
		Help: "DASHBOARD_CH_DAYSTATE read-path attempts, by outcome",
	}, []string{"outcome"})

	// DaystateSharedBuildTotal counts the card readers' shared build answered from per-day state
	// (PULSE-331: the stats, series, list and goals arms, through sharedBuildOrDirect), by
	// outcome: served_state | fallback_ineligible (a requested day is not servable from state;
	// the raw build runs) | fallback_error (any other day-state error; the raw build runs). Its
	// own series, never DaystateReadTotal: that one is the dashboard route's read path, and
	// alerts and close-out measurements read its fallback_ineligible as that route's.
	DaystateSharedBuildTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_daystate_shared_build_total",
		Help: "Card readers' shared builds answered from per-day state, by outcome",
	}, []string{"outcome"})

	// DaystateCardReadTotal counts the narrow per-day-state reads of the /stats and /daily card
	// arms (PULSE-338, pulse-backend#1067), which answer the headline or one series grain without
	// merging the whole dashboard: card = stats | series; outcome = cached_build (an existing
	// shared build answered, nothing read) | served_state | fallback_ineligible | fallback_busy |
	// fallback_error (each fallback runs the shared build exactly as before). Warmed at zero in
	// this file's init (DaystateCardReadCards x DaystateCardReadOutcomes).
	DaystateCardReadTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_daystate_card_read_total",
		Help: "Narrow per-day-state reads of the stats and series card arms, by card and outcome",
	}, []string{"card", "outcome"})

	// DaystateCompareTotal is shadow mode's own comparison result, mirroring
	// DashboardEngineCompareTotal's label shape for the day-state engine specifically: equal |
	// mismatch | ingest_skew | ch_error | skipped_ineligible | skipped_busy (ingest_skew: a diff fully
	// explained by rows created after the earlier of the two answers' snapshots, classifyShadowSkew).
	DaystateCompareTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_daystate_compare_total",
		Help: "Shadow-mode comparisons of the day-state read path against the response actually served, by result",
	}, []string{"result"})

	// DaystateOnDemandBuildSeconds times the read path's own per-request single-day build
	// (daystate.Builder.BuildChunk run synchronously inside GetDashboardDaystate) — separated
	// from the merge/read latency so a creeping build cost is visible on its own axis, the same
	// DashboardEngineCHGateWaitSeconds-style separation this codebase already uses elsewhere.
	DaystateOnDemandBuildSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_daystate_on_demand_build_seconds",
		Help:    "Time the day-state read path spent building one day on demand before merging",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 20},
	})
)

// DaystateCardReadCards and DaystateCardReadOutcomes are DaystateCardReadTotal's whole label
// vocabulary, warmed at zero below so a first fallback is a 0→1 step, never a cell's birth.
var (
	DaystateCardReadCards    = []string{"stats", "series"}
	DaystateCardReadOutcomes = []string{"cached_build", "served_state", "fallback_ineligible", "fallback_busy", "fallback_error"}
)

func init() {
	for _, card := range DaystateCardReadCards {
		for _, outcome := range DaystateCardReadOutcomes {
			DaystateCardReadTotal.WithLabelValues(card, outcome).Add(0)
		}
	}
}

// HoldsVisibilityOn is CERBERUS_HOLDS_VISIBILITY as this process applied it: 1 when analytics reads
// hide every row of a held session (the default, Phase 3 read switch), 0 in the rollback state.
// Every process that renders visibility SQL (the server, pulse-daystate, the drift CronJob) must
// agree; a pod reporting 0 beside pods reporting 1 is a half-applied rollback (design
// 09-10-2026-phase3-conviction-holds-design.md §6.1).
var HoldsVisibilityOn = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "pulse_holds_visibility_on",
	Help: "1 when analytics reads hide every row of a held (convicted) session, 0 under CERBERUS_HOLDS_VISIBILITY=off",
})
