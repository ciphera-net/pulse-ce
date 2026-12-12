package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventbuffer"
	"github.com/ciphera/pulse-backend/internal/eventname"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/geoip"
	"github.com/ciphera/pulse-backend/internal/identityanchor"
	"github.com/ciphera/pulse-backend/internal/identitykey"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
	"github.com/ciphera/pulse-backend/internal/ingestnorm"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/ratelimit"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/ciphera/pulse-backend/internal/realtimehub"
	"github.com/ciphera/pulse-backend/internal/sendonce"
	"github.com/ciphera/pulse-backend/internal/sitesightings"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// * sessionSecret is the LEGACY master for the daily session salts and the visitor
// * salts: cfg.LocalSecret, which in production is JWT_SECRET. Set at startup via
// * SetSessionSecret. Same secret + same date = same salt.
var sessionSecret string

// * identitySecret is the DEDICATED identity-hashing master (SEC-10,
// * IDENTITY_HASH_SECRET). It hashes every identity period that STARTS on or after
// * identityCutoverDay in the site's own calendar; earlier periods keep the legacy
// * master, so no period ever changes key halfway. Empty = legacy master throughout.
var identitySecret string

// * identityCutoverDay is the site-local civil day 2026-10-01 (ruling
// * 30-09-2026: switch at each site's own start of October). The month secret for
// * October onwards, and any custom visitor window starting on or after that day,
// * derive from identitySecret. A site already past its 1 October midnight at deploy
// * time loses continuity only for identities first seen between that midnight and
// * the deploy; that cost was accepted. Instrument boundary: see
// * an internal note
var identityCutoverDay = civilDayNumber(time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC))

// * dailyKeysFromDay is the site-local civil day 2026-10-27 (PUL-37, 25-10-2026: a visitor is
// * identified for one day, not a month, under random keys deleted when each day ends). From each site's own midnight starting that day, session_id is hashed under the
// * site-day's random key (internal/identitykey) and no visitor_id is written, whatever the
// * site's stored identity window; earlier days keep the masters above, so no day changes key
// * halfway. Not an env var: a dropped env var would silently bring monthly identities back.
// * A var rather than a const only so a test can pin the regime it tests instead of reading
// * the wall clock. Instrument boundary: an internal note
var dailyKeysFromDay = civilDayNumber(time.Date(2026, time.October, 27, 0, 0, 0, 0, time.UTC))

// * dailyKeysActive reports whether a site-local instant hashes under the daily keys.
func dailyKeysActive(localNow time.Time) bool {
	return civilDayNumber(localNow) >= dailyKeysFromDay
}

// * identityDayKeys is the Redis-backed store main sets before serving (SetIdentityDayKeys).
// * Without one (tests, a development machine) a process-local store answers, counted
// * `local` on pulse_identity_daykey_total so production can never run on it unnoticed.
var (
	identityDayKeys      *identitykey.Store
	localDayKeys         *identitykey.Store
	localDayKeysInitOnce sync.Once
)

// * SetIdentityDayKeys sets the store every identity from dailyKeysFromDay is hashed under.
func SetIdentityDayKeys(s *identitykey.Store) {
	identityDayKeys = s
}

func dayKeys() *identitykey.Store {
	if identityDayKeys != nil {
		return identityDayKeys
	}
	localDayKeysInitOnce.Do(func() { localDayKeys = identitykey.New(nil, nil) })
	return localDayKeys
}

// * SetSessionSecret sets the legacy identity-hashing master.
func SetSessionSecret(secret string) {
	sessionSecret = secret
}

// * SetIdentitySecret sets the dedicated identity-hashing master (SEC-10).
func SetIdentitySecret(secret string) {
	identitySecret = secret
}

// * identityMaster is the master for an identity period that starts on the site-local
// * civil day periodStartDay. Keyed to the period's START, never to "now", so a period
// * keeps one key for its whole life.
func identityMaster(periodStartDay int) []byte {
	if identitySecret != "" && periodStartDay >= identityCutoverDay {
		return []byte(identitySecret)
	}
	return []byte(sessionSecret)
}

// * visitorWindowStartDay is the site-local civil day the visitor window containing
// * localNow starts on (the 1st of the month for the default calendar window).
func visitorWindowStartDay(localNow time.Time, windowDays int) int {
	if windowDays <= 0 {
		y, m, _ := localNow.Date()
		return civilDayNumber(time.Date(y, m, 1, 0, 0, 0, 0, time.UTC))
	}
	return floorDiv(civilDayNumber(localNow), windowDays) * windowDays
}

// * monthlySessionSecret derives a per-month secret from the master secret. The month
// * string is the SITE-LOCAL calendar month ("2006-01"), not UTC — since the 26-08-2026
// * identity rebuild, identity windows follow the site's own calendar like every other
// * day boundary in the product (22-08 site-timezone alignment). Same master + same
// * month = same secret (deterministic). Different months = unrelated secrets (HMAC
// * guarantee). Enables atomic master rotation without coordinating with historical
// * aggregates — session_ids and visitor_ids are opaque strings, not decrypted.
func monthlySessionSecret(master []byte, month string) []byte {
	mac := hmac.New(sha256.New, master)
	mac.Write([]byte(month))
	return mac.Sum(nil)
}

// civilDayNumber is the number of days from 1970-01-01 to this instant's
// site-local CIVIL date — pure calendar arithmetic over (year, month, day), the
// days-from-civil algorithm.
//
// 🔴 NEVER unix/86400. A site-local day is not 86400 seconds across a DST
// boundary, so an epoch-seconds division silently shifts every bucket edge by an
// hour twice a year, and every identity that straddles the shift splits or
// merges. This estate has been bitten by that class repeatedly — it is why
// funnelScanLookahead is '26 hours' (a site-local visit spans 25h on a fall-back
// day) and the whole 22-08-2026 site-timezone alignment.
//
// Taking t.Date() means the caller's Location does the timezone work and this
// function handles no durations at all, which is what makes it DST-proof.
func civilDayNumber(t time.Time) int {
	y, m, d := t.Date()
	yi, mi, di := y, int(m), d
	if mi <= 2 {
		yi--
	}
	era := yi / 400
	if yi < 0 {
		era = (yi - 399) / 400
	}
	yoe := yi - era*400          // * [0, 399]
	mp := (mi + 9) % 12          // * March = 0, so a leap day is the last day of the year
	doy := (153*mp+2)/5 + di - 1 // * [0, 365]
	doe := yoe*365 + yoe/4 - yoe/100 + doy
	return era*146097 + doe - 719468
}

// floorDiv divides toward negative infinity. Go's / truncates toward zero, which
// would make the two buckets either side of 1970-01-01 share an index.
// Unreachable from time.Now(), and cheaper than reasoning about whether it is.
func floorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// visitorWindowKey is the site-local bucket a visitor identity belongs to.
//
//	<= 0  -> "2026-09"   the calendar month — byte-for-byte today's behaviour
//	 1/7/30 -> "w7-2953" an aligned rolling bucket
//
// 🔴 THE <= 0 BRANCH MUST KEEP RETURNING THE MONTH STRING. It is what makes
// adding this setting re-mint nobody: an unconfigured site derives exactly the
// visitor_id it derived yesterday. A test pins it, because the failure mode is
// silent — every visitor in the estate becoming a new person on deploy day.
//
// ⚠️ The buckets are a SHARED grid, not per-visitor. A reader first seen on a
// bucket's last day is recognised for one day, which is why the copy says "up
// to" and never "exactly". Anchoring each window at a visitor's first sight
// would need a stable identifier that survives windows — i.e. exactly the
// long-lived linkable key the rotation exists to prevent. Do not build that.
func visitorWindowKey(localNow time.Time, windowDays int) string {
	if windowDays <= 0 {
		return localNow.Format("2006-01")
	}
	return "w" + strconv.Itoa(windowDays) + "-" + strconv.Itoa(floorDiv(civilDayNumber(localNow), windowDays))
}

// IdentityWindowSessionOnly is the stored value meaning "write no visitor_id".
//
// Every read path already copes: the dedup key is COALESCE(MIN(visitor_id),
// session_id) per session, which exists for pre-26-08-2026 rows. So "visitors"
// degrades to per-day session dedup with zero query changes.
const IdentityWindowSessionOnly = -1

// * computeIdentity derives BOTH identity hashes for one request from the same inputs
// * (visitor identity rebuild, decisions 26-08-2026 — see
// * an internal note):
// *
// *   session_id — rotates every SITE-LOCAL day. The visit/session unit: bounce rate,
// *                duration, funnels, rate limiting and Cerberus all key on it. Same
// *                construction as always; the day boundary was UTC midnight before
// *                this rebuild (the deferred half of decision D5, 18-08-2026).
// *   visitor_id — rotates every SITE-LOCAL calendar month. The unique-visitor unit:
// *                a returning person keeps one visitor_id within a month, so
// *                multi-day ranges can deduplicate them. The month IS the linkability
// *                window, chosen deliberately: long enough for honest 7d/month
// *                dashboards, short enough that no long-term profile can exist.
// *
// * The two salts are sibling HMAC branches of the same monthly secret ("visitor:v1"
// * vs a date string), so neither hash can be derived from the other — and no date
// * string can ever collide with the label. The daily rotation of session_id still
// * bounds sub-month tracking; the monthly rotation of the parent secret still bounds
// * blast radius if the master leaks: an attacker can only recompute hashes for months
// * the master was valid.
// *
// * 🔑 FROM dailyKeysFromDay (PUL-37) all of the above is history for new rows: session_id
// * is HMAC(the site-day's random key, domain, ip, user agent), still 32 hex characters, and
// * there is no visitor_id, so "visitors" on every site is the per-day session dedup the
// * read paths already apply to NULL visitor ids. Five minutes after the site's day ends,
// * Ciphera's services delete the key and keep no copy of it, so Pulse cannot recompute that
// * day's ids (what remains is stated in internal/identitykey's package comment).
func computeIdentity(ctx context.Context, siteID, domain, ip, userAgent string, loc *time.Location, windowDays int) (sessionID, visitorID string) {
	localNow := time.Now().In(loc)

	if dailyKeysActive(localNow) {
		return dayKeys().Hash(ctx, siteID, localNow, domain, ip, userAgent), ""
	}

	// * session_id keeps the MONTH as its parent secret, always. The window is a
	// * visitor-identity setting; routing it through here too would change the
	// * daily rotation of the visit unit — bounce rate, duration, funnels, rate
	// * limiting and every Cerberus conviction key on session_id.
	monthly := monthlySessionSecret(identityMaster(visitorWindowStartDay(localNow, 0)), localNow.Format("2006-01"))

	// * Daily salt: HMAC(monthlySecret, site-local date) — deterministic, survives restarts.
	mac := hmac.New(sha256.New, monthly)
	mac.Write([]byte(localNow.Format("2006-01-02")))
	dailySalt := mac.Sum(nil)
	sessionID = identityHash(dailySalt, domain, ip, userAgent)

	// * Session only: no visitor identity exists to write. The caller stores NULL.
	if windowDays == IdentityWindowSessionOnly {
		return sessionID, ""
	}

	// * Visitor salt: the sibling branch, domain-separated from every daily salt
	// * by the label, under the site's own window secret. For the default window
	// * that secret IS the monthly one, so the hash is unchanged.
	windowSecret := monthlySessionSecret(identityMaster(visitorWindowStartDay(localNow, windowDays)), visitorWindowKey(localNow, windowDays))
	vmac := hmac.New(sha256.New, windowSecret)
	vmac.Write([]byte("visitor:v1"))
	visitorSalt := vmac.Sum(nil)

	return sessionID, identityHash(visitorSalt, domain, ip, userAgent)
}

