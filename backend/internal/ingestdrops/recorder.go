// Package ingestdrops accumulates per-site counts of events refused at
// ingestion and flushes them to Postgres in batches.
//
// 🔑 WHY A RECORDER AND NOT A DIRECT WRITE. Every call site is on the ingest
// hot path — the busiest code in the product. A synchronous INSERT per dropped
// event would put a database round trip inside a request that has already
// decided to store nothing, which is exactly backwards: the cheap path would
// become the expensive one. Record() takes a mutex, increments a map entry and
// returns; the only I/O is one batched transaction per flush interval.
//
// Decision D5 (28-08-2026): the most robust, secure and stable choice for the
// long term — a Postgres table rather than a `site_id` label on the
// existing Prometheus counter, whose cardinality would then grow with the
// customer base permanently.
package ingestdrops

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Reason is the closed set of ways ingestion refuses an event.
//
// 🔴 OPERATOR-ONLY TAXONOMY. These slugs name internal decisions — `quarantined`
// names a Cerberus outcome — and must never be served to a site owner. The read
// path is mounted under /internal/admin and a route test pins it there. This is
// the same boundary the per-site quarantine STATS endpoint was found bypassing
// on 28-08-2026 while its sibling EVENTS endpoint correctly redacted it.
//
// The type is a defined string with no exported constructor, so a call site
// cannot pass an arbitrary value; the table's CHECK constraint is belt-and-
// braces behind it.
type Reason string

const (
	// ReasonRetiredEvent — a custom event name we no longer publish a script for.
	ReasonRetiredEvent Reason = "retired_event"
	// ReasonOverHardCeiling — the org is past 2x its purchased pageview limit.
	ReasonOverHardCeiling Reason = "over_hard_ceiling"
	// ReasonSiteRateLimit — the per-site ingest rate limit refused it (429).
	ReasonSiteRateLimit Reason = "site_rate_limit"
	// ReasonSessionRateLimit — the per-session ingest rate limit refused it (429).
	ReasonSessionRateLimit Reason = "session_rate_limit"
	// ReasonSessionDedup — a repeat of the same event name in a 100ms bucket.
	ReasonSessionDedup Reason = "session_dedup"
	// ReasonPageRuleExclude — a customer page rule excludes this path.
	ReasonPageRuleExclude Reason = "page_rule_exclude"
	// ReasonQuarantined — Cerberus quarantined it.
	ReasonQuarantined Reason = "quarantined"
	// ReasonTestTraffic — the event is flagged as test traffic.
	ReasonTestTraffic Reason = "test_traffic"

	// The bot filter's request rules (Cerberus v2, internal/botfilter): a PAGE VIEW filtered at
	// ingest, counted here and never stored (a filtered click or custom event is refused too, and
	// counted only in pulse_botfilter_filtered_total). One reason per rule, so the counts by rule are
	// kept without keeping the events (migration 278). Like quarantined, they are Pulse working
	// correctly and never a customer cause (causes.go); the Settings page shows their counts under the
	// rules' own names.
	ReasonBotKnownBot         Reason = "bot_known_bot"
	ReasonBotAutomation       Reason = "bot_automation"
	ReasonBotDatacenter       Reason = "bot_datacenter"
	ReasonBotImpossibleDevice Reason = "bot_impossible_device"
)

// BotReasons are the bot filter's request-rule reasons, in the order of its rules.
var BotReasons = []Reason{ReasonBotKnownBot, ReasonBotAutomation, ReasonBotDatacenter, ReasonBotImpossibleDevice}

// BotReason is the drop reason a request rule's filter is counted under: "bot_" and the rule's name.
// ok is false for a rule that only judges a visit once it is over (those hold a stored visit and drop
// nothing) and for None.
func BotReason(rule string) (Reason, bool) {
	r := Reason("bot_" + rule)
	for _, b := range BotReasons {
		if r == b {
			return r, true
		}
	}
	return "", false
}

// * key is the aggregation unit: the table's primary key (site, hour, reason), and the address the site had when
// * the event was refused, so a flush is one UPSERT per distinct key with no further grouping.
// *
// * 🔴 Why the address is in the key (04-12-2026). A count waits here for up to a flush interval, and longer when a
// * flush fails. A site's address can be changed until its first visit, and that change deletes the site's counts:
// * they say "requests for this address reach Pulse and are refused", which is no statement about the new address.
// * A count that was made before the change and written after it would put them back. So each count carries the
// * address it was made under, and the flush writes it only while the site still has that address
// * (database.Client.FlushIngestDrops).
type key struct {
	siteID     string
	host       string
	bucketHour time.Time
	reason     Reason
}

// * maxPendingKeys bounds memory when the database is unreachable. A flush
// * failure keeps its counts for the next attempt, so an outage lasting hours
// * would otherwise grow this map without limit. The bound is generous —
// * (sites x 8 reasons x hours of outage) — and hitting it is itself alerted,
// * because silently discarding the counter that exists to make silent drops
// * visible would be its own small joke.
const maxPendingKeys = 50_000

