package api

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// * WithSiteDomainCache wraps an EventIngestionStore so the ingest path resolves a site
// * by domain without a database round trip on every event (PULSE-193).
// *
// * 🔴 Why: before 01-10-2026 every POST /api/v1/events ran `SELECT … FROM sites WHERE
// * domain = $1` under a 3 s deadline. When postgres-main stopped accepting connections
// * for 1–3 s (three times that day, at a site sending ~220 events/min), every event in
// * the window failed with a 500 and was lost: the tracker does not retry. The site row
// * changes rarely; the lookup is the same answer thousands of times a minute.
// *
// * 🔑 Keyed by the CLAIMED domain since 06-11-2026: the lookup it wraps resolves a claim to the site registered
// * under it or under its www twin (database.Client.GetSiteForIngestDomain), so www.x.com -> site x.com is one entry
// * like any other: no database call per event within `ttl`, and the stale-if-error copy covers those sites too. A
// * site created later under the exact spelling takes over within `ttl`, the delay any site change has.
// *
// * The rules, each deliberate:
// *  - A found site is cached for `ttl`. A settings change (excluded paths, collection
// *    switches, deletion) therefore reaches ingest within `ttl` on each replica. That
// *    delay is the price; it is stated here so nobody is surprised by it.
// *  - "Not found" (nil, nil) and errors are NEVER cached: a site created a moment ago
// *    must start counting at once, and a failure must not be remembered.
// *  - 🔴 A site WHOSE ADDRESS CAN STILL CHANGE is never kept (addressLocked): it is read
// *    again for every event, and when the database does not answer, so does nothing here.
// *    That is a site without a first visit (database.ChangeSiteAddress); a copy would go on
// *    answering for the old address after a change. Once a site has its first visit its
// *    address is locked for good, and the copy is kept as above. The cost is one read per
// *    event for as long as the site has no visit. A site that takes visits leaves that
// *    state with the first one it is sent (ingest stamps it where it admits it,
// *    database.Client.StampFirstVisitAt). A site whose every request is turned away (a tag
// *    on another address, the bot rules) stays in it, and anybody can send such requests:
// *    the per-address rate limit in front of ingest bounds them, as it bounds the requests
// *    for an unknown domain, which cost the same read each.
// *  - stale-if-error: when a refresh FAILS and the last good copy is younger than
// *    `maxStale`, that copy is served (and the failure logged), so a database stall
// *    costs no events. Past `maxStale` the error is returned as before. Never for a site
// *    whose address can still change: there is no copy of one. Its events are answered
// *    5xx during a stall, which the tracker sends again for half an hour.
// *  - Every caller gets its own copy of the struct, so nothing a handler does to the
// *    value it was given can change what the next request sees.
func WithSiteDomainCache(store EventIngestionStore, ttl, maxStale time.Duration) EventIngestionStore {
	return &siteDomainCachingStore{
		EventIngestionStore: store,
		ttl:                 ttl,
		maxStale:            maxStale,
		now:                 time.Now,
		entries:             map[string]siteDomainEntry{},
	}
}

type siteDomainEntry struct {
	site    database.Site
	fetched time.Time
}

// addressLocked reports whether a site's address can no longer change, which is what lets a copy of the site be
// kept at all. The rule of both ingest caches (this one and WithSiteKeyCache), in one place so they cannot differ.
//
// An address is locked once the site has its first visit, and the demo's is never changed at all (the same two
// conditions database.ChangeSiteAddress refuses on the row). Every other site's address can still change, so it
// is the only kind a kept copy can be wrong about in a way that matters: see the rules above.
func addressLocked(site *database.Site) bool {
	return site.FirstEventAt != nil || site.IsDemo
}

// keep stores a fresh read of a site under key, or forgets what was kept there when the site's address can still
// change (a copy of another site that held the claim before, say).
func keep(entries map[string]siteDomainEntry, key string, site *database.Site, now time.Time) {
	if !addressLocked(site) {
		delete(entries, key)
		return
	}
	entries[key] = siteDomainEntry{site: *site, fetched: now}
}

type siteDomainCachingStore struct {
	EventIngestionStore
	ttl      time.Duration
	maxStale time.Duration
	now      func() time.Time

	mu      sync.Mutex
	entries map[string]siteDomainEntry
}

func (s *siteDomainCachingStore) GetSiteForIngestDomain(ctx context.Context, domain string) (*database.Site, error) {
	now := s.now()
	s.mu.Lock()
	entry, ok := s.entries[domain]
	s.mu.Unlock()
	if ok && now.Sub(entry.fetched) < s.ttl {
		cp := entry.site
		return &cp, nil
	}

	site, err := s.EventIngestionStore.GetSiteForIngestDomain(ctx, domain)
	if err != nil {
		if ok && now.Sub(entry.fetched) < s.maxStale {
			// * Named by the copy's site, never by the claimed address (R90).
			slog.Warn("site lookup failed; serving the last good copy", "siteID", entry.site.ID, "age", now.Sub(entry.fetched).Round(time.Second).String(), "error", err)
			cp := entry.site
			return &cp, nil
		}
		return nil, err
	}
	if site == nil {
		// A deleted (or never-created) site must stop being served from memory too.
		s.mu.Lock()
		delete(s.entries, domain)
		s.mu.Unlock()
		return nil, nil
	}

	s.mu.Lock()
	keep(s.entries, domain, site, now)
	s.mu.Unlock()
	cp := *site
	return &cp, nil
}