// * identityHash is the shared construction for both identities:
// * hex(SHA256(salt + domain + ip + userAgent))[:32].
func identityHash(salt []byte, domain, ip, userAgent string) string {
	h := sha256.New()
	h.Write(salt)
	h.Write([]byte(domain))
	h.Write([]byte(ip))
	h.Write([]byte(userAgent))
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// * locationCache memoises time.LoadLocation for the ingest hot path: Go does not
// * cache it (~16µs per uncached call vs ~7ns behind a sync.Map, measured in the
// * 26-08 session-salt design). Zone data is immutable per process, so entries
// * never need invalidation.
var locationCache sync.Map // tz name -> *time.Location

// * siteIdentityLocation resolves the site's timezone for identity salting. Empty or
// * invalid values fall back to UTC — the same rule as EffectiveSiteTimezone and every
// * read path (time.LoadLocation("") is UTC).
func siteIdentityLocation(site *database.Site) *time.Location {
	name := EffectiveSiteTimezone(site)
	if cached, ok := locationCache.Load(name); ok {
		return cached.(*time.Location)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		loc = time.UTC
	}
	locationCache.Store(name, loc)
	return loc
}

// * EventIngestionStore is the minimal DB interface for event ingestion (allows mocks in tests).
type EventIngestionStore interface {
	// * GetSiteForIngestDomain resolves the site an event's claimed domain names: the exact match, else the site
	// * registered under its www twin; (nil, nil) for neither (database.Client.GetSiteForIngestDomain).
	GetSiteForIngestDomain(ctx context.Context, domain string) (*database.Site, error)
	CreateEvent(ctx context.Context, event *database.Event) error
	CreateBlockedEvent(ctx context.Context, event *database.BlockedEvent) error
	// * VerifySiteAt marks the site verified only while it still has the address host (database.Client.VerifySiteAt):
	// * marked is false, and no error, when it has another by now.
	VerifySiteAt(ctx context.Context, siteID, host string) (marked bool, err error)
	// * StampFirstVisitAt records the site's first visit under the address host before an event for it is accepted
	// * (database.Client.StampFirstVisitAt): stamped is false, and no error, when the site has another address by now.
	StampFirstVisitAt(ctx context.Context, siteID, host string, seenAt time.Time) (stamped bool, err error)
	// * GetIdentityAnchor reads the pageview a request names as its tab anchor, on the request's
	// * own site. (nil, nil) = no inheritable recent row there (database.GetIdentityAnchor).
	GetIdentityAnchor(ctx context.Context, siteID, id string) (*database.IdentityAnchor, error)
}

// * EventRequest represents an incoming event (pageview or custom goal)
type EventRequest struct {
	Domain string `json:"domain" binding:"required"`
	// * Site is the site's key as the tag carried it (data-site-key, sent by tracker 1.12.0 and later): the site's
	// * second name, read only when the claimed domain names no site that admits the page (site_key.go). Optional.
	// * 🔴 `any`, never string: a tag whose key was mangled must not cost the visit, and a typed field would fail the
	// * whole body with 400 on a number or an object. Only a string of a key's shape is read (siteKeyOf).
	Site      any    `json:"site,omitempty"`
	URL       string `json:"url" binding:"required"`
	Title     string `json:"title"`
	Referrer  string `json:"referrer"`
	SessionID string `json:"session_id"`
	// * Name is the custom event name (e.g. signup_click, purchase). Omit or empty = pageview
	Name   string `json:"name"`
	Screen struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"screen"`
	// * Props is optional custom properties for the event (max 30 props, key max 200 chars, value max 2000 chars)
	Props map[string]string `json:"props,omitempty"`
	// * Language is the visitor's browser language (e.g. "en", "en-US")
	Language string `json:"language"`
	// * Timezone is the visitor's IANA timezone (e.g. "Europe/Amsterdam")
	Timezone string `json:"timezone"`
	// * HumanSignals is a client-side bitmask of human interaction signals (mouse, keyboard, scroll, etc.)
	HumanSignals *int `json:"hs,omitempty"`
	// * ClientOSHint is a client-provided override for OS detection, only honored
	// * for cases where UA-based parsing cannot distinguish platforms (e.g. iPadOS 13+
	// * reports an identical UA to macOS desktop Safari and can only be identified via
	// * navigator.maxTouchPoints on the client). The server only trusts "iPadOS" today;
	// * other values fall through to UA parsing. Spoofing this field to "iPadOS" maps
	// * a session to iOS+tablet, which is not an impossible device combo and gains the
	// * attacker nothing against Cerberus's other rules.
	ClientOSHint string `json:"client_os_hint,omitempty"`
	// * IdempotencyKey is an optional client-generated key to prevent duplicate events on retries.
	// * If provided, the server uses it as the event ID instead of generating a new UUID.
	// * The tracking script should generate this once per logical event and reuse it on retries.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	// * AnchorID is the id of the most recent pageview the SAME BROWSER TAB received a
	// * server id for (identity-anchor design, 17-09-2026). When it names a recent
	// * pageview of this site with the same stored browser/OS, this request inherits
	// * that pageview's session_id (within the site-local day) and visitor_id (within
	// * the site's identity window) instead of re-deriving them from the client IP —
	// * which is not stable inside one browsing session: dual-stack clients alternate
	// * addresses per connection, and IPv6 privacy extensions rotate them on a timer.
	// * Optional; anything that fails a guard falls back to today's derivation.
	AnchorID string `json:"anchor_id,omitempty"`
	// * Reload is the browser's own verdict that this document is a reload
	// * (performance.getEntriesByType('navigation')[0].type === 'reload'), sent by tracker
	// * 1.7.0 and later on the document's first pageview. It lets the server apply the
	// * five-second refresh rule the tracker used to apply from sessionStorage
	// * (identityanchor/reload.go). Older trackers never send it.
	Reload bool `json:"reload,omitempty"`
	// * Revenue is an optional monetary value associated with a custom event (e.g. purchase amount).
	// * Only valid on custom events — not on pageview events.
	Revenue *float64 `json:"revenue,omitempty"`
}

// retiredEventNames are event names Pulse used to collect and deliberately no longer does.
//
// Frustration tracking (rage/dead clicks) and interaction tracking (copy/print/video) were
// withdrawn — see an internal note The scripts that
// produced them are no longer served, offered or documented, but *withdrawing a script does not
// un-deploy it*: with proxy mode on, the WordPress plugin writes a copy into the customer's own
// wp-content, which no CDN deletion or edge purge can reach. Those installs keep posting these
// names for as long as they go un-updated.
//
// Dropping them here is therefore the step that actually ends collection, rather than hoping the
// senders disappear.
// The one list is internal/eventname's, shared with the analytics import, which may not revive them.
var retiredEventNames = eventname.Retired

// resolveEventID mints the id the ingest endpoint echoes back, honouring a plausible client
// idempotency key so a retry does not duplicate.
//
// Every call site MUST agree, or the response stops being uniform: the exits that leave before the
// main flow reaches its mint point (the demo-site fence, the retired-event drop, the site-settings
// drop) and the main flow itself.
func resolveEventID(idempotencyKey string) string {
	if idempotencyKey != "" && len(idempotencyKey) <= 64 {
		if _, err := uuid.Parse(idempotencyKey); err == nil {
			return idempotencyKey
		}
	}
	return database.NewEventID()
}

// * CreateEventHandler handles event ingestion (public endpoint)
// * Uses async event buffer for high-throughput ingestion without blocking
// * Implements per-site and per-session rate limiting to prevent abuse
// * Tracks sessions in Redis for efficient real-time visitor counts
// * dropRecorder may be nil: Record is nil-safe and still increments the
// * fleet-level Prometheus counter, so a build without the per-site table wired
// * behaves exactly as this handler did before D5.
// * trackRealtimePresence records a session in the 5-minute Redis presence window — the whole-site
// * set and, when a path is known, the per-page set.
// *
// * 🔁 Since 14-11-2026 this list no longer answers "current visitors": LivePresence
// * (live_presence.go) reads ClickHouse with the realtime view's visibility, because a session
// * Cerberus convicts AFTER it was counted here stays in this list until five minutes after its
// * last pageview, and the orb showed it over a view that showed nobody. The list is LivePresence's
// * fallback when ClickHouse cannot answer, and the Visitors roster's active-session source.
// *
// * 🔴 CALLED ONLY WHERE THE EVENT IS ACTUALLY PERSISTED, beside anchorCache.Put and for the
// * identical reason: the handler returns an id on several paths that store nothing (retired
// * event, 100ms dedup drop, the bot filter's drop, buffer-full, test traffic, the demo site), and
// * a visitor whose event was never kept must not appear in the live count.
// *
// * Before 22-09-2026 this ran high in the handler, ABOVE the branch where the bot engine of the
// * time set suspected bots' events aside (that branch went on 26-11-2026, #1391; the bot filter
// * now drops such a request, below), so bot-flagged sessions inflated the Redis count for up to
// * five minutes while the Postgres fallback (GetRealtimeVisitorsCount, `excluded = false AND
// * cerberus_verdict_id IS NULL`) excluded them. Two surfaces answered the same question
// * differently and neither was wrong on its own terms. The predicate below mirrors that SQL so the
// * two agree by construction: pageviews only, never test traffic, never an excluded row, and, by
// * placement, never one the bot filter turned away.
// *
// * Keep the calls beside each write rather than hoisting them, so a future third write path
// * cannot silently skip this the way the old placement silently included bots.
func trackRealtimePresence(tracker *realtime.Tracker, hub *realtimehub.Hub, event *database.Event, storedPath string) {
	if event == nil {
		return
	}
	if event.EventName != "pageview" || event.IsTest || event.Excluded {
		return
	}
	// * Presence is "on the site in the last five minutes". An event that happened more than a minute ago (a pageview
	// * the edge spool kept through an outage and replays later, PUL-87) is not a visitor here now, so it records no
	// * presence; the dashboards are still told to refetch, because the data did change. A live event is
	// * milliseconds old, so this never skips one.
	if tracker != nil && time.Since(event.Timestamp) <= time.Minute {
		// * One call does both sorted sets in a single pipeline; storedPath is the
		// * auto-grouped path, so /products/:id groups rather than fragmenting per id.
		if err := tracker.TrackSession(event.SiteID, event.SessionID, storedPath); err != nil {
			slog.Warn("failed to track real-time session", "error", err, "siteID", event.SiteID)
		}
	}
	// * And tell every dashboard watching this site to refetch. Announced from the SAME
	// * place presence is recorded, so the signal cannot be sent for an event that was
	// * dropped, nor withheld for one that was kept — the two can never disagree about
	// * what happened. The hub debounces (~1.1s), which is also what lets the ~1s
	// * eventbuffer flush land before the browser asks again.
	hub.Publish(context.Background(), event.SiteID)
}

// engagementFinalAfter is the engagement endpoint's cap: a report of a page loaded more than a day ago is
// ignored, so a page's engagement is final a day after it loads.
const engagementFinalAfter = 24 * time.Hour

// EventHandlerOption configures CreateEventHandler beyond its dependencies. With none, the handler behaves as in
// production except that a retried send is not recognised (production passes WithSendOnce).
type EventHandlerOption func(*eventHandlerOptions)

type eventHandlerOptions struct {
	allowLoopbackOrigins bool
	sendOnce             *sendonce.Guard
	bots                 *botfilter.Lists
	// * beforeBotCheck runs on the way into the bot filter's request rules: a test's hook at that point
	// * (withBeforeBotCheck), which no Redis command marks. Nil in production.
	beforeBotCheck func()
	// * The site key (WithSiteKeys, site_key.go): where a tag's key is looked up, the kill switch that stops it, and
	// * where the page host of a refused visit is recorded. All nil without the option.
	siteKeys     SiteKeyStore
	siteKeyFlags features.Flags
	sightings    *sitesightings.Recorder
}

// WithBotFilter judges every request of a site that filters bots with the bot filter's request rules
// (Cerberus v2, internal/botfilter: known_bot, automation, datacenter, impossible_device). A filtered
// request is counted in site_ingest_drops under bot_<rule> and never stored, and it is answered exactly
// like a stored event (response invariance, below).
func WithBotFilter(l *botfilter.Lists) EventHandlerOption {
	return func(o *eventHandlerOptions) { o.bots = l }
}

// withBeforeBotCheck runs fn on the way into the bot filter's request rules, for a test that needs a request
// to be in flight at that point (reload_overlap_test.go).
func withBeforeBotCheck(fn func()) EventHandlerOption {
	return func(o *eventHandlerOptions) { o.beforeBotCheck = fn }
}

// WithSendOnce stores a retried send once: an event whose id came from its `idempotency_key` claims that key, and a
// later send carrying the same key is answered as the first was, with nothing stored (internal/sendonce, tracker
// 1.10.0). Without it every send is stored, as before 17-11-2026.
func WithSendOnce(g *sendonce.Guard) EventHandlerOption {
	return func(o *eventHandlerOptions) { o.sendOnce = g }
}

// WithLoopbackOrigins admits events whose Origin (or, without one, Referer) is localhost or 127.0.0.1, for any site.
// Only a development server passes true (cmd/server, ENV=development), so a tracker on a local page can reach a local
// backend.
//
// 🔴 Never in production. A page on the visitor's own machine is not the site: until 16-11-2026 production admitted
// these for every site, so anyone opening a local copy of a website that carries the live tag (its owner, their
// developer, a CMS preview served from localhost) was counted as the live site's visitor, stored like a direct visit
// and impossible to tell apart afterwards, and the "ignore my visits" flag could not help, because it lives in the
// browser per address. Record: an internal note
func WithLoopbackOrigins(allow bool) EventHandlerOption {
	return func(o *eventHandlerOptions) { o.allowLoopbackOrigins = allow }
}

func CreateEventHandler(db EventIngestionStore, buffer *eventbuffer.EventBuffer, eventRateLimiter *ratelimit.EventRateLimiter, pageviewLimiter *ratelimit.PageviewLimiter, realtimeTracker *realtime.Tracker, dropRecorder *ingestdrops.Recorder, anchorCache *identityanchor.Cache, realtimeHub *realtimehub.Hub, opts ...EventHandlerOption) gin.HandlerFunc {
	var options eventHandlerOptions
	for _, opt := range opts {
		opt(&options)
	}
	return func(c *gin.Context) {
		var req EventRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		if msg := MaxLength(req.Domain, MaxDomainLen, "domain"); msg != "" {
			BadRequest(c, msg)
			return
		}
		if msg := MaxLength(req.URL, MaxURLLen, "url"); msg != "" {
			BadRequest(c, msg)
			return
		}
		if msg := MaxLength(req.Title, MaxTitleLen, "title"); msg != "" {
			BadRequest(c, msg)
			return
		}
		if msg := MaxLength(req.Referrer, MaxReferrerLen, "referrer"); msg != "" {
			BadRequest(c, msg)
			return
		}
		if msg := MaxLength(req.SessionID, MaxSessionIDLen, "session_id"); msg != "" {
			BadRequest(c, msg)
			return
		}
		if msg := IntInRange(req.Screen.Width, ScreenDimensionMin, ScreenDimensionMax, "screen.width"); msg != "" {
			BadRequest(c, msg)
			return
		}
		if msg := IntInRange(req.Screen.Height, ScreenDimensionMin, ScreenDimensionMax, "screen.height"); msg != "" {
			BadRequest(c, msg)
			return
		}
		if msg := EventNameValid(req.Name); msg != "" {
			BadRequest(c, msg)
			return
		}

		// * Validate custom event properties
		if len(req.Props) > 30 {
			BadRequest(c, "Too many properties (max 30)")
			return
		}
		for k, v := range req.Props {
			if len(k) > 200 {
				BadRequest(c, "Property key too long (max 200 characters)")
				return
			}
			if len(v) > 2000 {
				BadRequest(c, "Property value too long (max 2000 characters)")
				return
			}
		}

		// * Validate revenue: must be non-negative, within bounds, and only on custom events
		if req.Revenue != nil {
			if *req.Revenue < 0 || *req.Revenue > 99999999.9999 {
				BadRequest(c, "Revenue must be between 0 and 99999999.9999")
				return
			}
			eventNameForCheck := strings.ToLower(strings.TrimSpace(req.Name))
			if eventNameForCheck == "pageview" || eventNameForCheck == "" {
				BadRequest(c, "Revenue can only be set on custom events")
				return
			}
		}

		// * Strip HTML angle brackets from user-controlled string fields before storing (F-12).
		// * React escapes on render, but defence-in-depth keeps the DB clean of raw HTML.
		// * 🔑 Every stored spelling below comes from internal/ingestnorm, which the analytics-import
		// * upload pipeline calls too, so an imported page, referrer or country lands in the row a
		// * native one does (PULSE-107). Change a rule there, not here.
		stripHTML := ingestnorm.StripHTML

		// * Parse URL to extract pathname
		parsedURL, parseErr := url.Parse(req.URL)
		if parseErr != nil {
			parsedURL = nil // * Prevent use in UTM extraction below
		}
		parsedPath := ingestnorm.URLPath(parsedURL)

		parsedPath = stripHTML(parsedPath)
		req.Referrer = stripHTML(req.Referrer)
		for k, v := range req.Props {
			req.Props[k] = stripHTML(v)
		}

		// * Resolve event name: empty = pageview; otherwise use validated name (lowercase for consistency)
		eventName := "pageview"
		if n := strings.TrimSpace(req.Name); n != "" {
			eventName = strings.ToLower(stripHTML(n))
		}

		// * The site the claimed domain names: registered under exactly that domain, else under its www twin, so a
		// * tag claiming www.x.com reaches the site registered as x.com and the other way round
		// * (an internal note). `domain` stays the CLAIM: the Origin/Referer
		// * check below compares the page's host with what the page claimed. site.Domain is the registered domain,
		// * which identity is salted with.
		domain := strings.ToLower(strings.TrimSpace(req.Domain))
		site, err := db.GetSiteForIngestDomain(c.Request.Context(), domain)
		if err != nil {
			// * The claimed domain is not logged: it is a site's address (R90).
			slog.Error("failed to process event", "error", err, "lookup", "domain")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to process event"})
			return
		}

		// * The page that sent this, and whether the address admits it: worked out once, here, because the site key
		// * below is asked only when the address does not admit the page. The refusal is answered below, straight
		// * after the demo fence (the address check), with the one answer an unknown claim gets too (refuseIngest).
		pageHost := requestSourceHost(c)
		var source ingestSource
		if site != nil {
			// * Inside the claimed domain's tree or the site's own. 🔑 The two differ only when the site was found
			// * through its www twin, and accepting either widens nothing: for either spelling of a site the pages that
			// * can reach it are the apex and its subdomains, which could already claim the apex itself. The site's
			// * tree is what admits WordPress with its address at www.x.com and its pages at x.com (the plugin claimed
			// * the www host up to 1.4.0); the claim's is what admits an x.com claim from the x.com page of a site
			// * registered as www.x.com (events_www_twin_test.go).
			source = admitByAddress(pageHost, options.allowLoopbackOrigins, domain, site.Domain)
		}

		// * The site key (site_key.go, rule 2): asked ONLY when the address alone would refuse this visit, so every
		// * visit accepted before the key takes the lines above and nothing else. keySite is the live site the tag's
		// * key names, kept for the record of a refusal; viaKey is set when that site admits the page and takes the
		// * visit. A request with no page host has nothing a key could admit and nothing to record: it is not asked.
		var keySite *database.Site
		viaKey := false
		if !source.admitted && pageHost != "" && options.siteKeys != nil {
			if key, sent := siteKeyOf(req.Site); sent && key == "" {
				metrics.IngestSiteKeyInvalid.Inc()
			} else if sent && options.siteKeysOn() {
				// * The claim's own site carries this key: it IS the key's site, and nothing is looked up.
				keySite = site
				if keySite == nil || keySite.SiteKey != key {
					keySite, err = options.siteKeys.GetSiteForIngestKey(c.Request.Context(), key)
					if err != nil {
						// * As a failed domain look-up above: not knowing is not a refusal. The tracker and the edge
						// * spool send a 5xx again, and the visit is decided once the database answers.
						slog.Error("failed to process event", "error", err, "lookup", "site key")
						c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to process event"})
						return
					}
				}
				if keySite != nil {
					if bySite := admitByAddress(pageHost, options.allowLoopbackOrigins, keyTree(keySite.Domain)); bySite.admitted {
						site, source, viaKey = keySite, bySite, true
						metrics.IngestSiteKeyResolutions.Inc()
					}
				}
			}
		}

		if site == nil {
			// * Refused before any site is known by its address, so no per-site drop record can carry it: counted and
			// * logged (bounded) here, or a site losing every event this way is indistinguishable from one never
			// * installed. 🔴 Answered with the one refusal (refuseIngest), the answer a page outside a registered
			// * site's tree gets too, whatever the key said. So a request from a page outside the claimed domain's tree
			// * cannot tell from this answer whether the domain is registered; one whose Origin is the domain itself
			// * still can, as refuseIngest says.
			metrics.IngestUnknownDomainEvents.Inc()
			unknownDomainLog.note(domain)
			if keySite != nil {
				metrics.IngestOriginRefusals.WithLabelValues("key").Inc()
				// * Never for the demo site: a sighting is a write, and its fence forbids every one (a key can name it).
				if !keySite.IsDemo {
					options.sightings.Note(keySite.ID, pageHost)
				}
			}
			refuseIngest(c)
			return
		}
		// * ownDomain is what "the site's own domain" means for the referrer rules further down. For a visit found by
		// * its claim it is the claim, as it always was. For one found by its key the claim may be an old address or
		// * a subdomain the tag auto-detected, so it is the site's registered domain.
		ownDomain := domain
		if viaKey {
			ownDomain = site.Domain
		} else if site.Domain != domain {
			claimed := "apex"
			if strings.HasPrefix(domain, "www.") {
				claimed = "www"
			}
			metrics.IngestWWWTwinResolutions.WithLabelValues(claimed).Inc()
		}

		// * The demo site is synthetic: its generator writes every row straight into the stores, and
		// * its .example domain (RFC 2606) resolves nowhere, so no visitor can ever send it a real
		// * event. Whatever arrives here is a forgery, and the Origin/Referer match below is no
		// * defence against one: any script sets those headers, the site's own domain included.
		// * Without this branch anyone could write page paths, referrers and event names into the
		// * demo the marketing page shows. Answer exactly as for an accepted event and store nothing.
		// *
		// * 🔴 Placement is load-bearing: straight after the lookup that says what the site is, and
		// * ABOVE every step that records or spends something for a site — the retired-event drop,
		// * auto-verify, the hard-ceiling and rate-limit checks, identity and the anchor cache,
		// * Cerberus, the buffer, realtime presence and the hub. Nothing but the counter may run.
		// *
		// * 🔴 Counted on its OWN counter, never through dropRecorder: Record queues a per-site
		// * site_ingest_drops row that the recorder's flush then writes to Postgres (a write, which
		// * this fence forbids), and a new Reason would also need a place in that column's CHECK
		// * constraint and in the mapping site owners see (ingestdrops/causes.go).
		// * an internal note section 5b, E8.
		// *
		// * It answers above the address check, as it always did: the demo site's domain is public (the marketing page
		// * shows the demo), so its answer tells nobody whether a domain is registered, and the address check records a
		// * refused page's host for the site, a write the fence forbids.
		if site.IsDemo {
			metrics.IngestDemoSiteEvents.Inc()
			acceptEvent(c, resolveEventID(req.IdempotencyKey), ScriptSettingsFor(site))
			return
		}

		// * Security: the page that sent this must be the site's own, or the claim is a forgery (the address check).
		// * It was DECIDED where the site was resolved (`source`, above: the claimed domain's tree or the site's own, or
		// * for a visit found by its key that site's tree), and is ANSWERED here (R92, 12-12-2026), straight after the
		// * demo fence and above everything that answers, records or spends something for the site: the retired names,
		// * the settings, auto-verify, the hard ceiling and the rate limits. Until then it was answered after all of
		// * them, so a request that only claimed a site's domain, from any page, marked the site verified, spent its
		// * rate budget and recorded drop rows for it before it was refused, and its answer (202, 402, 429 or 403) told
		// * a request from any page that the domain was registered. The refusal is now the one an unknown domain gets,
		// * so such a request learns nothing from it; refuseIngest says what it still does not hide.
		if !source.admitted {
			if source.loopback {
				metrics.IngestLoopbackOriginRefusals.Inc()
			}
			// * New on 03-12-2026 and unseen from outside: the refusal is counted, and the page's host is recorded for
			// * the site the tag was meant for, the one its key names before the one its claim names, so that site's team
			// * can be shown where its script is running (internal/sitesightings). The answer is the one refusal.
			known, meant := "claim", site
			if keySite != nil {
				known, meant = "key", keySite
			}
			metrics.IngestOriginRefusals.WithLabelValues(known).Inc()
			// * Never for the demo site, which the key may name (the claim's site is not the demo here: its fence
			// * answered above): a sighting is a write, and the fence forbids every one.
			if pageHost != "" && options.siteKeysOn() && !meant.IsDemo {
				options.sightings.Note(meant.ID, pageHost)
			}
			refuseIngest(c)
			return
		}

		// * The site's tracking-script settings, answered as `c` on every accepted event (acceptEvent) and enforced
		// * below (settingDrop). Resolved once, from the row this lookup already returned, and only for a page the site
		// * admits: a refusal carries none.
		settings := ScriptSettingsFor(site)

		// * Retired collection: answer exactly as a stored event would, store nothing, count it.
		// *
		// * Placement is load-bearing. This must stay ABOVE the bot filter's request rules and
		// * everything after them, none of which has an event-name guard of its own: a retired event
		// * reaching them would be judged and then stored like a live custom event, collection that
		// * was withdrawn resumed by a script we no longer publish. (Until 26-11-2026 the engine below
		// * was the previous one, which would also have scored it and fed its 90-day streams with
		// * observations that carry no `hs`.)
		// *
		// * It also sits above auto-verify, the pageview-limit check and the per-site rate limit:
		// * a withdrawn signal must not verify a site, consume billed quota, or spend rate budget.
		// * The response stays uniform (same status, same body shape) so it is not an oracle; the
		// * Prometheus counter is the only place the drop is visible.
		if _, retired := retiredEventNames[eventName]; retired {
			dropRecorder.Record(site.ID, site.Domain, ingestdrops.ReasonRetiredEvent)
			acceptEvent(c, resolveEventID(req.IdempotencyKey), settings)
			return
		}

		// * The site's own settings turn this event off: a kind it switched off, or a browser privacy signal it
		// * respects. Answered like any accepted event, stored nowhere, counted. The tracker applies the same settings
		// * and sends none of these; this is what holds the dashboard's choice against a script that does not (see
		// * settingDrop).
		// *
		// * Placed beside the retired-event drop and for its reasons: ABOVE auto-verify, the hard ceiling, the rate
		// * limits, identity, Cerberus, the buffer and realtime presence. An event the site asked not to collect must
		// * not verify the site, spend quota or rate budget, enter the detector's streams or show as a live visitor.
		if kind := settingDrop(eventName, settings, sendsDoNotTrack(c)); kind != "" {
			metrics.IngestSettingDrops.WithLabelValues(kind).Inc()
			acceptEvent(c, resolveEventID(req.IdempotencyKey), settings)
			return
		}

		// * Auto-verify: if site is unverified and receiving events, verify via Redis-deduped goroutine
		if !site.IsVerified && realtimeTracker != nil {
			go autoVerifySite(realtimeTracker.RedisClient(), db, site.ID, site.Domain)
		}

		// * Check the org HARD CEILING (flag set by the billing usage checker).
		// *
		// * This is no longer the plan limit. Being over a plan limit is a commercial
		// * event — the org is notified, the billing page shows real usage, and every
		// * event is still stored. Only the hard ceiling (2x the limit they bought,
		// * internal/billing/entitlement.go) refuses traffic, because at that point it
		// * is runaway volume rather than a customer who owes us money.
		// *
		// * The distinction is the whole point of the 15-08-2026 change: this branch
		// * used to fire off a flag derived from current_period_end, so a dropped
		// * renewal webhook silently re-metered a PAYING customer at the free tier and
		// * their pageviews were destroyed here, unrecoverably, with a 402 nobody read.
		if pageviewLimiter != nil && site.OrganizationID != nil {
			limitCtx, limitCancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
			overCeiling := pageviewLimiter.IsOverHardLimit(limitCtx, *site.OrganizationID)
			limitCancel()
			if overCeiling {
				dropRecorder.Record(site.ID, site.Domain, ingestdrops.ReasonOverHardCeiling)
				c.JSON(http.StatusPaymentRequired, gin.H{
					"error": "Event limit reached. Upgrade the plan to keep tracking.",
				})
				c.Abort()
				return
			}
		}

		// * Set site ID in context for per-site rate limiting middleware
		c.Set("siteID", site.ID)

		// * Check per-site event rate limit. The cap scales with the site's
		// * organization entitlement (PULSE-166, internal/ratelimit/entitled_limit.go)
		// * instead of a flat 1000/min — a nil OrganizationID (no org on the site) is
		// * passed through as "" and CheckSiteLimit enforces the flat floor for it.
		if eventRateLimiter != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
			defer cancel()
			var orgID string
			if site.OrganizationID != nil {
				orgID = *site.OrganizationID
			}
			if !eventRateLimiter.CheckSiteLimit(ctx, site.ID, orgID) {
				// * 🔴 This drop emitted NO signal at all before D5 (28-08-2026).
				// * `metrics.RateLimitBlocked` was declared for exactly this and
				// * was never called from anywhere in the repo, so
				// * `pulse_ratelimit_blocked_events_total` read zero for its whole
				// * life — which reads as "nothing is being rate-limited", the
				// * strongest possible false negative for the one support question
				// * this instrument exists to answer.
				dropRecorder.Record(site.ID, site.Domain, ingestdrops.ReasonSiteRateLimit)
				retryAfter := eventRateLimiter.GetRetryAfter(ctx, fmt.Sprintf("pulse:events:site:%s", site.ID))
				c.Header("Retry-After", fmt.Sprintf("%d", retryAfter))
				c.JSON(http.StatusTooManyRequests, gin.H{
					"error": "Site event rate limit exceeded. Try again later.",
				})
				c.Abort()
				return
			}
		}

		// * Extract user agent and parse device info (only if enabled)
		userAgent := c.GetHeader("User-Agent")
		if userAgent == "" {
			userAgent = "Unknown"
		}

		// * Compute both server-side identities: the daily-rotating session hash (visit
		// * unit) and the monthly-rotating visitor hash (unique-visitor unit), salted on
		// * the site's own calendar. No client-side storage needed — zero localStorage,
		// * zero cookies; the client-supplied session_id field is ignored as always.
		// * Computed BEFORE detection because a shadowed ingest signal ledgers its preview
		// * against the session id (see cerberus.EventSignals.SessionID).
		// * A replayed request (the edge spool, PUL-87) has no address: identityAddress hashes its own key in the
		// * address's place, so it is a visitor of its own unless its anchor says otherwise (inheritIdentity below).
		sessionID, visitorID := computeIdentity(c.Request.Context(), site.ID, site.Domain, identityAddress(c, req.IdempotencyKey), userAgent, siteIdentityLocation(site), site.IdentityWindowDays)
		// * 🔴 Everything a caller can observe keys on THIS session, the one the request's own
		// * address and browser give, never on one inherited from an anchor: the refresh rule's
		// * read, write and take-back, the session rate limit (429) and the same-session dedup.
		// * Inheritance only happens when the anchored pageview was STORED (the anchor cache is
		// * written at the persist points only), so anything keyed on the inherited session
		// * answered by whether an earlier pageview had been kept: a declared reload naming it as
		// * anchor got its id back (the anchor probe in
		// * TestADeclaredReloadIsAnsweredTheSameWhateverTheVerdict), a request from a saturated
		// * second session got 202 instead of 429 (TestTheSessionLimitDoesNotFollowAnInheritedSession),
		// * and a dedup drop, which answers 202 ahead of the full-buffer 503 and the failed-write
		// * 500, fired or not by it whenever the buffer was full or writes failed (review
		// * 25-10-2026, H3). The inherited session is what the row stores and what Cerberus
		// * attributes to; it decides no answer. Cost: a reload whose address changed within the
		// * five seconds is stored as a pageview, a tab that changes address is deduplicated per
		// * address, and 1.7.0, the only tracker that declares reloads, never carries an anchor
		// * across one anyway (it keeps the anchor in the document's memory).
		derivedSessionID := sessionID

		// * A declared reload of a page this visitor loaded under five seconds ago is that
		// * pageview again: answer with its id and store nothing, so the reloaded document
		// * keeps reporting against it (identityanchor/reload.go, PUL-37). Placed straight
		// * after identity, ABOVE Cerberus, the session limits and the buffer, because the
		// * browser rule it replaces kept a reload from reaching the server at all.
		// *
		// * 🔴 The rule's read, the id's mint and the rule's write all sit ABOVE anchor
		// * inheritance, whose duration depends on whether the anchored pageview was stored (a
		// * cache hit, or a miss and a database read): below it, a reload that overlapped a load
		// * folded or not by that (review 25-10-2026, H5). And a fold answers by the session limit
		// * like any other request of its session, so a saturated session's reload is 429 whether
		// * or not a refused load's record still exists: the moment the take-back lands, which
		// * comes after inheritance, decides no answer.
		if req.Reload && eventName == "pageview" {
			if id, ok := anchorCache.ReloadOf(c.Request.Context(), site.ID, derivedSessionID, parsedPath); ok {
				if eventRateLimiter != nil {
					ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
					allowed := eventRateLimiter.CheckSessionLimit(ctx, ratelimit.HashSessionID(derivedSessionID))
					cancel()
					if !allowed {
						dropRecorder.Record(site.ID, site.Domain, ingestdrops.ReasonSessionRateLimit)
						c.JSON(http.StatusTooManyRequests, gin.H{
							"error": "Session event rate limit exceeded",
						})
						return
					}
				}
				acceptEvent(c, id, settings)
				return
			}
		}

		// * The event ID is minted HERE, before the bot filter, the limits and any path that can drop
		// * the event, because every exit below that answers 202 returns it, and the refresh rule
		// * records it next. Every 202 answers the same whatever the verdict (acceptEvent, and
		// * TestIngestResponseIsVerdictInvariant). A client-provided idempotency key becomes the id
		// * when it is a plausible one.
		// *
		// * Three exits sit ABOVE this line and cannot use it: the demo-site fence, the retired-event
		// * drop and the site-settings drop, which must leave before the bot filter and so run before
		// * the mint point. They call the same resolveEventID, which is why that is a function rather than
		// * inline: none of them may drift into answering differently.
		eventID := resolveEventID(req.IdempotencyKey)

		// * 🔑 A RETRIED SEND IS STORED ONCE (tracker 1.10.0, PUL-87). The key as the id is not enough:
		// * pulse.events orders by (site_id, timestamp, id) and every arrival gets its own timestamp, so a
		// * retry of a send that was stored (only its answer was lost) would be a second row that never
		// * merges. So the key is claimed here, and a send that finds it claimed repeats an event this
		// * site already answered: it gets that answer again and nothing below runs (internal/sendonce).
		// *
		// * 🔴 Placement is load-bearing. BELOW the declared-reload fold above, which answers with an
		// * EARLIER pageview's id: a claim taken before it would answer a retried reload with this key,
		// * an id no event has, and the page would then report its engagement against nothing. ABOVE
		// * the refresh rule's record and everything that decides the event's fate, so every 202 exit
		// * below keeps the claim and a repeat is answered the same whatever became of the first send
		// * (stored, dropped by the bot filter, deduplicated or excluded). Only the three exits that keep nothing and
		// * answer an error (429, 503, 500) give it back, with forgetSend, beside forgetLoad.
		var sendClaim sendonce.Claim
		if req.IdempotencyKey != "" && eventID == req.IdempotencyKey {
			sendClaim = options.sendOnce.Claim(c.Request.Context(), site.ID, eventID)
			if sendClaim.Repeat {
				acceptEvent(c, eventID, settings)
				return
			}
		}
		forgetSend := func() {
			options.sendOnce.Release(context.WithoutCancel(c.Request.Context()), sendClaim)
		}

		// * 🔴 The refresh rule's record of this load is written HERE, ONCE, before anything
		// * decides what becomes of the event: the bot filter, the session limits, the dedup, the
		// * page rules, test traffic, the buffer. A declared reload is then answered with this id
		// * whatever the verdict, and also whenever it arrives, which a write at each exit could
		// * not promise: there the write landed earlier on the drop paths than on the stored ones, so a reload overlapping the first load hit or missed by the verdict
		// * (review 25-10-2026, RELOAD-RACE). Written only where the event was stored, a reload's
		// * answer was the verdict outright (TestADeclaredReloadIsAnsweredTheSameWhateverTheVerdict).
		// * The exits that keep nothing and answer without an id (session limit 429, buffer full
		// * 503, write failure 500) take the record back with forgetLoad, whether or not the
		// * client is still connected: a client that left can still reload. Recording a load is
		// * not persisting an event: the anchor's Put stays at the persist points only.
		rememberedLoad := eventName == "pageview" &&
			anchorCache.RememberLoad(c.Request.Context(), site.ID, derivedSessionID, parsedPath, eventID)
		forgetLoad := func() {
			if rememberedLoad {
				anchorCache.ForgetLoad(context.WithoutCancel(c.Request.Context()), site.ID, derivedSessionID, parsedPath, eventID)
			}
		}

		// * A tab that already holds a server-issued pageview id says so, and inherits that
		// * pageview's identity when every guard passes. The IP hash above stays the fallback
		// * for every refusal, so a bad or stale anchor can only ever produce today's answer.
		// * Below the refresh rule on purpose (see the 🔴 note there).
		if req.AnchorID != "" {
			sessionID, visitorID = inheritIdentity(c.Request.Context(), db, anchorCache, site, &req, userAgent, siteIdentityLocation(site), sessionID, visitorID)
		}

		// * The bot filter's request rules (Cerberus v2). Judged on the request's own facts, as the
		// * previous engine was, whatever the site collects: nothing here is stored. A filtered request
		// * is dropped below, where the event's id is known, so its answer is the stored event's.
		var botRule botfilter.Rule
		if site.FilterBots && options.bots != nil {
			req4 := botfilter.Request{
				UserAgent: userAgent,
				Device: botfilter.Device{
					Browser:   parseBrowser(userAgent),
					OS:        parseOSWithHint(userAgent, req.ClientOSHint),
					Type:      parseDeviceTypeWithHint(userAgent, req.Screen.Width, req.Screen.Height, req.ClientOSHint),
					ViewportW: req.Screen.Width,
					ViewportH: req.Screen.Height,
					Language:  req.Language,
					Timezone:  req.Timezone,
					Country:   getCountry(c),
				},
				At: time.Now().UTC(),
			}
			if req.Referrer != "" {
				if u, err := url.Parse(req.Referrer); err == nil && u.Host != "" {
					req4.ReferrerHost = strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
				}
			}
			// * A replayed event's address was never kept, so the network rule cannot run on it.
			if !isReplay(c) {
				if ip, err := netip.ParseAddr(getClientIP(c)); err == nil {
					req4.IP = ip.Unmap()
				}
			}
			if options.beforeBotCheck != nil {
				options.beforeBotCheck()
			}
			botRule = options.bots.CheckRequest(req4)
		}

		// * Parse device type from user agent and screen size (only if collect_device_info is enabled).
		// * Honor client_os_hint for iPadOS — see ingestnorm.ParseOSWithHint's doc for rationale.
		var deviceType, browser, os string
		if site.CollectDeviceInfo {
			deviceType = parseDeviceTypeWithHint(userAgent, req.Screen.Width, req.Screen.Height, req.ClientOSHint)
			browser = parseBrowser(userAgent)
			os = parseOSWithHint(userAgent, req.ClientOSHint)
		}

		// * Format screen resolution (only if collect_screen_resolution is enabled)
		var screenResolution string
		if site.CollectScreenResolution && req.Screen.Width > 0 && req.Screen.Height > 0 {
			screenResolution = ingestnorm.ScreenResolution(req.Screen.Width, req.Screen.Height)
		}

		// * Get geographic data based on collect_geo_data setting
		// * "full" = country, region, city | "country" = country only | "none" = nothing
		// *
		// * 🔴 Never for an event the bot filter refuses (30-11-2026): botRule is decided above and the
		// * event is dropped below without being stored, so its place is never used. Looking it up only
		// * counted it in pulse_geo_lookups_total, and a known crawler's burst (1,488 refused in one
		// * hour, nearly all resolving to a country only) read as a failing GeoIP database and raised
		// * PulseGeoIPResolutionDegraded. The refusal's own counts are unchanged.
		var country, city, region string
		if botRule == botfilter.None && site.CollectGeoData == "full" {
			// * Single GeoIP lookup for the place (avoids redundant DB reads). The country is the CDN's header
			// * when there is one, and this lookup's otherwise (getCountry).
			geoResult := geoip.Lookup(getClientIP(c))
			country = countryHeader(c)
			if country == "" {
				country = geoResult.Country
			}
			city = geoResult.City
			region = geoResult.Region
			// * Fallback to headers if GeoIP returned empty
			if city == "" {
				if h := c.GetHeader("X-City"); h != "" {
					city = h
				}
			}
			if region == "" {
				if h := c.GetHeader("X-Region"); h != "" {
					region = h
				}
			}
			if region != "" && city != "" {
				metrics.GeoLookups.WithLabelValues("full").Inc()
			} else if country != "" {
				metrics.GeoLookups.WithLabelValues("country_only").Inc()
			} else {
				metrics.GeoLookups.WithLabelValues("empty").Inc()
			}
		} else if botRule == botfilter.None && site.CollectGeoData == "country" {
			// * The country is the CDN's header (getCountry; the GeoIP database's only when no header names one),
			// * and it is not counted in pulse_geo_lookups_total: a site that chose country only would otherwise
			// * read as GeoIP resolving nothing beyond the country (30-11-2026).
			country = getCountry(c)
		}
		// * If "none", all geo fields stay empty

		// * Check per-session event rate limit (60 events/minute per session)
		// * This prevents bot abuse and session spam
		if eventRateLimiter != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
			defer cancel()
			// * Keyed on the session the request's own address and browser give, never on one
			// * inherited from an anchor (review 25-10-2026, ANCHOR-LIMITER): inheritance follows
			// * only a STORED pageview, so a limit charged to the inherited session answered 202 or
			// * 429 by whether an earlier pageview had been kept. The limit is per address and
			// * browser, which is what it is for.
			sessionKey := ratelimit.HashSessionID(derivedSessionID)
			if !eventRateLimiter.CheckSessionLimit(ctx, sessionKey) {
				// * Second of the two paths that counted nothing before D5 — see
				// * the per-site limit above. Unlike the drops below it, this one
				// * answers 429 rather than a uniform 202; keyed as above, a 429 says
				// * only what the caller itself sent.
				dropRecorder.Record(site.ID, site.Domain, ingestdrops.ReasonSessionRateLimit)
				forgetLoad()
				forgetSend()
				// * Return 429 so the client knows the event was dropped
				c.JSON(http.StatusTooManyRequests, gin.H{
					"error": "Session event rate limit exceeded",
				})
				return
			}
		}

		// * Same-session dedup: drop repeats of the SAME event name from the same
		// * site+session within a 100ms bucket — bot farms firing duplicate pairs with
		// * identical timestamps. Distinct names deliberately do NOT collide (25-08-2026):
		// * a route change legitimately co-fires its pageview and an on-load custom event.
		if eventRateLimiter != nil && site.FilterBots {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
			defer cancel()
			// * On the derived session, as the session limit above is: a drop here answers 202
			// * ahead of the full-buffer 503 and the failed-write 500, so keyed on an inherited
			// * session it showed, whenever the buffer was full or writes failed, whether an
			// * earlier pageview had been stored (review 25-10-2026, H3).
			sessionKey := ratelimit.HashSessionID(derivedSessionID)
			if eventRateLimiter.IsDuplicateEvent(ctx, site.ID, sessionKey, eventName) {
				// * This drop is gated on site.FilterBots, which makes it a bot rule — and it
				// * used to be completely silent: 200 OK, no event row, no record of the drop,
				// * no reason string anywhere. It was invisible to every audit of this system.
				// * The counter makes it measurable; the uniform response (acceptEvent) keeps it
				// * from being an oracle, as for every other drop.
				dropRecorder.Record(site.ID, site.Domain, ingestdrops.ReasonSessionDedup)
				acceptEvent(c, eventID, settings)
				return
			}
		}

		// * Realtime presence is NOT recorded here any more (22-09-2026). It used to be, which
		// * put it ABOVE the bot engine's verdict of the time, so a bot-flagged session counted
		// * as a "current visitor" for five minutes while the Postgres fallback excluded it. It
		// * now runs beside each persist point; see trackRealtimePresence.

		// * Self-referral filtering: clear referrer if it points to the same domain
		if req.Referrer != "" {
			if refURL, err := url.Parse(req.Referrer); err == nil && refURL.Host != "" {
				// * The site's own domain is the claim for a visit found by its claim, as it always was. For one found by
				// * its key it is the registered domain, and the claim as well: there the claim is the page's own host
				// * (a tag without a domain) or the address the site had before, and neither is a referral.
				if ingestnorm.IsOwnHost(refURL.Hostname(), ownDomain) || (viaKey && ingestnorm.IsOwnHost(refURL.Hostname(), domain)) {
					req.Referrer = ""
				}
			}
		}

		// * Initial setup for event fields
		var referrer *string

		// * Process referrer only if collect_referrers is enabled
		if site.CollectReferrers {
			// * 1. Process explicit Referrer header first (most reliable if present)
			if req.Referrer != "" {
				// * The host for cleaner aggregation (lower case, www. and a trailing dot stripped, an
				// * android-app:// package as its web domain, F7), or none at all for a browser's own
				// * page or a local machine, which then fall through to the no-referrer label exactly
				// * as a visit without a referrer does (PUL-24; ingestnorm.NativeReferrer).
				if r, ok := ingestnorm.NativeReferrer(req.Referrer, ownDomain); ok {
					referrer = &r
				}
			}
		}

		// * 1b. Meta app correction: Instagram and Threads route links through
		// * Facebook's URL redirector (l.facebook.com), so the referrer hostname
		// * looks like Facebook even when the user is actually in Instagram/Threads.
		// * Use the User-Agent to detect the real source app.
		if site.CollectReferrers && referrer != nil {
			r := strings.ToLower(*referrer)
			if strings.Contains(r, "facebook") || strings.Contains(r, "fb.") {
				ua := strings.ToLower(userAgent)
				if strings.Contains(ua, "instagram") {
					corrected := "Instagram"
					referrer = &corrected
				} else if strings.Contains(ua, "barcelona") {
					corrected := "Threads"
					referrer = &corrected
				}
			}
		}

		// * 2. Clean the path from UTM params so they don't pollute Top Pages
		// * Also extract UTM source for referrer fallback (only if collect_referrers is enabled)
		cleanPath := parsedPath
		var utmSource string
		var utmMedium, utmCampaign, utmTerm, utmContent string

		if parsedURL != nil {
			values := parsedURL.Query()

			// * Extract UTM params for storage
			if s := values.Get("utm_source"); s != "" {
				utmSource = s
			} else if s := values.Get("source"); s != "" {
				utmSource = s
			} else if s := values.Get("ref"); s != "" {
				utmSource = s
			}

			if m := values.Get("utm_medium"); m != "" {
				utmMedium = m
			}
			if ct := values.Get("utm_campaign"); ct != "" {
				utmCampaign = ct
			}
			if t := values.Get("utm_term"); t != "" {
				utmTerm = t
			}
			if ct := values.Get("utm_content"); ct != "" {
				utmContent = ct
			}

			// * Sanitize UTM values (defence-in-depth, same as path/referrer/event name)
			utmSource = stripHTML(utmSource)
			utmMedium = stripHTML(utmMedium)
			utmCampaign = stripHTML(utmCampaign)
			utmTerm = stripHTML(utmTerm)
			utmContent = stripHTML(utmContent)

			// * Strip all query params, keep only explicitly allowed ones — the ONE definition
			// * lives in ingestnorm now (PULSE-128), since cmd/renormalize-legacy-paths must
			// * reproduce this exact filtering over rows written before it existed.
			// * UTM params are already extracted into dedicated columns above.
			cleanPath = ingestnorm.CleanPath(parsedPath, values, site.AllowedQueryParams)
		}

		// * Apply UTM source as referrer if we don't have one yet (only if collecting referrers)
		if site.CollectReferrers && referrer == nil && utmSource != "" {
			// * Format common social sources nicely
			formatted := formatReferrer(utmSource)
			referrer = &formatted
		}

		// * 3. SMART FALLBACK: If still empty, try to detect social apps via User-Agent (only if collecting referrers)
		if site.CollectReferrers && referrer == nil {
			ua := strings.ToLower(userAgent)
			var inferredRef string

			if strings.Contains(ua, "linkedin") {
				inferredRef = "LinkedIn"
			} else if strings.Contains(ua, "instagram") {
				inferredRef = "Instagram"
			} else if strings.Contains(ua, "fb_iab") || strings.Contains(ua, "fban") {
				inferredRef = "Facebook"
			} else if strings.Contains(ua, "twitter") {
				inferredRef = "Twitter"
			} else if strings.Contains(ua, "byte_locale") || strings.Contains(ua, "tiktok") {
				inferredRef = "TikTok"
			} else if strings.Contains(ua, "youtube") {
				inferredRef = "YouTube"
			} else if strings.Contains(ua, "github") {
				inferredRef = "GitHub"
				// Messaging apps (in-app browsers)
			} else if strings.Contains(ua, "whatsapp") {
				inferredRef = "WhatsApp"
			} else if strings.Contains(ua, "telegram") {
				inferredRef = "Telegram"
			} else if strings.Contains(ua, "snapchat") {
				inferredRef = "Snapchat"
			} else if strings.Contains(ua, "pinterest") {
				inferredRef = "Pinterest"
			} else if strings.Contains(ua, "redditapp") {
				inferredRef = "Reddit"
			} else if strings.Contains(ua, "barcelona") {
				inferredRef = "Threads"
				// AI assistants and search tools (in-app browsers)
			} else if strings.Contains(ua, "chatgpt") {
				inferredRef = "ChatGPT"
			} else if strings.Contains(ua, "perplexity") {
				inferredRef = "Perplexity"
			}

			if inferredRef != "" {
				referrer = &inferredRef
			}
		}

		// * 4. Session-level sticky referrer: preserve entry referrer across in-session navigations.
		// * When a visitor navigates within the site, document.referrer becomes the site
		// * itself (cleared by self-referral check) or empty (SPA pushState). Without this,
		// * subsequent pageviews lose the original referrer and get labeled "Shared Link".
		if site.CollectReferrers && realtimeTracker != nil {
			refKey := "ref:" + sessionID
			if referrer != nil && *referrer != ingestnorm.Direct && *referrer != ingestnorm.SharedLink {
				realtimeTracker.RedisClient().Set(c.Request.Context(), refKey, *referrer, 30*time.Minute)
			} else if referrer == nil {
				if cached, err := realtimeTracker.RedisClient().Get(c.Request.Context(), refKey).Result(); err == nil && cached != "" {
					referrer = &cached
					realtimeTracker.RedisClient().Expire(c.Request.Context(), refKey, 30*time.Minute)
				}
			}
		}

		// * 5. Final fallback: label genuinely new visits with no referrer — Direct on the root,
		// * Shared Link anywhere else
		if site.CollectReferrers && referrer == nil {
			r := ingestnorm.NoReferrerLabel(cleanPath)
			referrer = &r
		}

		// * If collect_page_paths is disabled, store a generic placeholder
		var storedPath string
		if site.CollectPagePaths {
			storedPath = cleanPath
		} else {
			storedPath = "/" // * Generic path when page tracking is disabled
		}

		// * Page Rules: evaluate exclusion and grouping rules before storing — the first manual rule
		// * that matches wins (exclude, keep, or group); with none, shape auto-group dynamic paths
		// * (UUIDs, numeric IDs, tokens), then learned-parent grouping (PULSE-128).
		grouped, rawPath, excluded := ingestnorm.ApplyPageRules(site.ParsedPageRules(), site.AutoGroupDynamicPaths, site.ParsedLearnedDynamicParents(), storedPath)
		if excluded {
			dropRecorder.Record(site.ID, site.Domain, ingestdrops.ReasonPageRuleExclude)
			acceptEvent(c, eventID, settings)
			return
		}
		storedPath = grouped

		// * The tracker copies cleanPath() into a `page_path` PROPERTY on outbound_link
		// * and file_download (the page the click happened on). It is the same page as
		// * this event's `path`, which has just been through the site's page rules and
		// * auto-grouping — so the property must be stored in the SAME shape, or a site
		// * whose pageviews read /products/:id shows raw ids in its Outbound card.
		// * Measured 08-09-2026 on pulse.ciphera.net's own analytics, where the raw path
		// * was another customer's site id. Same rule for collect_page_paths=false: the
		// * placeholder "/" the pageview got, never the real path via a side door.
		if _, has := req.Props["page_path"]; has {
			req.Props["page_path"] = storedPath
		}

		// * eventID was minted before the dedup check above, because every exit path returns it.

		// * The event happened now, or for a replayed one (the edge spool, PUL-87) when the edge received it, never more
		// * than a day back (spool.EventTime). created_at stays the moment it was stored, so a replayed row is
		// * recognisable by the gap. The ingest writer marks the day of the row's OWN timestamp for the day-state
		// * rebuild (ingestch.dirtyMarkersOf), so a back-dated row rebuilds the right day.
		now := time.Now()
		event := &database.Event{
			ID:         eventID,
			SiteID:     site.ID,
			SessionID:  sessionID,
			VisitorID:  visitorIDPtr(visitorID),
			EventName:  eventName,
			Path:       storedPath, // * Use cleaned path (or "/" if page paths disabled)
			Referrer:   referrer,
			DeviceType: deviceType,
			Timestamp:  eventTime(c, now),
			CreatedAt:  now,
		}

		// * Write-time test-traffic exclusion: flag synthetic verification/E2E
		// * traffic so it is dropped before the INSERT (never reaches the dataset
		// * that staging shares with production). Inert unless a domain allowlist
		// * is configured — see api.SetTestTrafficDomains / internal/eventbuffer.
		// * Asked of the claim AND the site's registered domain: they differ when the site was found through its www
		// * twin, and an event recorded against an allowlisted site is test traffic whichever spelling it claimed.
		event.IsTest = isTestTrafficDomain(domain) || isTestTrafficDomain(site.Domain)

		event.RawPath = rawPath

		// * The page's human-signal bits as the tracker sent them (rules 8 and 10 read bit 1). The pointer
		// * is copied, never dereferenced: NULL (the client sent no hs) and 0 (it sent one and reported
		// * nothing) are different facts, and a rule must not read a stale cached script's silence as a
		// * machine's.
		event.HumanSignals = req.HumanSignals

		// Store raw document.referrer for Cerberus delayed evaluation.
		if req.Referrer != "" {
			rawRef := req.Referrer
			event.RawReferrer = &rawRef
		}

		if len(req.Props) > 0 {
			event.Properties = database.JSONBMap(req.Props)
		}

		event.Revenue = req.Revenue

		if utmSource != "" {
			event.UTMSource = &utmSource
		}
		if utmMedium != "" {
			event.UTMMedium = &utmMedium
		}
		if utmCampaign != "" {
			event.UTMCampaign = &utmCampaign
		}
		if utmTerm != "" {
			event.UTMTerm = &utmTerm
		}
		if utmContent != "" {
			event.UTMContent = &utmContent
		}

		if country != "" {
			event.Country = &country
		}
		if city != "" {
			event.City = &city
		}
		if region != "" {
			event.Region = &region
		}

		// * Audience data: language and timezone (only if collect_audience_data is enabled)
		if site.CollectAudienceData {
			if req.Language != "" {
				lang := ingestnorm.TruncateLanguage(req.Language)
				event.Language = &lang
			}
			if req.Timezone != "" {
				tz := req.Timezone
				if len(tz) > 50 {
					tz = tz[:50]
				}
				event.Timezone = &tz
			}
		}

		if browser != "" {
			event.Browser = &browser
		}
		if screenResolution != "" {
			event.ScreenResolution = &screenResolution
		}
		if os != "" {
			event.OS = &os
		}

		// * The bot filter (v2): a filtered request is counted and not stored, and answered like a stored
		// * event with this event's id (acceptEvent: every 202 is the same whatever the verdict).
		// * The per-site count (site_ingest_drops, bot_<rule>) is of PAGE VIEWS only: it is what the
		// * Settings page shows as "page views turned away", and a bot's clicks and custom events are
		// * refused all the same (in the metric, by rule). Measured 26-11-2026 on the previous filter:
		// * 345 of 28,023 events it refused in 30 days were not page views.
		if botRule != botfilter.None {
			if reason, ok := ingestdrops.BotReason(string(botRule)); ok && eventName == "pageview" {
				dropRecorder.Record(site.ID, site.Domain, reason)
			}
			metrics.BotfilterFiltered.WithLabelValues("ingest", string(botRule)).Inc()
			acceptEvent(c, event.ID, settings)
			return
		}

		// * 🔴 A SITE'S FIRST VISIT IS STAMPED HERE, WHERE IT IS ADMITTED, UNDER THE ADDRESS THIS REQUEST READ
		// * (04-12-2026). A site's address can be changed until its first visit (database.ChangeSiteAddress), and
		// * this event is hashed with site.Domain as it was read above. The buffer stamps a site only after its
		// * flush, a second or so from now, and until then the row says "no visit": a change of address committed
		// * in that gap would leave the site at its new address holding a visit of the old one. So for a site whose
		// * row showed no first visit the stamp is made now, in a statement that carries the address
		// * (database.Client.StampFirstVisitAt), and it and the change take the same row: exactly one of them wins.
		// *
		// * Placement is load-bearing. BELOW every exit that turns a request away for what it is (the settings, the
		// * limits, the dedup, the page rules, the bot filter): such a request must not lock a site's address. ABOVE
		// * both writes (the buffer and the direct one): the stamp decides whether the event may be accepted at all,
		// * so it cannot come after it. Not for test traffic, which is never stored and never stamped (the buffer
		// * drops it before its own stamp too).
		// *
		// * 🔴 Two exits BELOW the stamp store nothing, and they cannot be moved above it: the buffer that has no
		// * room (503) and the direct write that fails (500). A first visit that meets one of them leaves its site
		// * stamped with nothing stored. The tracker sends the event again (two seconds on, and for half an hour
		// * while the page stays open), and on that second try the row shows the visit and the event is queued like
		// * any other; when the page was closed first, the site reads as visited with no visit to show until its
		// * next one is stored, and its address is locked from the stamp on, for good, as any visited site's is.
		// * The lock is not wrong (a page on this address did send a visit), it is early. To
		// * keep that to a moment's race, the buffer is asked for room BEFORE the stamp: through a time without room
		// * a first visit is turned away unstamped, like every other event. What is left (room a moment ago, none
		// * now; a failed direct write) is counted in pulse_ingest_first_visit_stamped_not_stored_total.
		// *
		// * Not stamped is not a refusal: the site's address was changed between the read and this line, or the
		// * database did not answer. The event is given back like the other exits that keep nothing (forgetLoad,
		// * forgetSend) and answered 5xx, which the tracker and the edge spool send again; the visit is then decided
		// * on the site as it is. context.WithoutCancel for the direct write's reason below: a client that left
		// * after sending must not cost the event; the statement's own timeout still bounds it.

		// * noRoom answers an event the buffer cannot take: backpressure, said so that the client waits and sends
		// * it again.
		noRoom := func() {
			forgetLoad()
			forgetSend()
			c.Header("Retry-After", "5")
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"error":       "Server temporarily overloaded. Please retry.",
				"retry_after": 5,
			})
		}
		stampedNow := false
		if site.FirstEventAt == nil && !event.IsTest {
			if buffer != nil && buffer.RefuseIfFull() {
				noRoom()
				return
			}
			stamped, err := db.StampFirstVisitAt(context.WithoutCancel(c.Request.Context()), site.ID, site.Domain, now.UTC())
			if err != nil || !stamped {
				if err != nil {
					slog.Error("failed to stamp a site's first visit", "error", err, "siteID", site.ID)
				} else {
					slog.Info("event not admitted: the site's address changed while it was read", "siteID", site.ID)
				}
				metrics.IngestFirstVisitNotStamped.Inc()
				forgetLoad()
				forgetSend()
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to process event"})
				return
			}
			stampedNow = true
		}

		// * Try async enqueue first (fast path)
		if buffer != nil {
			if ok := buffer.Enqueue(event); ok {
				// * Persisted (asynchronously). Remember the identity NOW so the next
				// * request from this tab does not have to outrace the buffer flush.
				anchorCache.Put(c.Request.Context(), event)
				trackRealtimePresence(realtimeTracker, realtimeHub, event, storedPath)
				// * Auto-detect 404 pages from title and enqueue additional "404" event
				if eventName == "pageview" && req.Title != "" && is404Page(req.Title) {
					buffer.Enqueue(make404Event(event)) // best-effort, don't fail the pageview
				}
				// * Event queued successfully - return immediately (202 Accepted for async)
				acceptEvent(c, event.ID, settings)
				return
			}
			// * Buffer full - apply backpressure with 503 Service Unavailable
			// * This prevents overwhelming the system during traffic spikes
			if stampedNow {
				// * The room that was there before the stamp is gone: see the note at the stamp.
				metrics.IngestFirstVisitStampedNotStored.Inc()
			}
			noRoom()
			return
		}

		// * Test traffic never persists on the sync path either — mirror the
		// * event-buffer's write-time drop so the exclusion holds regardless of
		// * whether the async buffer is enabled.
		if event.IsTest {
			dropRecorder.Record(site.ID, site.Domain, ingestdrops.ReasonTestTraffic)
			acceptEvent(c, event.ID, settings)
			return
		}

		// * Sync write (only when buffer is disabled - not recommended for high traffic).
		// *
		// * By this point the request body is fully read and every field on `event` is already
		// * decided (validation, cerberus, identity, UTM/geo derivation above) — same shape as
		// * the metrics beacon's write (PULSE-220): a client that disconnects between sending the
		// * full request and receiving this handler's response must not cost it the event.
		// * context.WithoutCancel detaches from that disconnect; CreateEvent's own
		// * FastQueryTimeout still bounds the write (see UpdateMetricsHandler's comment on the
		// * same device for why WithoutCancel does not also strip that bound).
		writeCtx := context.WithoutCancel(c.Request.Context())
		if err := db.CreateEvent(writeCtx, event); err != nil {
			slog.Error("failed to create event", "error", err, "siteID", site.ID)
			if stampedNow {
				metrics.IngestFirstVisitStampedNotStored.Inc()
			}
			forgetLoad()
			forgetSend()
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create event"})
			return
		}
		// * Persisted. Same reason as the buffered path above — kept beside each write
		// * rather than hoisted, so a future third write path cannot silently skip it.
		anchorCache.Put(c.Request.Context(), event)
		trackRealtimePresence(realtimeTracker, realtimeHub, event, storedPath)

		// * Auto-detect 404 pages from title and create additional "404" event
		if eventName == "pageview" && req.Title != "" && is404Page(req.Title) {
			db.CreateEvent(writeCtx, make404Event(event))
		}

		// * Identical to the async path's response on purpose. It used to be
		// * 201 {"status":"ok","id":…} against the buffer's 202 {"status":"queued","id":…},
		// * which told a caller which write path served it — and, because the buffer is
		// * skipped in exactly some configurations, that is one more thing about our
		// * internals a caller should not be able to read off a response.
		acceptEvent(c, event.ID, settings)
	}
}