// Recorder accumulates drops in memory and flushes them on an interval.
//
// The zero value is not usable; call New.
type Recorder struct {
	db       flusher
	interval time.Duration

	mu      sync.Mutex
	pending map[key]int64
	// * overflowed records that maxPendingKeys was hit since the last flush, so
	// * the loss is reported once per flush rather than once per dropped count.
	overflowed bool
}

// * flusher is the slice of *database.Client this package needs, so tests drive
// * the recorder without a database.
type flusher interface {
	FlushIngestDrops(ctx context.Context, buckets []database.IngestDropBucket) (int, error)
}

// New creates a Recorder. A nil db makes Record a no-op, which is what keeps
// this feature off cleanly rather than panicking when it is not wired.
func New(db flusher, interval time.Duration) *Recorder {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &Recorder{db: db, interval: interval, pending: map[key]int64{}}
}

// Record counts one refused event for a site. host is the site's address as the request read it (Site.Domain):
// the count is stored only while the site still has it (see key).
//
// Safe on a nil *Recorder, so call sites need no nil check: a build with the
// feature unwired reads identically to one with it wired, minus the counter.
// It also increments the fleet-level Prometheus counter, so the two can never
// disagree about whether a drop happened — they are incremented together or
// not at all.
func (r *Recorder) Record(siteID, host string, reason Reason) {
	// * The Prometheus counter fires even when the per-site recorder is off.
	// * The fleet signal predates this table and must not become conditional on it.
	metrics.IngestDropped.WithLabelValues(string(reason)).Inc()

	if r == nil || r.db == nil || siteID == "" {
		return
	}

	k := key{siteID: siteID, host: host, bucketHour: time.Now().UTC().Truncate(time.Hour), reason: reason}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.pending[k]; !exists && len(r.pending) >= maxPendingKeys {
		r.overflowed = true
		return
	}
	r.pending[k]++
}

// Start runs the flush loop until ctx is cancelled, then flushes once more so a
// clean shutdown does not discard the current interval's counts.
func (r *Recorder) Start(ctx context.Context) {
	if r == nil || r.db == nil {
		slog.Info("ingest drop recorder disabled (no database)")
		return
	}
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	slog.Info("ingest drop recorder started", "interval", r.interval)
	for {
		select {
		case <-ctx.Done():
			// * Drain on shutdown with a fresh context — ctx is already
			// * cancelled, so reusing it would guarantee the final flush fails.
			flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			r.Flush(flushCtx)
			cancel()
			slog.Info("ingest drop recorder stopped")
			return
		case <-ticker.C:
			r.Flush(ctx)
		}
	}
}

// Flush writes the accumulated counts. Exported so a test can drive one cycle
// deterministically instead of waiting on a ticker.
//
// 🔴 ON FAILURE THE COUNTS ARE PUT BACK, NOT DISCARDED. FlushIngestDrops applies
// the whole batch in one transaction, so a failure leaves nothing applied and
// re-adding is exact rather than approximate. If it were per-row, re-adding
// would double-count everything the failed attempt had already written — the
// self-poisoning retry shape that pulse-backend #412 fixed elsewhere.
func (r *Recorder) Flush(ctx context.Context) {
	if r == nil || r.db == nil {
		return
	}

	r.mu.Lock()
	if len(r.pending) == 0 && !r.overflowed {
		r.mu.Unlock()
		return
	}
	batch := r.pending
	overflowed := r.overflowed
	r.pending = map[key]int64{}
	r.overflowed = false
	r.mu.Unlock()

	if overflowed {
		// * Loud, because this is the counter that exists to stop drops being invisible.
		slog.Error("ingest drop recorder overflowed; some per-site counts were discarded",
			"max_pending_keys", maxPendingKeys, "component", "ingestdrops")
		metrics.IngestDropRecorderOverflows.Inc()
	}
	if len(batch) == 0 {
		return
	}

	buckets := make([]database.IngestDropBucket, 0, len(batch))
	for k, n := range batch {
		buckets = append(buckets, database.IngestDropBucket{
			SiteID: k.siteID, Host: k.host, BucketHour: k.bucketHour, Reason: string(k.reason), Drops: n,
		})
	}

	if _, err := r.db.FlushIngestDrops(ctx, buckets); err != nil {
		slog.Error("failed to flush ingest drops; counts retained for next attempt",
			"error", err, "buckets", len(buckets), "component", "ingestdrops")
		metrics.IngestDropFlushFailures.Inc()

		r.mu.Lock()
		for k, n := range batch {
			if _, exists := r.pending[k]; !exists && len(r.pending) >= maxPendingKeys {
				r.overflowed = true
				continue
			}
			r.pending[k] += n
		}
		r.mu.Unlock()
		return
	}
}

// PendingKeys reports how many distinct buckets are waiting. Test-facing.
func (r *Recorder) PendingKeys() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}
