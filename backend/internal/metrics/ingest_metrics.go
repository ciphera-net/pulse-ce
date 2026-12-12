package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Phase 4 step 2 (an internal note §4A.1, §4A.7, §4A.8): accepted
// events written straight to ClickHouse (internal/ingestch), with ingest_spool in Postgres holding a
// batch while ClickHouse cannot take it. `target` is the ClickHouse table (events_shadow today).

// IngestCHRowsInserted counts rows ClickHouse acknowledged, by path: `live` (the flush's own insert)
// or `drain` (replayed from ingest_spool).
var IngestCHRowsInserted = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_ch_rows_inserted_total",
	Help: "Rows ClickHouse acknowledged from the ingest writer, by target table and path (live, drain)",
}, []string{"target", "path"})

// IngestCHInsertFailures counts failed insert attempts, by path and kind (server: ClickHouse raised
// an exception for the statement; timeout; network: anything else reaching it). A failed live insert
// is spooled; a failed drain leaves its rows spooled.
var IngestCHInsertFailures = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_ch_insert_failures_total",
	Help: "Failed ClickHouse insert attempts of the ingest writer, by target, path and kind",
}, []string{"target", "path", "kind"})

// EventsSpooled counts rows written to ingest_spool (§4A.1's pulse_events_spooled_total).
var EventsSpooled = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_events_spooled_total",
	Help: "Rows written to ingest_spool because ClickHouse could not take them, by target",
}, []string{"target"})

// IngestSpoolWriteFailures counts spool writes Postgres refused; the batch is then held in memory
// and retried (pulse_ingest_held_rows).
var IngestSpoolWriteFailures = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_spool_write_failures_total",
	Help: "ingest_spool writes that failed (the batch is held in memory and retried), by target",
}, []string{"target"})

// IngestSpoolDepth / IngestSpoolBatches / IngestSpoolOldestSeconds describe ingest_spool as each
// pod's drainer last read it (every 10 s). Every pod reads the same table, so alert on max().
var IngestSpoolDepth = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_ingest_spool_depth",
	Help: "Rows waiting in ingest_spool, by target (0 in steady state)",
}, []string{"target"})

var IngestSpoolBatches = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_ingest_spool_batches",
	Help: "Batches waiting in ingest_spool, by target",
}, []string{"target"})

var IngestSpoolOldestSeconds = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_ingest_spool_oldest_seconds",
	Help: "Age of the oldest batch in ingest_spool in seconds, by target (0 when empty)",
}, []string{"target"})

// IngestHeldRows is what one pod holds in memory because neither ClickHouse nor the spool took it.
var IngestHeldRows = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_ingest_held_rows",
	Help: "Rows held in memory by the ingest writer because ClickHouse and ingest_spool both failed, by target",
}, []string{"target"})

// IngestCHLost counts rows the ingest writer gave up on: queue_full (the lane's queue was full),
// hold_full (ClickHouse and the spool failed for longer than the memory bound), shutdown (still
// unwritten when the process stopped), panic (a bug in the conversion). Must stay 0.
var IngestCHLost = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_ch_lost_total",
	Help: "Rows the ClickHouse ingest writer gave up on, by target and reason (must stay 0)",
}, []string{"target", "reason"})

// IngestLanePanics counts panics recovered inside the lane, by where (submit, live, drain). A panic
// there never reaches the process: the group in flight is spooled (or counted lost) and the loop
// restarts. Any increase is a bug to read in the logs (the stack is logged with it).
var IngestLanePanics = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_ch_lane_panics_total",
	Help: "Panics recovered inside the ClickHouse ingest lane, by target and where (submit, live, drain)",
}, []string{"target", "where"})

// WarmIngestCH creates every cell for target, so an alert on a first failure sees a 0→1 step
// (warming_test.go explains why an unwarmed cell is a permanently silent alert).
func WarmIngestCH(target string) {
	for _, path := range []string{"live", "drain"} {
		IngestCHRowsInserted.WithLabelValues(target, path).Add(0)
		for _, kind := range []string{"server", "timeout", "network"} {
			IngestCHInsertFailures.WithLabelValues(target, path, kind).Add(0)
		}
	}
	EventsSpooled.WithLabelValues(target).Add(0)
	IngestSpoolWriteFailures.WithLabelValues(target).Add(0)
	IngestSpoolDepth.WithLabelValues(target).Set(0)
	IngestSpoolBatches.WithLabelValues(target).Set(0)
	IngestSpoolOldestSeconds.WithLabelValues(target).Set(0)
	IngestHeldRows.WithLabelValues(target).Set(0)
	for _, reason := range []string{"queue_full", "hold_full", "shutdown", "panic"} {
		IngestCHLost.WithLabelValues(target, reason).Add(0)
	}
	for _, where := range []string{"submit", "live", "drain", "state"} {
		IngestLanePanics.WithLabelValues(target, where).Add(0)
	}
}

