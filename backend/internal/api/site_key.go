package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/sitescan"
	"github.com/ciphera/pulse-backend/internal/sitesightings"
)

// * The site key at ingest (an internal note, section 3.4).
// *
// * A tag may carry its site's key beside the address (data-site-key="…", sent as `site` by tracker 1.12.0).
// * Ingest resolves a visit's site in this order, and the order is the whole design:
// *
// *   1. AS BEFORE THE KEY: the site registered under the claimed domain (or its www twin), when the page's host is
// *      inside the claim's tree or that site's. Every visit that was accepted before the key takes this path and
// *      lands where it always landed, so the key cannot move or lose existing traffic.
// *   2. Otherwise the live site the key names, when the page's host is inside that site's own tree (keyTree). These
// *      are visits the address alone refuses: a tag without a domain on a subdomain, a tag pasted before the site's
// *      address was changed.
// *   3. Otherwise refused, with the one refusal (refuseIngest), whatever the key says and whether or not the claim
// *      names a site. No refusal shows whether a key exists, and a request from a page outside the claimed domain's
// *      tree cannot tell from its answer whether the domain is registered (refuseIngest says what a client that sets
// *      Origin to the domain itself still learns). What is new is unseen from outside: the page's host is recorded
// *      for the site that is known (internal/sitesightings), the key's before the claim's, never for the demo site.
// *
// * 🔴 The key is proof of nothing. It stands in the site's page source; the page's own address is what admits a
// * visit, in rule 2 as in rule 1. Rule 2 admits no page that could not reach the site by naming its domain.

// SiteKeyStore finds the live site a tag's key names (database.Client.GetSiteForIngestKey): (nil, nil) for a key no
// live site has.
type SiteKeyStore interface {
	GetSiteForIngestKey(ctx context.Context, key string) (*database.Site, error)
}

// WithSiteKeys lets ingest read the site key a tag carries (rule 2 above) and record the page host of a refused
// visit for the site it was meant for. Without it the handler resolves a visit by its address alone and records
// nothing, as before 03-12-2026.
//
// flags carries the kill switch site-key-disabled: engaged, the key is not read and no host is recorded, exactly
// the handler without this option. It fails open (a nil flags reads as not engaged). sightings may be nil.
func WithSiteKeys(keys SiteKeyStore, flags features.Flags, sightings *sitesightings.Recorder) EventHandlerOption {
	return func(o *eventHandlerOptions) {
		o.siteKeys = keys
		o.siteKeyFlags = flags
		o.sightings = sightings
	}
}

// siteKeysOn reports whether this request may read a site key and record a refused page's host: the option was
// passed and the kill switch is not engaged. Asked only on the way to a refusal, never for a visit the address
// admits.
func (o *eventHandlerOptions) siteKeysOn() bool {
	if o.siteKeys == nil {
		return false
	}
	return o.siteKeyFlags == nil || !o.siteKeyFlags.Disabled(features.SiteKeyDisabled, features.FailOpen)
}

// siteKeyOf reads the `site` field of an event. key is the site key it carries, "" when it carries none or
// something that is not one. sent reports whether the field held anything at all, so a damaged key can be counted.
//
// 🔴 The field is `any` on purpose: a tag whose key was mangled (a number, an object, a truncated string) must not
// cost the visit. Typed as a string, such a body would fail to bind and the whole event would be refused with 400.
func siteKeyOf(v any) (key string, sent bool) {
	switch s := v.(type) {
	case nil:
		return "", false
	case string:
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			return "", false
		}
		if database.IsSiteKey(s) {
			return s, true
		}
		return "", true
	default:
		return "", true
	}
}

