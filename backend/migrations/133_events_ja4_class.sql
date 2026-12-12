-- ja4_class: the shape of the TLS handshake, derived at the edge — the first signal in this
-- pipeline the client does not author.
--
-- WHY THIS COLUMN EXISTS. Every field EventSignals reasons over today is self-reported by whatever
-- sent the request: the User-Agent string, screen dimensions, Accept-Language, the timezone, and
-- the client-computed human_signals bitmask. The two exceptions (is_datacenter, country) are
-- derived from an IP that IPWiperMiddleware then destroys. That is the structural reason a session
-- which simply reports nothing is unconvictable under the two-family quorum: silence withholds
-- every family at once.
--
-- A JA4 fingerprint is computed by bunny.net from the TLS ClientHello, before any application data
-- exists to lie in, and forwarded to origin as the CDN-JA4 header. A caller cannot choose it
-- without changing what its TLS library actually does.
--
-- MEASURED 12-08-2026 against the live staging collector, because bunny.net's documentation states
-- the header exists but says nothing about plan tier, Shield gating, or whether a caller-supplied
-- value survives the edge:
--
--   curl (default)          t13d4907h2_0d8feac7bc37_7395dae3b2f3
--   curl --tls-max 1.2      t12d4605h2_85626a9a5f7f_72d5d7dee592   entirely different hash
--   curl --http1.1          t13d4907h1_0d8feac7bc37_7395dae3b2f3   ALPN field flips h2 -> h1
--   curl -H 'CDN-JA4: ...'  t13d4907h2_0d8feac7bc37_7395dae3b2f3   forgery OVERWRITTEN, twice
--
-- The third line is the one that matters for trust, and the fourth is the one that matters for
-- safety. Together with `ingress-origin-auth-enforce` (a request that did not come through Bunny is
-- 403'd at Traefik before it reaches this process), the header rests on the same infrastructure
-- guarantee X-Bunny-Client-IP already rests on. It is NOT deleted at ingress the way
-- X-Forwarded-For is, because deletion cannot distinguish Bunny's value from a caller's — the edge
-- overwrite is what makes that unnecessary, and it was verified rather than assumed.
--
-- WHAT IS STORED IS A CLASS, NOT A FINGERPRINT. The raw JA4 is a property of the TLS stack, so
-- millions of visitors running the same browser build share one — but it is still higher entropy
-- than anything else on this row, and this is a cookieless product. Only one of five category words
-- is persisted, derived in Go from the first component (JA4_a) and never the two hash components.
-- The raw header is a local string in the handler: never assigned to database.Event, never entering
-- the buffer, never reaching an INSERT, never logged, never a metric label. Same discipline as the
-- raw User-Agent behind ua_class.
--
-- THE VOCABULARY IS DESCRIPTIVE, NOT ACCUSATORY, and nothing convicts on it in this migration. It
-- ships in shadow: emitted, counted, and accumulating, exactly as the C1 sweep did. `no_alpn` is
-- the value with real detection potential (no mainstream browser omits ALPN), and it is precisely
-- the value most likely to also describe a corporate TLS-inspecting middlebox in front of a real
-- person. It may not become a sole conviction signal without a measured population behind it. The
-- is_datacenter false positive is the standing lesson here.
--
-- NULL IS NO-EVIDENCE, NEVER INNOCENCE. Nothing is backfilled and there is no default:
--
--   ja4_class IS NULL AND signal_rev IS NULL      row predates this migration; never derived
--   ja4_class IS NULL AND signal_rev IS NOT NULL  the derivation RAN and produced nothing. Two
--                                                 causes, and they are separable because the second
--                                                 is a stable per-site fact: either the site has
--                                                 collect_device_info off, or no CDN-JA4 header was
--                                                 on the request. Disambiguate by joining
--                                                 sites.collect_device_info.
--   ja4_class = 'unknown'                         a header was present and did not parse
--
-- The middle state is load-bearing and will be non-empty. Beyond the opted-out sites it is every
-- request that reached the origin by a path other than the Bunny edge — which is the interesting
-- case, not the boring one. A rule reading NULL as "clean" would score exactly the traffic that
-- skipped the CDN as the safest traffic on the site.
--
-- GATED ON collect_device_info, the same setting as ua_class. This is a fact about the visitor's
-- client software, and it does not become a different kind of fact because the CDN observed it
-- rather than our script. A customer who switched device-info collection off must not silently
-- start receiving a TLS-stack class instead.
--
-- TEXT with no ENUM and no CHECK, following ASNClass and ReferrerSource: the value is enforced by
-- classify.JA4Class.Valid(), an invalid derivation stores NULL, and metrics.CerberusInvalidClass
-- fires so the failure is visible instead of being a row nobody can interpret.

SET lock_timeout = '5s';

-- Nullable, no default: instant on PostgreSQL 11+, and propagates to every existing partition of
-- the events parent without a rewrite.
ALTER TABLE events ADD COLUMN IF NOT EXISTS ja4_class TEXT;

-- BOTH TABLES, IN THE SAME MIGRATION, AND THIS IS NOT OPTIONAL. The event-column registry in
-- internal/database/eventcols.go generates the INSERT for `events` AND for `quarantined_events`
-- from the same literal — that is the entire reason it exists. Adding a registry entry therefore
-- adds a column to the quarantine INSERT too, and shipping this migration without the line below
-- would take down the pre-storage quarantine path with a "column does not exist" on the first
-- convicted event, while ordinary ingest carried on looking healthy.
--
-- TestInsertSQL_Golden is what surfaces the coupling: it diffs both generated statements, so the
-- second table appears in the diff whether or not the author was thinking about it.
ALTER TABLE quarantined_events ADD COLUMN IF NOT EXISTS ja4_class TEXT;

COMMENT ON COLUMN events.ja4_class IS
    'Edge-derived TLS handshake shape (browser_modern|browser_legacy|no_alpn|no_sni|unknown) from '
    'bunny.net CDN-JA4. NULL = no header observed, which is NOT innocence. Never a raw fingerprint.';

COMMENT ON COLUMN quarantined_events.ja4_class IS
    'Mirror of events.ja4_class — the quarantine INSERT is generated from the same column registry.';