// ── Phase 4 step 3 (§4A.3, §4A.7, §4A.9): freshness, accepted counter, drift check ──────────────────

// IngestWatermark is the acked_through of the last ingest_state row this pod WROTE, as Unix seconds:
// every batch formed before it (here, and in ingest_spool) is in ClickHouse. A failing write freezes
// it, so `time() - min by (target)` is how far behind a reader of that target would be
// (PulseIngestWatermarkStale). 0 until the first row is written.
var IngestWatermark = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_ingest_watermark_seconds",
	Help: "acked_through of the last pulse.ingest_state row this pod wrote, in Unix seconds, by target (0 before the first)",
}, []string{"target"})

// IngestStateWriteFailures counts freshness rows that could not be written.
var IngestStateWriteFailures = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_state_write_failures_total",
	Help: "pulse.ingest_state rows the ingest lane failed to write, by target",
}, []string{"target"})

// WarmIngestState creates target's freshness cells (a lane with a StateWriter).
func WarmIngestState(target string) {
	IngestWatermark.WithLabelValues(target).Set(0)
	IngestStateWriteFailures.WithLabelValues(target).Add(0)
	IngestLanePanics.WithLabelValues(target, "state").Add(0)
}

// IngestAcceptedFlushFailures counts flushes of the accepted counter that failed (or whose answer was
// lost); the flush is retried as formed, and applied exactly once.
var IngestAcceptedFlushFailures = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_ingest_accepted_flush_failures_total",
	Help: "ingest_accepted_daily flushes that failed (each is retried as formed and applied once)",
})

// IngestDriftMissingRows is the drift check's loss signal: the sum, per site and over every closed day
// whose last comparison found rows missing, of how many accepted events the target table does not
// hold. A day stays in it until a comparison finds it whole — also while it cannot be compared and
// after it has left the window (ingest_drift_days). Must be 0 (PulseIngestDriftLoss).
var IngestDriftMissingRows = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_ingest_drift_missing_rows",
	Help: "Accepted events missing from the ingest target table, over every closed day not yet found whole, by target (must be 0)",
}, []string{"target"})

// IngestDriftExcessRows is the harmless direction: rows the table holds beyond the accepted count (a
// pod that died before its last 10 s of counts were flushed).
var IngestDriftExcessRows = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_ingest_drift_excess_rows",
	Help: "Rows the ingest target table holds beyond the accepted count over the closed days last checked, by target",
}, []string{"target"})

// IngestDriftDaysChecked is how many closed days the last check compared (0 while none is due yet).
var IngestDriftDaysChecked = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_ingest_drift_days_checked",
	Help: "Closed days the last ingest drift check compared, by target",
}, []string{"target"})

// IngestDriftDaysUnverifiable is how many closed days the last check could not compare although they
// were due — a spooled batch that may carry their rows still there Grace after they settled. Must be
// 0 (PulseIngestDriftDayUnverifiable): a day is never skipped without a bound.
var IngestDriftDaysUnverifiable = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_ingest_drift_days_unverifiable",
	Help: "Closed days the last ingest drift check could not compare past their grace (a spooled batch may carry their rows), by target (must be 0)",
}, []string{"target"})

// IngestDriftLastSuccess is when the drift check last ran to completion (Unix seconds). It says the
// check is running, not that every day was compared: that is IngestDriftDaysUnverifiable.
var IngestDriftLastSuccess = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "pulse_ingest_drift_last_success_timestamp_seconds",
	Help: "When the ingest drift check last completed, in Unix seconds, by target",
}, []string{"target"})

// WarmIngestDrift creates target's drift cells. The last-success gauge starts at the process start
// so a check that never completes is seen as stale (PulseIngestDriftCheckStale) rather than absent.
func WarmIngestDrift(target string, start float64) {
	IngestDriftMissingRows.WithLabelValues(target).Set(0)
	IngestDriftExcessRows.WithLabelValues(target).Set(0)
	IngestDriftDaysChecked.WithLabelValues(target).Set(0)
	IngestDriftDaysUnverifiable.WithLabelValues(target).Set(0)
	IngestDriftLastSuccess.WithLabelValues(target).Set(start)
}

