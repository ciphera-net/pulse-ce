// Package sitesightings keeps where a site's tracking script ran while ingest refused its visits: the host of the
// page, per site, in site_script_sightings (migration 290). The install status reads it (seen_on), so a site's team
// can be told "your script is running on example.org" or "it ran on your own computer" where there used to be
// nothing but a tag that looked uninstalled (an internal note, section 3.5).
//
// 🔑 WHY A RECORDER AND NOT A DIRECT WRITE: internal/ingestdrops' reason. Note is called on the ingest path, for a
// request that has already been refused; it takes a mutex, touches a map and returns. The only I/O is one
// transaction per flush interval, and only when something is pending.
//
// 🔴 A SIGHTING IS A HINT, NEVER A FACT. The host is whatever a request's Origin (or Referer) said, and anybody can
// post an event that names a site and any Origin. Nothing may act on a row without checking the address itself.
// That is also why everything here is bounded by this package and not by what arrives:
//
//   - only a public DNS name is kept as itself (Classify); a host on somebody's own machine or network is kept as
//     the one name LocalHost, and a public address written as numbers is not kept at all, so the table never holds an
//     IP address or a machine's own name (a name on a home network can carry a person's: "marias-macbook.local");
//   - between two flushes at most maxPendingPerSite hosts are held for one site and maxPending in all, so a flood
//     naming one site cannot push out the others;
//   - the table keeps database.MaxSightingsPerSite hosts a site (the flush trims), and rows not seen for Retention
//     are deleted here, hourly.
package sitesightings

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// LocalHost is the one name every host of kind local is stored under.
const LocalHost = "localhost"

// Retention is how long a host stays after it was last seen.
const Retention = 30 * 24 * time.Hour

// DefaultFlushInterval is how often the recorder writes what is pending. Short on purpose: the setup screen polls
// the install status every few seconds, and "the script ran on your own computer" should show while the person is
// still looking. Nothing is written when nothing is pending, which is nearly always.
const DefaultFlushInterval = 5 * time.Second

const (
	// maxPending bounds the recorder's memory between two flushes, and across failed ones.
	maxPending = 5000
	// maxPendingPerSite is one site's share of it: twice what the table keeps for a site, so that a site whose tag
	// really runs in several places is whole, and a flood naming one site stops here.
	maxPendingPerSite = 2 * database.MaxSightingsPerSite
	// purgeEvery is how often the rows older than Retention are deleted.
	purgeEvery = time.Hour
)

// Outcomes of Note, the labels of pulse_ingest_script_sightings_total.
const (
	outcomeOther      = "other"       // recorded: a public DNS name
	outcomeLocal      = "local"       // recorded as LocalHost
	outcomeNotKept    = "not_kept"    // not a host this package keeps (a numbered public address, not a DNS name)
	outcomeTurnedAway = "turned_away" // a bound was reached
)

// Classify turns the host of a request's Origin (or Referer) into what a sighting stores: the host and its kind.
// ok is false for a host that is not kept at all.
//
//   - A host on the person's own machine or network is kind local and stored as LocalHost, whatever it was called:
//     "localhost", a loopback, private or link-local address, a name without a dot, a name under no public suffix
//     (".local", ".test", ".lan", ".internal": anything the public suffix list does not know), and a name under
//     home.arpa.
//   - A public DNS name is kind other and stored as itself, lower case, without a trailing dot.
//   - A public address written as numbers is not kept: it can be somebody's home connection. Neither is any other
//     name under ".arpa", whose reverse names spell an address out.
//   - Anything that is not a DNS name (empty, too long, a character a host cannot have) is not kept.
//
// Known limit: a DNS name that spells out an address, as some developer services hand out
// ("192-168-1-20.nip.io"), is a name, and is kept as one.
func Classify(raw string) (host, kind string, ok bool) {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
	if h == "" || len(h) > database.MaxSightingHostLen {
		return "", "", false
	}
	if ip := net.ParseIP(h); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			return LocalHost, database.SightingKindLocal, true
		}
		return "", "", false
	}
	if !isDNSName(h) {
		return "", "", false
	}
	if !strings.Contains(h, ".") {
		return LocalHost, database.SightingKindLocal, true
	}
	// * ".arpa" is in the public suffix list as a managed name, so the rule below would keep its hosts as public
	// * ones. They are not: home.arpa is the name reserved for home networks (RFC 8375), and the rest is the
	// * internet's own plumbing, whose reverse names spell out an address ("7.113.0.203.in-addr.arpa").
	if h == "home.arpa" || strings.HasSuffix(h, ".home.arpa") {
		return LocalHost, database.SightingKindLocal, true
	}
	if h == "arpa" || strings.HasSuffix(h, ".arpa") {
		return "", "", false
	}
	// * An unmanaged top-level name is one the public suffix list does not carry: the list then answers the last
	// * label alone, not managed by ICANN. A privately managed suffix ("github.io") is not managed by ICANN either,
	// * but it has a dot, and a site under it is a public site.
	if suffix, icann := publicsuffix.PublicSuffix(h); !icann && !strings.Contains(suffix, ".") {
		return LocalHost, database.SightingKindLocal, true
	}
	return h, database.SightingKindOther, true
}