// * MetricsRequest represents an incoming metrics update for time-on-page,
// * visible duration, engaged duration and scroll depth tracking.
type MetricsRequest struct {
	EventID         string   `json:"event_id" binding:"required"`
	Duration        *float64 `json:"duration,omitempty"`
	VisibleDuration *float64 `json:"visible_duration,omitempty"`
	ScrollDepth     *int     `json:"scroll_depth,omitempty"`
	// * EngagedDuration (script >= v1.2.0, migration 177): seconds the page was visible AND the
	// * visitor active, accumulated client-side in bounded ticks. Absent from older scripts'
	// * beacons, and absent stays NULL on the row — never coalesced to zero.
	EngagedDuration *float64 `json:"engaged_duration,omitempty"`
	// * HumanSignals (script >= v1.11.0): the page's human-signal bits as they stand when the
	// * report is sent, the same bits the pageview's `hs` carries at load. Bit 1 (a person's own
	// * input) set here and not on the pageview is input on a page that was left by a full page
	// * load, which nothing else records (the bot filter's rule 8, Cerberus v2 design §11). Absent
	// * from older scripts' reports, and absent stays NULL: "no report" and "reported, no bits"
	// * are different facts, as on the pageview (HandleEvent copies its pointer).
	HumanSignals *int `json:"hs,omitempty"`
}