// Phase 4 step 7 (the cut, §4A.14): an engagement beacon's event key (site_id, timestamp) is resolved
// by id, because Postgres `events` no longer holds the event.

// IngestEventKeyResolutions counts beacon ids resolved, by source: `cache` (Redis, written by the
// eventbuffer's flush) or `clickhouse` (pulse.events by id inside the v7 id's instant).
var IngestEventKeyResolutions = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_event_key_resolutions_total",
	Help: "Engagement beacon event keys resolved after the ingest cut, by source (cache, clickhouse)",
}, []string{"source"})

// IngestEventKeyCacheFailures counts Redis round trips of the event key cache that failed, by op
// (write, read). A failure costs a ClickHouse lookup, never a beacon.
var IngestEventKeyCacheFailures = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_event_key_cache_failures_total",
	Help: "Failed Redis round trips of the engagement event key cache, by op (write, read)",
}, []string{"op"})

// WarmIngestCut creates the cut's cells at zero, so a rate() over them reads 0, not absent.
func WarmIngestCut() {
	for _, s := range []string{"cache", "clickhouse"} {
		IngestEventKeyResolutions.WithLabelValues(s)
	}
	for _, op := range []string{"write", "read"} {
		IngestEventKeyCacheFailures.WithLabelValues(op)
	}
}

// The demo site's fence (an internal note section 5b, E8): the demo
// site is synthetic and its generator writes the rows, so ingest answers an event addressed to it as accepted
// and stores nothing.

// IngestDemoSiteEvents counts events addressed to the demo site that ingest answered as accepted and did not
// store. A rate here is somebody posting to a domain that resolves nowhere: the demo site has no visitors.
//
// 🔴 Deliberately NOT a pulse_ingest_dropped_total reason. Every reason there is also queued as a per-site row
// that the recorder flushes into site_ingest_drops (internal/ingestdrops), and this fence writes nothing; a
// reason would also need the table's CHECK constraint and a place in the mapping site owners see
// (ingestdrops/causes.go). A plain counter is registered, and scrapeable at 0, from process start.
var IngestDemoSiteEvents = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_ingest_demo_site_events_total",
	Help: "Events addressed to the demo site that ingest answered as accepted and did not store",
})

// Which site an event's claimed domain names (an internal note): ingest
// takes the site registered under exactly that domain, else the one under its www twin (www.x.com <-> x.com), and
// refuses the event with a 404 when neither exists. Neither counter carries the domain: a label would grow with
// whatever anyone posts. The refused domains themselves are logged, bounded (api.unknownDomainLog).

// IngestUnknownDomainEvents counts events refused because no site is registered under their claimed domain or its
// www twin. Before 06-11-2026 nothing counted these at all: the refusal happens before any site is known, so neither
// pulse_ingest_dropped_total nor a site's own drop record could see it.
var IngestUnknownDomainEvents = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_ingest_unknown_domain_events_total",
	Help: "Events refused with 404 because no site is registered under their claimed domain or its www twin",
})

// IngestLoopbackOriginRefusals counts events refused with 403 because their Origin (or, without one, their Referer) is
// localhost or 127.0.0.1: a page on the visitor's own machine, such as a local copy of a website that carries the live
// tag. Until 16-11-2026 every site accepted them and stored them as the live site's visits; a development server still
// does (api.WithLoopbackOrigins). Like every other Origin/Referer refusal it is not a pulse_ingest_dropped_total
// reason, so it writes no site_ingest_drops row and shows nothing to the site's owner.
// Record: an internal note
var IngestLoopbackOriginRefusals = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_ingest_loopback_origin_refusals_total",
	Help: "Events refused with 403 because their Origin or Referer is localhost or 127.0.0.1 (a page on the visitor's own machine)",
})

// IngestWWWTwinResolutions counts events whose site was found through the www twin of their claimed domain, by which
// spelling the event claimed: `www` (it carried a www. the site's domain lacks, as the WordPress plugin's default
// domain did before 1.4.1) or `apex` (the other way round, as the tracker's auto-detected domain does for a site
// registered with www.). Counted at the lookup, so an event later refused for another reason counts too.
var IngestWWWTwinResolutions = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_www_twin_resolutions_total",
	Help: "Events whose site was found through the www twin of their claimed domain, by the spelling claimed (www, apex)",
}, []string{"claimed"})

