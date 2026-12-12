package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// TestCounterVecCellsAreWarmed is the regression test for the defect that blocked the
// 04-08-2026 alerting consolidation.
//
// WHAT IT PROTECTS. A CounterVec cell does not exist until something calls
// WithLabelValues on it. A Prometheus alert rule written against a series that does not
// exist matches nothing and is PERMANENTLY SILENT — and once the cell is finally created
// by the first real failure, its first observed sample is already 1, so increase() finds
// no rise and the rule stays silent even then. The failure mode is an alert that looks
// deployed, passes every review, and can never fire.
//
// This is not theoretical. A pre-flight query against live Prometheus on 04-08-2026 found
// pulse_events_flushed_total{status="failed"} absent while {status="success"} existed,
// which blocked shipping PulseEventFlushRowFailures. The same class of defect made
// increase(pulse_billing_alert_emails_total[18d]) undercount real alert volume by 93%.
//
// WHY THE EXPECTED SET IS WRITTEN OUT LONGHAND. It is deliberately NOT derived from the
// slices in pulse_metrics.go's init(). A test that ranges over the same list it is testing
// asserts only that a list equals itself and passes even when every warming call is
// deleted. Each label combination below is transcribed from the ALERT RULES that consume
// it (Infra/Kubernetes/workloads/prometheus/rules/pulse-app.yml and pending-rules/), so
// this test fails if the code and the rules drift apart in either direction.
//
// MUTATION-VERIFIED: deleting any single warming loop from pulse_metrics.go's init() makes
// this test fail with the corresponding label combination reported missing.
func TestCounterVecCellsAreWarmed(t *testing.T) {
	want := map[string][]map[string]string{
		// PULSE-338: the narrow day-state card reads; a first fallback must be a 0→1 step.
		"pulse_daystate_card_read_total": {
			{"card": "stats", "outcome": "cached_build"},
			{"card": "stats", "outcome": "served_state"},
			{"card": "stats", "outcome": "fallback_ineligible"},
			{"card": "stats", "outcome": "fallback_busy"},
			{"card": "stats", "outcome": "fallback_error"},
			{"card": "series", "outcome": "cached_build"},
			{"card": "series", "outcome": "served_state"},
			{"card": "series", "outcome": "fallback_ineligible"},
			{"card": "series", "outcome": "fallback_busy"},
			{"card": "series", "outcome": "fallback_error"},
		},
		"pulse_events_flushed_total": {
			{"status": "success"},
			{"status": "failed"}, // the cell that was absent in production
		},
		// Imported history on ClickHouse: PulseImportMirrorDrift (increase(...[15m]) > 0, critical)
		// must see the FIRST drift on either side as a 0→1 step.
		"pulse_import_mirror_drift_total": {
			{"side": "clickhouse"},
			{"side": "postgres"},
		},
		"pulse_event_flush_failures_total": {
			{"stage": "begin"},
			{"stage": "prepare"}, // the loss path that had neither alert nor metric
			{"stage": "commit"},
		},
		"pulse_retention_purge_failures_total": {
			{"step": "journey"},
			{"step": "bunny"},
			{"step": "pagespeed"},
			{"step": "event_deletion"}, // never warmed before 19-10-2026: absent in production
		},
		// One worker only since 04-08-2026 — internal/retention's duplicate copy of the
		// partition-drop logic was removed. `quarantine` is in the set because the rewritten
		// drop loop covers quarantined_events, which previously had no failure metric at all.
		//
		// ⚠️ THIS ENTRY IS THE ONE CASE WHERE THE LONGHAND SET ABOVE IS NOT ENOUGH, and it is
		// worth reading the reason before adding a table here. PulsePartitionDropFailing carries
		// no `table` selector, so there is no rule to transcribe a table list FROM — this entry
		// was therefore copied from pulse_metrics.go's warming loop, which is the one thing the
		// file header says not to do. `gsc_daily` joined partition.dropTargets() on 12-08-2026
		// and neither this list nor that one noticed for 85 days. The real invariant lives in
		// internal/partition's TestEveryDropTargetHasAWarmedCell, which compares the warmed cells
		// against dropTargets() — the producer — and so cannot agree with itself.
		// The finer Search Console tables' sync (migration 294), from the rule written with it
		// (pulse-search-console.yml, PulseGSCFineSyncFailing: increase of {outcome="failed"}).
		"pulse_gsc_fine_sync_total": {
			{"outcome": "ok"},
			{"outcome": "failed"},
		},
		// The daily index check (migration 295), from the rule written with it (pulse-search-console.yml,
		// PulseGSCIndexChecksFailing: increase of {outcome="error"}; quota is read beside it).
		"pulse_gsc_index_checks_total": {
			{"outcome": "ok"},
			{"outcome": "error"},
			{"outcome": "quota"},
		},
		"pulse_partition_drop_failures_total": {
			{"worker": "partition_manager", "table": "gsc"},
			{"worker": "partition_manager", "table": "gsc_countries"},
			{"worker": "partition_manager", "table": "gsc_devices"},
			{"worker": "partition_manager", "table": "gsc_daily"}, // absent in production until 05-11-2026
			{"worker": "partition_manager", "table": "gsc_totals"},
			{"worker": "partition_manager", "table": "gsc_rows"},
			{"worker": "partition_manager", "table": "quarantine"},
		},
		// "no address on file" is deliberately NOT outcome="failed" — see
		// relay.ErrRecipientUnknown. Warmed so the distinction is visible from
		// the first scrape rather than from the first occurrence.
		// Transcribed from deploy/billing-integrity-rules.yml (F-A31 delivery
		// rules). The failed cells are the load-bearing ones: a Relay outage is
		// precisely when the first-ever failure must read as a 0→1 step.
		"pulse_billing_invoice_emails_total": {
			{"outcome": "sent"},
			{"outcome": "failed"},
			{"outcome": "skipped_recipient_unknown"},
			{"outcome": "skipped_suppressed"},
			{"outcome": "skipped_no_owner"},
		},
		"pulse_billing_dunning_emails_total": {
			{"outcome": "sent"},
			{"outcome": "failed"},
			{"outcome": "skipped_no_owner"},
			{"outcome": "skipped_recipient_unknown"},
		},
		// Transcribed from rules/pulse-notifications.yml (S12): the swap from
		// raw `> 0` to increase() is only sound because every cell exists
		// from the first scrape. `terminal` is the load-bearing one — a
		// producer bug must read as a 0→1 step, not as a series appearing
		// with its first sample already 1. `drained` partitions drain-worker
		// successes out of `ok` (the chokepoint already counted the spool as
		// `transient`; re-counting under `ok` would double-count the event).
		"pulse_iris_produce_total": {
			{"outcome": "ok"},
			{"outcome": "duplicate"},
			{"outcome": "transient"},
			{"outcome": "terminal"},
			{"outcome": "drained"},
		},
		// Transcribed from internal/installsilent/job.go's three switch arms
		// plus its error path — NOT from the slice in init(), per the note
		// above. The notifier shipped 14-09-2026 with none of these warmed and
		// the omission was found by querying live Prometheus, which returned an
		// empty result for the whole metric while the job had already recorded
		// a shadow decision on staging.
		// `error` is the cell PulseInstallSilentNotifierStale's description
		// names as the first thing to check; `silent_before_floor` and
		// `recovered_before_floor` are how the NOT_BEFORE floor proves it
		// suppressed something rather than never having been consulted.
		// Transcribed from internal/rejectedevents/job.go's switch arms plus its
		// error and clear paths. `cleared` is the one worth naming: an episode
		// ending is announced to nobody, so this cell is the ONLY place it is
		// visible, and an absent series would make "no episode has ever cleared"
		// and "this metric does not exist" the same reading.
		"pulse_rejected_events_decisions_total": {
			{"decision": "produced"},
			{"decision": "shadow"},
			{"decision": "before_floor"},
			{"decision": "cleared"},
			{"decision": "error"},
		},
		// No rule reads pulse_data_import_steps_total any more (PulseDataImportStuck reads the
		// per-import pulse_data_import_stalled gauge), but dashboards chart increase() of
		// `applied`, which an unwarmed cell would under-report from the first page on.
		"pulse_data_import_steps_total": {
			{"outcome": "applied"},
		},
		// No rule reads it (M6-h, PULSE-113), but its whole use is a dashboard's increase(): the
		// first place-name miss after a geo-database update must read as a 0→1 step.
		"pulse_data_import_place_name_miss_total": {
			{"dimension": "region"},
			{"dimension": "city"},
		},
		// Transcribed from deploy/data-import-rules.yml: PulseDataImportRevokeAbandoned reads
		// increase() of `abandoned`. The first credential ever given up on must read as a 0→1
		// step, or the alert that exists for it never fires.
		"pulse_data_import_revocations_total": {
			{"outcome": "abandoned"},
		},
		"pulse_install_silent_decisions_total": {
			{"decision": "silent_produced"},
			{"decision": "silent_shadow"},
			{"decision": "silent_before_floor"},
			{"decision": "recovered_produced"},
			{"decision": "recovered_shadow"},
			{"decision": "recovered_before_floor"},
			{"decision": "error"},
		},
		// Transcribed from installsilent's measureQuietThresholds (changed, unchanged) and RunOnce's error path.
		"pulse_install_silent_thresholds_total": {
			{"outcome": "changed"},
			{"outcome": "unchanged"},
			{"outcome": "error"},
		},
		// The demo-site generator (PUL-34 PR 3b), transcribed from the worker's four tick outcomes
		// (plan §5) and from the tables its writers fill (plan §4), not from DemoSiteTickOutcomes and
		// DemoSiteTables. A tick that errors or panics for the first time must be a 0→1 step, and the
		// stale-generator rule (deploy/demo-site-rules.yml) is read next to these counters.
		"pulse_demosite_ticks_total": {
			{"outcome": "ok"},
			{"outcome": "error"},
			{"outcome": "panic"},
			{"outcome": "lock_busy"},
		},
		"pulse_demosite_rows_written_total": {
			{"table": "events"},
			{"table": "event_engagement"},
			{"table": "uptime_checks"},
			{"table": "uptime_incidents"},
			{"table": "uptime_daily_stats"},
			{"table": "performance_checks"},
			{"table": "site_captures"},
			{"table": "gsc_daily"},
			{"table": "gsc_data"},
			{"table": "gsc_countries"},
			{"table": "gsc_devices"},
			{"table": "gsc_totals"},
			{"table": "gsc_rows"},
			{"table": "gsc_index_checks"},
			{"table": "bing_daily"},
			{"table": "bunny_data"},
		},
		// PUL-37: the identity-key and refresh-rule alerts (deploy/identity-keys-rules.yml,
		// identity-keys-idle-rules.yml). Transcribed from the rules: the split alert reads
		// failopen, conflict, reasserted and undecryptable; the idle alert created, adopted,
		// failopen and local; the refresh-rule alert error and write_error. The rest are the
		// healthy outcomes the suites assert stay silent.
		"pulse_identity_daykey_total": {
			{"outcome": "created"}, {"outcome": "adopted"}, {"outcome": "republished"}, {"outcome": "published"},
			{"outcome": "conflict"}, {"outcome": "reasserted"}, {"outcome": "failopen"}, {"outcome": "undecryptable"},
			{"outcome": "local"},
		},
		"pulse_reload_guard_total": {
			{"outcome": "deduped"}, {"outcome": "passed"}, {"outcome": "error"}, {"outcome": "aborted"},
			{"outcome": "write_error"},
		},
		"pulse_identity_anchor_inherited_ids_total": {{"ids": "changed"}, {"ids": "unchanged"}},
	}

	got, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}

	// name -> set of label-fingerprints actually registered
	present := map[string]map[string]bool{}
	for _, mf := range got {
		set := map[string]bool{}
		for _, m := range mf.GetMetric() {
			fp := ""
			for _, lp := range m.GetLabel() {
				fp += lp.GetName() + "=" + lp.GetValue() + ";"
			}
			set[fp] = true
		}
		present[mf.GetName()] = set
	}

	for name, combos := range want {
		set, ok := present[name]
		if !ok {
			t.Errorf("metric %s is not registered at all", name)
			continue
		}
		for _, labels := range combos {
			// Fingerprint in the same order the gatherer emits: labels are sorted by name.
			fp := ""
			for _, k := range sortedKeys(labels) {
				fp += k + "=" + labels[k] + ";"
			}
			if !set[fp] {
				t.Errorf("%s{%s} is NOT warmed — a rule against it would be permanently silent", name, fp)
			}
		}
	}
}