// EngagementSink takes a validated engagement update — internal/engagementbuffer.Buffer in
// production. Enqueue returns false when the update could not be held (the buffer is full).
type EngagementSink interface {
	Enqueue(u database.EngagementUpdate) bool
}

// * UpdateMetricsHandler handles time-on-page, visible duration, and scroll depth updates.
func UpdateMetricsHandler(sink EngagementSink) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req MetricsRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		if msg := MaxLength(req.EventID, MaxEventIDLen, "event_id"); msg != "" {
			BadRequest(c, msg)
			return
		}
		eventID, err := uuid.Parse(req.EventID)
		if err != nil {
			BadRequest(c, "event_id must be a valid UUID")
			return
		}
		// * The cap is what makes a page's engagement FINAL a day after it loads (duration is
		// * wall-clock since load): engagementFinalAfter.
		if req.Duration == nil || *req.Duration <= 0 || *req.Duration > engagementFinalAfter.Seconds() {
			c.Status(http.StatusOK)
			return
		}

		// * Validate visible_duration: must be >= 0, clamp to duration if larger
		var visibleDuration *float64
		if req.VisibleDuration != nil {
			vd := *req.VisibleDuration
			if vd < 0 {
				vd = 0
			}
			if vd > *req.Duration {
				vd = *req.Duration
			}
			visibleDuration = &vd
		}

		// * Validate scroll_depth: must be 0-100
		var scrollDepth *int
		if req.ScrollDepth != nil {
			sd := *req.ScrollDepth
			if sd >= 0 && sd <= 100 {
				scrollDepth = &sd
			}
		}

		// * Validate engaged_duration: engaged time is a subset of wall-clock time, so it is
		// * clamped to [0, duration] exactly like visible_duration. A negative value (a client
		// * clock that went backwards) is zero engagement, not an error — the beacon's other
		// * measures are still worth keeping.
		var engagedDuration *float64
		if req.EngagedDuration != nil {
			ed := *req.EngagedDuration
			if ed < 0 {
				ed = 0
			}
			if ed > *req.Duration {
				ed = *req.Duration
			}
			engagedDuration = &ed
		}

		// * Validate hs: a bitmask byte. A value outside 0-255 is not from our tracker; like a
		// * scroll depth over 100 it is left out and the report's other measures are kept.
		var humanSignals *int16
		if req.HumanSignals != nil && *req.HumanSignals >= 0 && *req.HumanSignals <= 255 {
			hs := int16(*req.HumanSignals)
			humanSignals = &hs
		}

		// * The update goes to the engagement buffer, never straight to Postgres (PULSE-351,
		// * pulse-backend#1087): the buffer merges it with any other beacon for the same event and
		// * writes it within a second, and keeps it through a database outage instead of answering
		// * 500 and losing it (12,722 lost in the 07-10-2026 18:33 UTC switchover alone; the tracker
		// * does not retry). Nothing here depends on the request context any more, so a client that
		// * disconnects after sending the beacon cannot cancel the write either (PULSE-220).
		// * The id is stored in canonical form so two spellings of one id share a buffer entry and
		// * match the database's own text form.
		if !sink.Enqueue(database.EngagementUpdate{
			EventID:         eventID.String(),
			Duration:        *req.Duration,
			VisibleDuration: visibleDuration,
			ScrollDepth:     scrollDepth,
			EngagedDuration: engagedDuration,
			HumanSignals:    humanSignals,
		}) {
			slog.Error("engagement buffer full; beacon dropped", "eventID", eventID.String())
			c.Status(http.StatusServiceUnavailable)
			return
		}

		c.Status(http.StatusOK)
	}
}