// IngestSettingDrops counts events ingest answered as accepted and did not store because the site's own
// tracking-script settings turn them off (an internal note), by
// the setting: `dnt` / `gpc` (the browser sent the signal and the site respects it), `outbound`, `downloads`,
// `interactions`, `clicks`, `copy`, `forms` (that kind is switched off). The tracker applies the same settings, so a
// rate here is a script that does not: one cached before 14-11-2026, a copy a site serves itself, or a hard-coded
// interactions tag.
//
// 🔴 Deliberately NOT a pulse_ingest_dropped_total reason, for IngestDemoSiteEvents' reasons: this is Pulse doing
// what the site asked, and a reason there is also a site_ingest_drops row and a cause site owners are shown.
var IngestSettingDrops = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_setting_drops_total",
	Help: "Events answered as accepted and not stored because the site's tracking-script settings turn them off, by setting",
}, []string{"kind"})

// The site key (an internal note): a tag may carry its site's key beside the address
// (data-site-key), and ingest asks it only when the address alone would refuse the visit. None of these carries a
// site, a key or a host: a label would grow with whatever anyone posts.

// IngestSiteKeyResolutions counts events whose site was found by the key their tag carried, because the claimed
// domain named no site that admits the page: a tag without a domain on a subdomain, a tag pasted before the site's
// address was changed. Each is a visit that was refused before the key existed. Counted at the look-up, so an event
// later dropped for another reason counts too.
var IngestSiteKeyResolutions = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_ingest_site_key_resolutions_total",
	Help: "Events whose site was found by the site key their tag carried, where the claimed domain named no site that admits the page",
})

// IngestSiteKeyInvalid counts events that sent something as their site key that is not one (not a string, or not 16
// characters of 0-9a-f). The event is handled as if it carried no key; a damaged key never refuses a request.
var IngestSiteKeyInvalid = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_ingest_site_key_invalid_total",
	Help: "Events that sent a site key that is not one; they are handled as events without a key",
})

// IngestOriginRefusals counts events refused because their page (Origin, else Referer) is outside the address tree of
// a site that is known, by how the site was known for the record: `claim` (the claimed domain names it) or `key` (the
// tag's site key names it). Before 03-12-2026 only the loopback case of this refusal was counted
// (IngestLoopbackOriginRefusals, still counted beside this one), so a tag pasted on the wrong domain left no trace
// at all. A refusal for a site known only by its key is answered 404, as its unknown claim always was, and is
// counted in IngestUnknownDomainEvents too.
var IngestOriginRefusals = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_origin_refusals_total",
	Help: "Events refused because their page is outside the address tree of a known site, by how the site was known (claim, key)",
}, []string{"known"})

// IngestScriptSightings counts what the sightings recorder did with the page host of a refused event
// (internal/sitesightings): `other` (a public DNS name, recorded), `local` (a page on somebody's own machine or
// network, recorded as "localhost"), `not_kept` (a numbered public address, or not a DNS name) and `turned_away` (a
// bound of the recorder was reached: a flood, or a bound that is too small).
var IngestScriptSightings = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_ingest_script_sightings_total",
	Help: "Page hosts of refused events handed to the sightings recorder, by outcome (other, local, not_kept, turned_away)",
}, []string{"outcome"})

// IngestScriptSightingFlushFailures counts flushes of the sightings recorder that failed. The sightings are kept and
// retried, so one failure loses nothing; a rate means site_script_sightings is not being written.
var IngestScriptSightingFlushFailures = promauto.NewCounter(prometheus.CounterOpts{
	Name: "pulse_ingest_script_sighting_flush_failures_total",
	Help: "Failed flushes of the script sightings recorder (the sightings are kept for the next attempt)",
})

func init() {
	for _, claimed := range []string{"www", "apex"} {
		IngestWWWTwinResolutions.WithLabelValues(claimed).Add(0)
	}
	// * Scrapeable at 0 from process start: a rule written against a series that is absent matches nothing.
	for _, known := range []string{"claim", "key"} {
		IngestOriginRefusals.WithLabelValues(known).Add(0)
	}
	for _, outcome := range []string{"other", "local", "not_kept", "turned_away"} {
		IngestScriptSightings.WithLabelValues(outcome).Add(0)
	}
}
