-- 166_site_ingest_drops.sql
--
-- Per-site visibility into events that reached ingestion and were deliberately
-- NOT stored. Decision D5 (28-08-2026): build it the most robust, most
-- secure and most stable way for the long term.
--
-- WHY THIS IS A TABLE AND NOT A PROMETHEUS LABEL. `pulse_ingest_dropped_total`
-- already exists and is labelled by REASON only. The obvious fix — add a
-- `site_id` label — was rejected because Prometheus cardinality would then grow
-- with the customer base, permanently, for a question that is asked
-- occasionally by one operator about one site. Postgres is the right store for
-- a per-tenant fact; Prometheus keeps the fleet-level signal it already has.
--
-- 🔑 WHAT THIS ANSWERS THAT NOTHING ELSE COULD. `install_status` on a site
-- cannot distinguish "the script was never installed" from "events are
-- arriving and being rejected" — both read as absence. This table is the
-- difference between those two, per site, and it is the most common support
-- question there was no instrument for.
--
-- 🔴 TWO OF THE EIGHT DROP PATHS CURRENTLY EMIT NO SIGNAL AT ALL. The per-site
-- and per-session rate limits (`events.go` CheckSiteLimit / CheckSessionLimit)
-- return 429 and increment NOTHING: `metrics.RateLimitBlocked` was declared for
-- exactly this and is never called anywhere in the repo, so
-- `pulse_ratelimit_blocked_events_total` has read zero for its whole life and
-- would be read as "nothing is being rate-limited". They are recorded here as
-- `site_rate_limit` and `session_rate_limit`, and the Prometheus counter is
-- wired at the same time.
--
-- ── SHAPE ─────────────────────────────────────────────────────────────────
--
-- HOURLY UTC BUCKETS, RESOLVED TO SITE-LOCAL DAYS AT READ TIME. This is the
-- deliberate opposite of `daily_stats`, and the reason is that table's standing
-- landmine: its rows are bucketed by the timezone the site had WHEN THE ROW WAS
-- WRITTEN, so a per-site timezone change silently re-buckets all of its
-- history. Storing the instant and converting on read means a timezone change
-- re-reads correctly and needs no recompute — the same conclusion the uptime
-- rebuild reached the hard way (22-08-2026: "the conversion was by RECOMPUTE
-- from raw-check instants, never relabeling").
--
-- An hour is fine-grained enough to resolve any timezone offset, including the
-- 30- and 45-minute ones, and coarse enough that a busy site produces at most
-- 24 x 8 = 192 rows a day.
--
-- ── THE REASON SET IS CLOSED, AND INTERNAL ────────────────────────────────
--
-- The CHECK enumerates the reasons on purpose. It is belt-and-braces — the Go
-- side has a closed `ingestdrops.Reason` type whose only values are the
-- declared constants, so an arbitrary string cannot reach here — but a typo in
-- a new call site would otherwise quietly create a ninth class of row that
-- every existing query ignores.
--
-- 🔴 THIS TAXONOMY IS OPERATOR-ONLY AND MUST NEVER REACH A CUSTOMER ROUTE.
-- `quarantined` in particular names a Cerberus outcome. Publishing these slugs
-- to a site owner is the exact disclosure that the per-site quarantine STATS
-- endpoint was found leaking on 28-08-2026 while its sibling EVENTS endpoint
-- correctly redacted them. The read path for this table is mounted under
-- /internal/admin (Warden only), and there is a route test that pins it.
--
-- ── RETENTION ─────────────────────────────────────────────────────────────
--
-- 90 days, swept by internal/retention/ingest_drops_purge.go, matching
-- uptime_checks and api_key_usage. It is deliberately NOT tied to
-- sites.data_retention_months: that setting governs VISITOR data, and a drop
-- counter holds no visitor — it is an aggregate count with no session id, no
-- path, no address and no user agent. Being listed here rather than left
-- unbounded is itself the point; the 28-08-2026 retention review found nine
-- tables growing forever because nobody wrote the sweep with the table.
--
-- ROLLBACK. rollback/166_site_ingest_drops.sql drops the table. The loss is
-- operational counters only — no customer-visible data, nothing derived from.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS site_ingest_drops (
	site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	-- The UTC hour the drops happened in, truncated. Never a local day.
	bucket_hour TIMESTAMPTZ NOT NULL,
	reason TEXT NOT NULL CHECK (reason IN (
		'retired_event',
		'over_hard_ceiling',
		'site_rate_limit',
		'session_rate_limit',
		'session_dedup',
		'page_rule_exclude',
		'quarantined',
		'test_traffic'
	)),
	-- Monotonic within a bucket. The flusher ADDS to this, so a bucket is only
	-- ever revised upward and a re-run of the same flush is not idempotent —
	-- which is why a flush batch is one transaction (see the Go doc comment).
	drops BIGINT NOT NULL CHECK (drops > 0),
	PRIMARY KEY (site_id, bucket_hour, reason)
);

COMMENT ON TABLE site_ingest_drops IS
	'Per-site counts of events refused at ingestion, in hourly UTC buckets resolved to site-local days at read time. Operator-only: the reason slugs are the internal drop taxonomy and must never be served to a site owner.';

COMMENT ON COLUMN site_ingest_drops.bucket_hour IS
	'UTC hour, truncated. Deliberately NOT a site-local day — see the daily_stats re-bucketing landmine described in the migration header.';

-- The retention sweep scans by age across all sites, so it needs a
-- bucket_hour-leading index; the primary key is site-leading and cannot serve it.
CREATE INDEX IF NOT EXISTS idx_site_ingest_drops_bucket_hour
	ON site_ingest_drops (bucket_hour);