// * siteVerifyKey is the Redis key that keeps a site from being marked verified more than once a minute. A change of
// * the site's address deletes it (ChangeSiteAddressHandler), so the first request for the new address marks it.
func siteVerifyKey(siteID string) string { return "pulse:verify:" + siteID }

// * autoVerifySite marks an unverified site as verified using Redis SETNX dedup.
// * Called in a goroutine — non-blocking on the event hot path.
// * If the DB write fails, the Redis key is deleted so the next event retries.
// *
// * host is the site's address as this request read it. The mark is written only while the site still has it: the
// * mark says "a request for this site's address arrived", and a site's address can be changed until its first visit,
// * which clears the mark. A request for the address it left must not set it again.
func autoVerifySite(redisClient *redis.Client, db EventIngestionStore, siteID, host string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	key := siteVerifyKey(siteID)

	// * SETNX: only one goroutine wins the race
	set, err := redisClient.SetNX(ctx, key, "1", 60*time.Second).Result()
	if err != nil || !set {
		return
	}

	// * Winner: perform the DB update
	marked, err := db.VerifySiteAt(ctx, siteID, host)
	if err != nil {
		// * Failed — delete the Redis key so next event retries
		redisClient.Del(ctx, key)
		slog.Error("auto-verify site failed", "error", err, "siteID", siteID)
		return
	}
	if !marked {
		// * No live site with that id has that address any more. Nothing to report; the key goes, so the next
		// * request, for the address the site has now, is not held off for the minute.
		redisClient.Del(ctx, key)
	}
}