// requestSourceHost is the host of the page that sent an ingest request, from the header the address check has
// always read first: Origin, else Referer. "" when neither is present, when the one present does not parse, and for
// an opaque origin ("null"). Lower case, never shortened: the address check compares it whole.
func requestSourceHost(c *gin.Context) string {
	raw := c.GetHeader("Origin")
	if raw == "" {
		raw = c.GetHeader("Referer")
	}
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// ingestSource is the address check's verdict on the page that sent a request.
type ingestSource struct {
	// admitted: the page may send for the site.
	admitted bool
	// loopback: the page is on the visitor's own machine (localhost, 127.0.0.1) and inside no tree that was asked.
	// Admitted only on a development server (WithLoopbackOrigins).
	loopback bool
}

// ingestRefusalText is the body of ingest's one refusal.
const ingestRefusalText = "No site in Pulse accepts events for this domain from this page"

// refuseIngest answers a visit no site admits: its claim names no site, or the page is outside the tree of the site
// its claim (or its key) names, or the request names no page at all. ONE answer for all of them, 403 with one body
// (R92, 12-12-2026).
//
// 🔴 Why one. Until 12-12-2026 a claim that named no site was answered 404 "Site not found" and one that named a site
// 403 (or a 202, 402 or 429 from a step above the check), so a request from any page could learn whether a domain is
// registered with Pulse, while the settings route was built not to tell (ScriptSettingsHandler answers an unknown
// domain with the defaults). Now a request from a page outside the claimed domain's tree gets this answer either way.
// Neither the tracker nor the edge spool tells the two old answers apart: the tracker sends again only after a 408, a
// 429 or a 5xx (tracker/script.js, send), and the spool deletes a record ingest answered with any other 4xx
// (spool.classify). The body is true of every cause and singles none out, so a person reading it in a browser's
// network panel learns the two things to check (that the domain is a site in Pulse, and that the page is on that
// site's address) and not which one failed.
//
// ⚠️ What it does NOT hide. A client that sets Origin (or Referer) to the claimed domain itself is admitted when the
// domain is registered, and gets an accepted event's answer (202, or a limit's), and is refused with this answer when
// it is not: any program can set those headers, so that client still learns whether the domain is registered. And the answer's
// timing is not evened out: a site held in the domain cache answers sooner than an unknown domain, which is read from
// the database each time. Closing either would change what ingest accepts or how fast it answers; neither is done.
func refuseIngest(c *gin.Context) {
	c.JSON(http.StatusForbidden, gin.H{"error": ingestRefusalText})
}

// inAddressTree reports whether host is inside d's tree: d itself or one of its subdomains (app.example.com).
func inAddressTree(host, d string) bool {
	return d != "" && (host == d || strings.HasSuffix(host, "."+d))
}

// admitByAddress is the Origin/Referer rule: the page's host must be inside one of the trees, or be a page on the
// visitor's own machine on a server that admits those. An empty host (no Origin and no Referer, or one that does not
// parse) is never admitted.
func admitByAddress(host string, allowLoopback bool, trees ...string) ingestSource {
	for _, d := range trees {
		if inAddressTree(host, d) {
			return ingestSource{admitted: true}
		}
	}
	if host == "localhost" || host == "127.0.0.1" {
		return ingestSource{admitted: allowLoopback, loopback: true}
	}
	return ingestSource{}
}

// keyTree is the address tree a site's key admits pages from: the registered domain without one leading "www.", and
// its subdomains.
//
// The "www." comes off because a site registered as www.example.com is reached today from example.com and every
// subdomain of it, by a tag that names example.com (the twin look-up finds the site, and the page is inside the
// claim's tree). The key therefore admits exactly the pages the address already can, and no others.
func keyTree(registered string) string {
	return sitescan.WithoutWWW(registered)
}

// WithSiteKeyCache wraps a SiteKeyStore so a key's look-up costs no database round trip within ttl, with
// WithSiteDomainCache's rules: a found site is kept for ttl, "not found" and errors are never kept, a site whose
// address can still change is never kept either (addressLocked), and when a refresh fails the last good copy is
// served while it is younger than maxStale. Every caller gets its own copy.
//
// 🔴 A map of its own, never the domain cache's: that one is keyed by the claimed domain, and a claim is any string
// a request sends, so a claim spelled like a key would otherwise be answered with the key's site.
func WithSiteKeyCache(store SiteKeyStore, ttl, maxStale time.Duration) SiteKeyStore {
	return &siteKeyCachingStore{store: store, ttl: ttl, maxStale: maxStale, now: time.Now, entries: map[string]siteDomainEntry{}}
}

type siteKeyCachingStore struct {
	store    SiteKeyStore
	ttl      time.Duration
	maxStale time.Duration
	now      func() time.Time

	mu      sync.Mutex
	entries map[string]siteDomainEntry
}

func (s *siteKeyCachingStore) GetSiteForIngestKey(ctx context.Context, key string) (*database.Site, error) {
	// * Only a string with a key's shape is ever a map key here, so the map holds at most one entry a site.
	if !database.IsSiteKey(key) {
		return nil, nil
	}
	now := s.now()
	s.mu.Lock()
	entry, ok := s.entries[key]
	s.mu.Unlock()
	if ok && now.Sub(entry.fetched) < s.ttl {
		cp := entry.site
		return &cp, nil
	}

	site, err := s.store.GetSiteForIngestKey(ctx, key)
	if err != nil {
		if ok && now.Sub(entry.fetched) < s.maxStale {
			slog.Warn("site key lookup failed; serving the last good copy", "age", now.Sub(entry.fetched).Round(time.Second).String(), "error", err)
			cp := entry.site
			return &cp, nil
		}
		return nil, err
	}
	if site == nil {
		// * A deleted site must stop being served from memory too.
		s.mu.Lock()
		delete(s.entries, key)
		s.mu.Unlock()
		return nil, nil
	}

	s.mu.Lock()
	keep(s.entries, key, site, now)
	s.mu.Unlock()
	cp := *site
	return &cp, nil
}