// isDNSName reports whether h is a DNS name as a browser's page can have one: labels of 1 to 63 characters of a-z,
// 0-9 and "-", none starting or ending with "-". The caller has lower-cased it and bounded its length.
func isDNSName(h string) bool {
	for _, label := range strings.Split(h, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// store is the slice of *database.Client this package needs, so tests drive the recorder without a database.
type store interface {
	FlushScriptSightings(ctx context.Context, batch []database.ScriptSighting) error
	DeleteStaleScriptSightings(ctx context.Context, cutoff time.Time) (int64, error)
}

type key struct {
	siteID string
	host   string
}

type entry struct {
	kind   string
	first  time.Time
	last   time.Time
	events int64
}

// Recorder accumulates sightings in memory and flushes them on an interval. The zero value is not usable; call New.
type Recorder struct {
	db       store
	interval time.Duration
	now      func() time.Time

	mu      sync.Mutex
	pending map[key]*entry
	// perSite counts the pending hosts of each site, for maxPendingPerSite.
	perSite map[string]int
	// turnedAway is how many sightings a bound refused since the last flush, said once per flush.
	turnedAway int64

	lastPurge time.Time
}

// New creates a Recorder. A nil db makes Note a no-op, which keeps the feature off cleanly where it is not wired.
func New(db store, interval time.Duration) *Recorder {
	if interval <= 0 {
		interval = DefaultFlushInterval
	}
	return &Recorder{db: db, interval: interval, now: time.Now, pending: map[key]*entry{}, perSite: map[string]int{}}
}

// Note records that a refused event of the site came from a page on rawHost (the host of the request's Origin, else
// of its Referer). Safe on a nil *Recorder. It never blocks on I/O and never fails: a host that is not kept, or one a
// bound turns away, is counted and dropped.
func (r *Recorder) Note(siteID, rawHost string) {
	if r == nil || r.db == nil || siteID == "" {
		return
	}
	host, kind, ok := Classify(rawHost)
	if !ok {
		metrics.IngestScriptSightings.WithLabelValues(outcomeNotKept).Inc()
		return
	}
	now := r.now().UTC()
	k := key{siteID: siteID, host: host}

	r.mu.Lock()
	e, exists := r.pending[k]
	if !exists {
		if len(r.pending) >= maxPending || r.perSite[siteID] >= maxPendingPerSite {
			r.turnedAway++
			r.mu.Unlock()
			metrics.IngestScriptSightings.WithLabelValues(outcomeTurnedAway).Inc()
			return
		}
		e = &entry{kind: kind, first: now}
		r.pending[k] = e
		r.perSite[siteID]++
	}
	e.last = now
	e.events++
	r.mu.Unlock()

	if kind == database.SightingKindLocal {
		metrics.IngestScriptSightings.WithLabelValues(outcomeLocal).Inc()
	} else {
		metrics.IngestScriptSightings.WithLabelValues(outcomeOther).Inc()
	}
}

// Start runs the flush loop until ctx is cancelled, then flushes once more so a clean shutdown keeps the current
// interval's sightings. Each hour it also deletes the rows older than Retention.
func (r *Recorder) Start(ctx context.Context) {
	if r == nil || r.db == nil {
		slog.Info("script sightings recorder disabled (no database)")
		return
	}
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	slog.Info("script sightings recorder started", "interval", r.interval)
	r.purge(ctx)
	for {
		select {
		case <-ctx.Done():
			// * A fresh context: ctx is already cancelled, so reusing it would fail the last flush for certain.
			flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			r.Flush(flushCtx)
			cancel()
			slog.Info("script sightings recorder stopped")
			return
		case <-ticker.C:
			r.Flush(ctx)
			if r.now().Sub(r.lastPurge) >= purgeEvery {
				r.purge(ctx)
			}
		}
	}
}

// Flush writes what is pending. Exported so a test drives one cycle instead of waiting on a ticker.
//
// 🔴 ON FAILURE THE SIGHTINGS ARE PUT BACK, NOT DISCARDED. FlushScriptSightings applies the whole batch in one
// transaction, so a failure left nothing applied and putting them back is exact. Whatever arrived for the same host
// in the meantime is merged in; a host the bounds have no room for any more is counted as turned away.
func (r *Recorder) Flush(ctx context.Context) {
	if r == nil || r.db == nil {
		return
	}

	r.mu.Lock()
	batch := r.pending
	turnedAway := r.turnedAway
	r.pending = map[key]*entry{}
	r.perSite = map[string]int{}
	r.turnedAway = 0
	r.mu.Unlock()

	if turnedAway > 0 {
		// * Said, because a bound that is hit means either a flood or a bound that is too small.
		slog.Warn("script sightings recorder turned sightings away; a bound was reached",
			"turned_away", turnedAway, "max_pending", maxPending, "max_pending_per_site", maxPendingPerSite,
			"component", "sitesightings")
	}
	if len(batch) == 0 {
		return
	}

	rows := make([]database.ScriptSighting, 0, len(batch))
	for k, e := range batch {
		rows = append(rows, database.ScriptSighting{
			SiteID: k.siteID, Host: k.host, Kind: e.kind, FirstSeenAt: e.first, LastSeenAt: e.last, Events: e.events,
		})
	}

	if err := r.db.FlushScriptSightings(ctx, rows); err != nil {
		slog.Error("failed to flush script sightings; kept for the next attempt",
			"error", err, "sightings", len(rows), "component", "sitesightings")
		metrics.IngestScriptSightingFlushFailures.Inc()

		r.mu.Lock()
		for k, e := range batch {
			if cur, exists := r.pending[k]; exists {
				cur.events += e.events
				if e.first.Before(cur.first) {
					cur.first = e.first
				}
				if e.last.After(cur.last) {
					cur.last = e.last
				}
				continue
			}
			if len(r.pending) >= maxPending || r.perSite[k.siteID] >= maxPendingPerSite {
				r.turnedAway++
				continue
			}
			r.pending[k] = e
			r.perSite[k.siteID]++
		}
		r.mu.Unlock()
	}
}

// purge deletes the rows not seen for Retention. Both replicas run it; the statement is the same whoever runs it.
func (r *Recorder) purge(ctx context.Context) {
	r.lastPurge = r.now()
	deleted, err := r.db.DeleteStaleScriptSightings(ctx, r.now().UTC().Add(-Retention))
	if err != nil {
		// * Counted with every other retention sweep, so the alert on a failing purge sees this table too.
		slog.Error("failed to purge stale script sightings", "error", err, "component", "sitesightings")
		metrics.RetentionPurgeFailures.WithLabelValues("site_script_sightings").Inc()
		return
	}
	if deleted > 0 {
		slog.Info("purged stale script sightings", "deleted", deleted, "retention", Retention.String())
	}
}

// Pending reports how many hosts are waiting for a flush. Test-facing.
func (r *Recorder) Pending() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}