// * The client triple's parsers live in ingestnorm (ParseClient is the one definition of what ingest
// * stores, shared with the demo site's generator); these are the spellings this package's handler and
// * tests call. One line each, so nothing here can drift from the leaf.
var (
	parseDeviceType         = ingestnorm.ParseDeviceType
	parseBrowser            = ingestnorm.ParseBrowser
	parseOSWithHint         = ingestnorm.ParseOSWithHint
	parseDeviceTypeWithHint = ingestnorm.ParseDeviceTypeWithHint
	parseOS                 = ingestnorm.ParseOS
)

// * getCountry resolves the visitor's country: the CDN's or a proxy's header first (countryHeader), then the GeoIP
// * database. 🔴 Pulse Cloud has Bunny's header on every request, so this fallback changes nothing there; a Community
// * Edition server has no CDN in front, and before the fallback every one of its events was stored with no country
// * at all (found on a clean install, 09-12-2026), while its region and city came from the same database.
func getCountry(c *gin.Context) string {
	if country := countryHeader(c); country != "" {
		return country
	}
	return geoip.Lookup(getClientIP(c)).Country
}

// * countryHeader is the country a CDN or proxy put in front of the request, or "".
func countryHeader(c *gin.Context) string {
	// * 1. Bunny CDN
	if country := c.GetHeader("cdn-requestcountrycode"); country != "" && country != "XX" {
		return ingestnorm.CountryCode(country)
	}

	// * 2. Generic fallback
	if country := c.GetHeader("X-Country"); country != "" {
		return ingestnorm.CountryCode(country)
	}

	return ""
}