// TestPlainCollectorsExistWithoutWarming documents the distinction that makes the warming
// above necessary only for *Vec types: a plain Counter or Gauge is registered — and
// therefore scrapeable at 0 — from process start, with no warming call needed.
//
// If this ever fails it means one of these was changed to a *Vec, at which point it needs
// warming and an entry in TestCounterVecCellsAreWarmed above.
func TestPlainCollectorsExistWithoutWarming(t *testing.T) {
	forEachName := map[string]bool{
		"pulse_billing_state_divergence_total":    false,
		"pulse_mollie_journal_missing":            false,
		"pulse_mollie_fee_invoice_failures_total": false,
		// The gauges PulseDataImportStuck reads, plus the quota counter.
		"pulse_data_import_active":              false,
		"pulse_data_import_expiry_overdue":      false,
		"pulse_data_import_stalled":             false,
		"pulse_data_import_revocations_overdue": false,
		"pulse_data_import_abandon_overdue":     false,
		"pulse_data_import_quota_waits_total":   false,
		// The demo site's ingest fence counts on a plain counter, not a drop reason: it must be
		// scrapeable at 0 from process start, so a first forged event reads as a 0→1 step.
		"pulse_ingest_demo_site_events_total": false,
		// The demo-site generator's two plain collectors (PUL-34 PR 3b): the heartbeat the stale rule reads
		// (0 on every pod that does not run the worker, which the rule's `> 0` guard is for) and the
		// backfill's remaining days.
		"pulse_demosite_last_success_timestamp_seconds": false,
		"pulse_demosite_backfill_days_remaining":        false,
		// The never-succeeded rule's other half: 0 from process start, 1 once a server boots with the flag on.
		"pulse_demosite_enabled": false,
		// PUL-37: the gauges PulseIdentityDayKeysUnpublished and PulseIdentityDayKeyClockSkew read, and
		// the held-keys count; 0 from process start, before any store exists.
		"pulse_identity_daykeys_unpublished":             false,
		"pulse_identity_daykey_redis_clock_skew_seconds": false,
		"pulse_identity_daykeys_held":                    false,
	}

	got, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, mf := range got {
		if _, tracked := forEachName[mf.GetName()]; tracked {
			if len(mf.GetMetric()) != 1 {
				t.Errorf("%s should expose exactly one unlabelled series, got %d", mf.GetName(), len(mf.GetMetric()))
			}
			forEachName[mf.GetName()] = true
		}
	}
	for name, seen := range forEachName {
		if !seen {
			t.Errorf("%s is not registered — it must be scrapeable at 0 from process start", name)
		}
	}
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// insertion sort — tiny maps, avoids pulling in sort for one call site
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// TestWarmAnalyticsReadCreatesEveryCell pins the router's warmed cells, written out longhand
// from the label values routeRead and runCHReadShadowCompare emit (internal/database
// chread_dispatch.go), not derived from WarmAnalyticsRead's own slices, so deleting a warming
// loop or a label makes it fail.
func TestWarmAnalyticsReadCreatesEveryCell(t *testing.T) {
	WarmAnalyticsRead([]string{"warm_test_surface"})
	want := map[string][]map[string]string{
		"pulse_analytics_read_total": {
			{"surface": "warm_test_surface", "engine": "postgres", "result": "ok"},
			{"surface": "warm_test_surface", "engine": "postgres", "result": "error"},
			{"surface": "warm_test_surface", "engine": "postgres", "result": "fallback_ok"},
			{"surface": "warm_test_surface", "engine": "postgres", "result": "fallback_error"},
			{"surface": "warm_test_surface", "engine": "clickhouse", "result": "ok"},
			{"surface": "warm_test_surface", "engine": "clickhouse", "result": "error"},
		},
		"pulse_analytics_read_compare_total": {
			{"surface": "warm_test_surface", "result": "equal"},
			{"surface": "warm_test_surface", "result": "mismatch"},
			{"surface": "warm_test_surface", "result": "ingest_skew"},
			{"surface": "warm_test_surface", "result": "ch_error"},
			{"surface": "warm_test_surface", "result": "skipped_busy"},
			{"surface": "warm_test_surface", "result": "skipped_live_busy"},
		},
		"pulse_analytics_read_seconds": {
			{"surface": "warm_test_surface", "engine": "postgres"},
			{"surface": "warm_test_surface", "engine": "clickhouse"},
		},
		// The two shapes routeRead answers from Postgres without counting a failure: per-day state
		// could not answer (PULSE-346), and a filtered range over the cap over the raw build's
		// budget (PUL-17, ruling Q5 Stage 1). A first one must be a 0→1 step.
		"pulse_analytics_read_fallback_total": {
			{"surface": "warm_test_surface", "reason": "daystate_ineligible"},
			{"surface": "warm_test_surface", "reason": "filtered_over_budget"},
		},
		// The class of a read told to wait for an import's ClickHouse copy (database.ImportedNotReadyClass,
		// spelled longhand: this package cannot import it; the database package's own test pins the
		// spelling). A first one must be a 0→1 step.
		"pulse_analytics_read_error_total": {
			{"surface": "warm_test_surface", "class": "imported_not_ready"},
		},
	}
	got, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	present := map[string]map[string]bool{}
	for _, mf := range got {
		set := map[string]bool{}
		for _, m := range mf.GetMetric() {
			fp := ""
			for _, lp := range m.GetLabel() {
				fp += lp.GetName() + "=" + lp.GetValue() + ";"
			}
			set[fp] = true
		}
		present[mf.GetName()] = set
	}
	for name, combos := range want {
		for _, labels := range combos {
			fp := ""
			for _, k := range sortedKeys(labels) {
				fp += k + "=" + labels[k] + ";"
			}
			if !present[name][fp] {
				t.Errorf("%s{%s} is not warmed", name, fp)
			}
		}
	}
}

// TestWarmDashboardSharedBuildCreatesEveryCell pins WarmDashboardSharedBuild's own promise — every
// REAL outcome of chdash.SharedBuildStore's cache is warmed at zero at boot — written out longhand
// from the actual call sites that record a pulse_dashboard_shared_build_total outcome
// (internal/analytics/chdash/shared_build.go's GetOrBuild: "hit"/"miss_build_ok"/
// "miss_build_error"/"joined"/"joined_error", and evictLocked: "evicted"), not from
// WarmDashboardSharedBuild's own label slice — a test that ranges over the same list it is testing
// asserts only that the list equals itself and passes even when a warming entry is deleted.
// "evicted" is the one PULSE-282 Track A added without adding it here: it is the only label chdash
// ever records that this warmer, and its own doc-comment's outcome enumeration, both omitted.
// "joined_error" (F4 review major finding 3) is a singleflight follower sharing a failed leader
// build — GetOrBuild's own doc comment on it.
func TestWarmDashboardSharedBuildCreatesEveryCell(t *testing.T) {
	WarmDashboardSharedBuild()
	want := []map[string]string{
		{"result": "hit"},
		{"result": "miss_build_ok"},
		{"result": "miss_build_error"},
		{"result": "joined"},
		{"result": "joined_error"},
		{"result": "evicted"}, // evictLocked's own outcome — the cache's sixth real result
	}
	got, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	present := map[string]bool{}
	for _, mf := range got {
		if mf.GetName() != "pulse_dashboard_shared_build_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			fp := ""
			for _, lp := range m.GetLabel() {
				fp += lp.GetName() + "=" + lp.GetValue() + ";"
			}
			present[fp] = true
		}
	}
	for _, labels := range want {
		fp := ""
		for _, k := range sortedKeys(labels) {
			fp += k + "=" + labels[k] + ";"
		}
		if !present[fp] {
			t.Errorf("pulse_dashboard_shared_build_total{%s} is not warmed — its first real occurrence would also be its cell's birth, so increase() over a deploy boundary would lie", fp)
		}
	}
}