// * getCity resolves city via DB-IP GeoIP database lookup, with header fallback.
func getCity(c *gin.Context) string {
	// * 1. DB-IP city lookup by client IP
	if result := geoip.Lookup(getClientIP(c)); result.City != "" {
		return result.City
	}

	// * 2. Generic fallback
	if city := c.GetHeader("X-City"); city != "" {
		return city
	}

	return ""
}

// * getRegion resolves region/state via DB-IP GeoIP database subdivision lookup, with header fallback.
func getRegion(c *gin.Context) string {
	// * 1. DB-IP subdivision lookup by client IP
	if result := geoip.Lookup(getClientIP(c)); result.Region != "" {
		return result.Region
	}

	// * 2. Generic fallback
	if region := c.GetHeader("X-Region"); region != "" {
		return region
	}

	return ""
}

// * generateRandomSessionID generates a truly unique random session ID using UUID v4
// * UUID v4 provides 122 bits of randomness, making collisions statistically impossible
// * even under high load (billions of events per second)
func generateRandomSessionID() string {
	return uuid.New().String()
}

// * is404Page returns true if the page title suggests a 404/not-found page.
func is404Page(title string) bool {
	lower := strings.ToLower(title)
	return strings.Contains(lower, "404") || strings.Contains(lower, "not found")
}

// * make404Event creates a "404" custom event by cloning metadata from the original pageview event.
func make404Event(original *database.Event) *database.Event {
	return &database.Event{
		ID:               database.NewEventID(),
		SiteID:           original.SiteID,
		SessionID:        original.SessionID,
		VisitorID:        original.VisitorID,
		EventName:        "404",
		Path:             original.Path,
		Referrer:         original.Referrer,
		DeviceType:       original.DeviceType,
		Timestamp:        original.Timestamp,
		CreatedAt:        original.CreatedAt,
		UTMSource:        original.UTMSource,
		UTMMedium:        original.UTMMedium,
		UTMCampaign:      original.UTMCampaign,
		UTMTerm:          original.UTMTerm,
		UTMContent:       original.UTMContent,
		Country:          original.Country,
		City:             original.City,
		Region:           original.Region,
		Language:         original.Language,
		Timezone:         original.Timezone,
		Browser:          original.Browser,
		OS:               original.OS,
		ScreenResolution: original.ScreenResolution,
		IsTest:           original.IsTest,
	}
}

// visitorIDPtr is nil for a site on `Session only`.
//
// 🔴 nil, never a pointer to "". An empty-string visitor_id would be a real,
// SHARED identity: every visitor on the site would carry the same one and
// COALESCE(MIN(visitor_id), session_id) would dedupe the whole site down to one
// person. The column is nullable precisely so "no identity" has a representation
// that is not a value.
func visitorIDPtr(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// * inheritIdentity resolves req.AnchorID and returns the identity this request
// * should carry: the anchor pageview's, when every guard passes; otherwise the
// * IP-derived pair it was handed. It never fails the request and never widens
// * what an attacker could do with a guessed id — the id is 128 bits of entropy
// * that only ever lives in one tab's sessionStorage, and even a known id can at
// * most attribute events to that visitor on that site from matching software.
// *
// * Guards, in order, each with its own counter cell so the rollout is measurable:
// *   malformed        not a UUID
// *   not_found        no inheritable row on this site within 32 days (dropped,
// *                    quarantined, marked convicted, aged out, never stored, or —
// *                    on ClickHouse — not applied yet: database.GetIdentityAnchor)
// *   refused_site     a CACHED anchor belongs to another site (the database read
// *                    takes the site, so another site's row is not_found there)
// *   refused_kind     the anchor is not a pageview
// *   refused_profile  the anchor's STORED browser/OS differ from this request's —
// *                    exactly as strong as the site's own collect_device_info: a
// *                    site that stores neither compares empty to empty. Device
// *                    type is deliberately NOT compared: it is screen-influenced
// *                    and a window resize must not split a visitor.
// *   refused_window   found and trusted, but neither the site-local day (session)
// *                    nor the identity window (visitor) matched
// *
// * The two identities inherit INDEPENDENTLY on purpose. A tab left open across
// * site-local midnight keeps its visitor (the person did not change) but starts a
// * new session (the visit unit rotates daily by design, and every bounce/duration
// * reader, funnels and Cerberus key on that). A tab open across a window boundary
// * inherits nothing and re-derives — the same re-mint every visitor gets that day.
func inheritIdentity(ctx context.Context, db EventIngestionStore, cache *identityanchor.Cache, site *database.Site, req *EventRequest, userAgent string, loc *time.Location, sessionID, visitorID string) (string, string) {
	outcome := "refused_window"
	defer func() { metrics.IdentityAnchor.WithLabelValues(outcome).Inc() }()

	if _, err := uuid.Parse(req.AnchorID); err != nil {
		outcome = "malformed"
		return sessionID, visitorID
	}
	// * Cache first, database second — and the order is the whole fix. Events are
	// * written through an asynchronous buffer that flushes every second, so a tab
	// * navigating faster than that names a pageview whose ROW DOES NOT EXIST YET.
	// * Reading `events` alone answered "no such anchor" and minted a new identity for
	// * a visitor mid-click. See internal/identityanchor for the reproduction. On
	// * ClickHouse (CH_READ_IDENTITY_ANCHOR=on) the database arm also lags by pulse-cdc,
	// * which the same two-minute entry covers.
	anchor := cache.Get(ctx, req.AnchorID)
	if anchor == nil {
		var err error
		anchor, err = db.GetIdentityAnchor(ctx, site.ID, req.AnchorID)
		if err != nil {
			// * Logged, counted, and the request proceeds on the IP hash: an identity lookup
			// * must never cost a customer a pageview.
			slog.Warn("identity anchor lookup failed; falling back to IP-derived identity", "error", err, "siteID", site.ID)
			outcome = "error"
			return sessionID, visitorID
		}
		if anchor != nil {
			metrics.IdentityAnchorSource.WithLabelValues("database").Inc()
		}
	}
	if anchor == nil {
		outcome = "not_found"
		return sessionID, visitorID
	}
	if anchor.SiteID != site.ID {
		outcome = "refused_site"
		return sessionID, visitorID
	}
	if anchor.EventName != "pageview" {
		outcome = "refused_kind"
		return sessionID, visitorID
	}

	var browser, os string
	if site.CollectDeviceInfo {
		browser = parseBrowser(userAgent)
		os = parseOSWithHint(userAgent, req.ClientOSHint)
	}
	if derefString(anchor.Browser) != browser || derefString(anchor.OS) != os {
		outcome = "refused_profile"
		return sessionID, visitorID
	}

	now := time.Now().In(loc)
	then := anchor.Timestamp.In(loc)
	inherited := false
	if now.Format("2006-01-02") == then.Format("2006-01-02") {
		// * Would this request have got the anchor's session anyway? "changed" is a visit
		// * the anchor kept together across an address change: what keeping the anchor in
		// * memory only (tracker 1.7.0) costs on a full page load, measured.
		ids := "unchanged"
		if anchor.SessionID != sessionID {
			ids = "changed"
		}
		metrics.IdentityAnchorInheritedIDs.WithLabelValues(ids).Inc()
		sessionID = anchor.SessionID
		inherited = true
	}
	// * Under the daily keys no visitor identity exists, and none may cross the switch: a
	// * tab open over the switch midnight would otherwise copy its monthly visitor_id into
	// * rows that must carry none.
	if !dailyKeysActive(now) && site.IdentityWindowDays != IdentityWindowSessionOnly && anchor.VisitorID != nil &&
		visitorWindowKey(now, site.IdentityWindowDays) == visitorWindowKey(then, site.IdentityWindowDays) {
		visitorID = *anchor.VisitorID
		inherited = true
	}
	if inherited {
		outcome = "inherited"
	}
	return sessionID, visitorID
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
