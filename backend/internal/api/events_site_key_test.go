package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/sitesightings"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// * The site key at the handler (an internal note, section 3.4): one test per row of
// * the design's table. The store's half (which site a key names, a site pending deletion naming none) is the real
// * query's and is proven against Postgres in database/site_key_db_test.go.
// *
// * Assertions are on the stored row and on what was recorded, never on the status alone: ingest answers 202 on
// * paths that store nothing.

const (
	keyOfExample = "aaaaaaaaaaaaaaaa"
	keyOfOther   = "bbbbbbbbbbbbbbbb"
	keyOfNobody  = "cccccccccccccccc"
)

// keyedSite is a site registered under `domain` with `key`, collecting what the ordinary handler tests collect, and
// referrers too.
func keyedSite(id, domain, key string) *database.Site {
	return &database.Site{
		ID: id, Domain: domain, SiteKey: key, UserID: "u1",
		CollectPagePaths: true, CollectReferrers: true, CollectGeoData: "none",
	}
}

// sightingSink is the recorder's store: it keeps what a flush hands it.
type sightingSink struct {
	mu   sync.Mutex
	rows []database.ScriptSighting
}

func (s *sightingSink) FlushScriptSightings(_ context.Context, batch []database.ScriptSighting) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = append(s.rows, batch...)
	return nil
}

func (s *sightingSink) DeleteStaleScriptSightings(context.Context, time.Time) (int64, error) {
	return 0, nil
}

// siteKeyRig is a handler with the site key switched on, over a store the test fills: which claims resolve, which
// keys resolve, and what the key look-up answers when it fails.
type siteKeyRig struct {
	t        *testing.T
	byClaim  map[string]*database.Site
	byKey    map[string]*database.Site
	keyErr   error
	keyAsked []string
	flags    *featurestest.Fake
	sink     *sightingSink
	recorder *sitesightings.Recorder
	stored   []*database.Event
	// loopback builds the handler as a development server does (WithLoopbackOrigins(true)).
	loopback bool
	// withoutOption builds the handler without WithSiteKeys, as before 03-12-2026.
	withoutOption bool
}

// newSiteKeyRig registers every site under its own domain and its own key.
func newSiteKeyRig(t *testing.T, sites ...*database.Site) *siteKeyRig {
	t.Helper()
	sink := &sightingSink{}
	r := &siteKeyRig{
		t: t, byClaim: map[string]*database.Site{}, byKey: map[string]*database.Site{},
		flags: featurestest.New(), sink: sink, recorder: sitesightings.New(sink, time.Hour),
	}
	for _, s := range sites {
		r.byClaim[s.Domain] = s
		r.byKey[s.SiteKey] = s
	}
	return r
}

func (r *siteKeyRig) GetSiteForIngestKey(_ context.Context, key string) (*database.Site, error) {
	r.keyAsked = append(r.keyAsked, key)
	if r.keyErr != nil {
		return nil, r.keyErr
	}
	site := r.byKey[key]
	if site == nil {
		return nil, nil
	}
	cp := *site
	return &cp, nil
}

// post sends one pageview. fields are the body's fields beside `url` (domain, site, referrer, …); the page is
// https://<pageHost>/pricing, and the request's Origin names that host unless headers says otherwise (an empty
// header value removes it).
func (r *siteKeyRig) post(pageHost string, fields map[string]any, headers map[string]string) *httptest.ResponseRecorder {
	r.t.Helper()
	gin.SetMode(gin.TestMode)
	db := &mockEventStore{
		getSiteByDomain: func(_ context.Context, domain string) (*database.Site, error) {
			site := r.byClaim[domain]
			if site == nil {
				return nil, nil
			}
			cp := *site
			return &cp, nil
		},
		createEvent: func(_ context.Context, event *database.Event) error {
			r.stored = append(r.stored, event)
			return nil
		},
	}
	opts := []EventHandlerOption{WithLoopbackOrigins(r.loopback)}
	if !r.withoutOption {
		opts = append(opts, WithSiteKeys(r, r.flags, r.recorder))
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil, opts...))

	body := map[string]any{"url": "https://" + pageHost + "/pricing"}
	for k, v := range fields {
		body[k] = v
	}
	raw, err := json.Marshal(body)
	if err != nil {
		r.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Origin", "https://"+pageHost)
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// seen flushes the recorder and returns every sighting written so far.
func (r *siteKeyRig) seen() []database.ScriptSighting {
	r.t.Helper()
	r.recorder.Flush(context.Background())
	r.sink.mu.Lock()
	defer r.sink.mu.Unlock()
	return append([]database.ScriptSighting(nil), r.sink.rows...)
}

func (r *siteKeyRig) requireStoredOn(label string, w *httptest.ResponseRecorder, siteID string) *database.Event {
	r.t.Helper()
	if len(r.stored) != 1 {
		r.t.Fatalf("%s: %d event(s) stored, want 1 (status %d, %s)", label, len(r.stored), w.Code, strings.TrimSpace(w.Body.String()))
	}
	if r.stored[0].SiteID != siteID {
		r.t.Fatalf("%s: event stored on site %q, want %q", label, r.stored[0].SiteID, siteID)
	}
	if w.Code != http.StatusAccepted {
		r.t.Fatalf("%s: status %d, want 202", label, w.Code)
	}
	return r.stored[0]
}

func (r *siteKeyRig) requireRefused(label string, w *httptest.ResponseRecorder, wantStatus int) {
	r.t.Helper()
	if w.Code != wantStatus || len(r.stored) != 0 {
		r.t.Fatalf("%s: status %d with %d event(s) stored, want %d and none (%s)", label, w.Code, len(r.stored), wantStatus, strings.TrimSpace(w.Body.String()))
	}
}

func requireOneSighting(t *testing.T, label string, got []database.ScriptSighting, siteID, host, kind string) {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("%s: %d sighting(s) recorded, want 1: %+v", label, len(got), got)
	}
	if got[0].SiteID != siteID || got[0].Host != host || got[0].Kind != kind || got[0].Events != 1 {
		t.Fatalf("%s: recorded %+v, want site %q host %q kind %q events 1", label, got[0], siteID, host, kind)
	}
}

// * Rule 1 is the handler of before the key: a visit the address admits takes it, lands where it always landed, and
// * the key is never looked up, whatever key the tag carries (its own site's, another site's, none).
// *
// * MUTATION CHECK: ask the key before the address (drop `!source.admitted` from the key block's condition) and the
// * look-up count goes red; let a key that names another site take a visit its claim's site admits and the event
// * lands on site-other.
func TestAVisitTheAddressAdmitsNeverAsksTheKey(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)
	other := keyedSite("site-other", "other.net", keyOfOther)

	for _, tc := range []struct {
		label, page string
		key         any
	}{
		{"its own key, the registered page", "example.com", keyOfExample},
		{"its own key, a subdomain", "shop.example.com", keyOfExample},
		{"another site's key", "example.com", keyOfOther},
		{"a key no site has", "example.com", keyOfNobody},
		{"no key", "example.com", nil},
	} {
		rig := newSiteKeyRig(t, example, other)
		fields := map[string]any{"domain": "example.com"}
		if tc.key != nil {
			fields["site"] = tc.key
		}
		w := rig.post(tc.page, fields, nil)
		rig.requireStoredOn(tc.label, w, "site-example")
		if len(rig.keyAsked) != 0 {
			t.Errorf("%s: the key was looked up %d time(s); a visit the address admits never asks it", tc.label, len(rig.keyAsked))
		}
		if got := rig.seen(); len(got) != 0 {
			t.Errorf("%s: an accepted visit recorded a sighting: %+v", tc.label, got)
		}
	}
}

// * Rule 2, the case the key exists for: a tag without a domain on a subdomain claims that subdomain, which names no
// * site, and before the key the visit was refused. The key names the site, the page is inside its tree, and
// * the visit is counted there. The same for a tag that still names the address the site had before it was changed.
// *
// * MUTATION CHECK: never take the key's site (drop `site, source, viaKey = keySite, bySite, true`) and both cases
// * go red with the refusal; drop the resolutions counter and the count goes red; count a www-twin resolution for a visit
// * found by its key (drop the `viaKey` branch around the twin counter) and the twin counter moves.
func TestTheKeySavesAVisitWhoseClaimNamesNoSite(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)
	resolved := testutil.ToFloat64(metrics.IngestSiteKeyResolutions)
	twinApex := testutil.ToFloat64(metrics.IngestWWWTwinResolutions.WithLabelValues("apex"))
	twinWWW := testutil.ToFloat64(metrics.IngestWWWTwinResolutions.WithLabelValues("www"))

	rig := newSiteKeyRig(t, example)
	w := rig.post("blog.example.com", map[string]any{"domain": "blog.example.com", "site": keyOfExample}, nil)
	rig.requireStoredOn("a tag without a domain on a subdomain", w, "site-example")

	// * The site's address was changed from old-address.net to example.com; the pasted tag still names the old one.
	rig = newSiteKeyRig(t, example)
	w = rig.post("example.com", map[string]any{"domain": "old-address.net", "site": keyOfExample}, nil)
	rig.requireStoredOn("a tag that names the address the site had before", w, "site-example")

	// * The Referer arm reads the same check.
	rig = newSiteKeyRig(t, example)
	w = rig.post("blog.example.com", map[string]any{"domain": "blog.example.com", "site": keyOfExample},
		map[string]string{"Origin": "", "Referer": "https://blog.example.com/pricing"})
	rig.requireStoredOn("Referer only", w, "site-example")

	if got := testutil.ToFloat64(metrics.IngestSiteKeyResolutions) - resolved; got != 3 {
		t.Errorf("pulse_ingest_site_key_resolutions_total rose by %v, want 3", got)
	}
	if a, wv := testutil.ToFloat64(metrics.IngestWWWTwinResolutions.WithLabelValues("apex"))-twinApex, testutil.ToFloat64(metrics.IngestWWWTwinResolutions.WithLabelValues("www"))-twinWWW; a != 0 || wv != 0 {
		t.Errorf("the www-twin counter rose (apex %v, www %v) for visits found by their key; it counts claim resolutions only", a, wv)
	}
}

// * A site registered as www.example.com whose tag names that, on the apex page: before the key this was refused
// * (example.com is outside www.example.com's tree, and the claim is the same host). The key's tree is the
// * registered domain without its "www.", the pages that could always reach the site by naming example.com. The
// * claim's own site carries the key, so nothing is looked up.
// *
// * MUTATION CHECK: make keyTree return the registered domain unchanged and this goes red (403); look the key up even
// * when the claim's site carries it (drop the `keySite.SiteKey != key` test) and the look-up count goes red.
func TestTheKeySavesTheApexPageOfASiteRegisteredWithWWW(t *testing.T) {
	site := keyedSite("site-www", "www.example.com", keyOfExample)

	rig := newSiteKeyRig(t, site)
	w := rig.post("example.com", map[string]any{"domain": "www.example.com", "site": keyOfExample}, nil)
	rig.requireStoredOn("the apex page of a site registered with www", w, "site-www")
	if len(rig.keyAsked) != 0 {
		t.Errorf("the key was looked up %d time(s); the claim's own site carries it", len(rig.keyAsked))
	}

	// * Without the key it stays refused, as before.
	rig = newSiteKeyRig(t, site)
	w = rig.post("example.com", map[string]any{"domain": "www.example.com"}, nil)
	rig.requireRefused("the same page without a key", w, http.StatusForbidden)
}

// * The claim names a site pending deletion (the store answers no site for it, as for an unknown domain), the key
// * names a live one, and the page is the live site's: counted there.
// *
// * MUTATION CHECK: ask the key only when the claim names a site (add `site != nil` to the key block's condition)
// * and this goes red with the refusal.
func TestTheKeySavesAVisitWhoseClaimNamesADeletedSite(t *testing.T) {
	live := keyedSite("site-live", "example.com", keyOfExample)
	rig := newSiteKeyRig(t, live)
	w := rig.post("example.com", map[string]any{"domain": "deleted-site.net", "site": keyOfExample}, nil)
	rig.requireStoredOn("a deleted site's domain with a live site's key", w, "site-live")
}

// * Rule 3: a page outside the key's tree is refused, exactly as before the key, and the page's host is recorded
// * for the site the key names. Two shapes: the claim names the same site, and the claim names no site. Both get the one
// * refusal (refuseIngest).
// *
// * MUTATION CHECK: admit any page for a key that names a site (make admitByAddress answer admitted) and both go red
// * (stored); drop either Note call and its sighting goes red; record under the claim's site when a key names
// * another (swap `meant`) and the third case goes red.
func TestAPageOutsideTheKeysTreeIsRefusedAndRecorded(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)
	other := keyedSite("site-other", "other.net", keyOfOther)
	byKey := testutil.ToFloat64(metrics.IngestOriginRefusals.WithLabelValues("key"))
	unknown := testutil.ToFloat64(metrics.IngestUnknownDomainEvents)

	// * The address was registered wrong: the tag is example.com's, the page is on example.org.
	rig := newSiteKeyRig(t, example)
	w := rig.post("example.org", map[string]any{"domain": "example.com", "site": keyOfExample}, nil)
	rig.requireRefused("claim and key name the site, the page is elsewhere", w, http.StatusForbidden)
	requireOneSighting(t, "claim and key name the site", rig.seen(), "site-example", "example.org", database.SightingKindOther)

	// * The claim names nothing (a tag without a domain on a staging host of another domain).
	rig = newSiteKeyRig(t, example)
	w = rig.post("staging.other-host.dev", map[string]any{"domain": "staging.other-host.dev", "site": keyOfExample}, nil)
	rig.requireRefused("the claim names no site, the key does, the page is elsewhere", w, http.StatusForbidden)
	requireOneSighting(t, "the claim names no site", rig.seen(), "site-example", "staging.other-host.dev", database.SightingKindOther)

	// * The claim names one site and the key another, and the page is in neither tree: the record goes to the key's.
	rig = newSiteKeyRig(t, example, other)
	w = rig.post("elsewhere.org", map[string]any{"domain": "other.net", "site": keyOfExample}, nil)
	rig.requireRefused("claim and key name different sites", w, http.StatusForbidden)
	requireOneSighting(t, "claim and key name different sites", rig.seen(), "site-example", "elsewhere.org", database.SightingKindOther)

	if got := testutil.ToFloat64(metrics.IngestOriginRefusals.WithLabelValues("key")) - byKey; got != 3 {
		t.Errorf(`pulse_ingest_origin_refusals_total{known="key"} rose by %v, want 3`, got)
	}
	if got := testutil.ToFloat64(metrics.IngestUnknownDomainEvents) - unknown; got != 1 {
		t.Errorf("pulse_ingest_unknown_domain_events_total rose by %v, want 1 (the refusal whose claim names no site)", got)
	}
}

// * No answer shows whether a key exists: a refusal is the same, byte for byte, whether the tag carried the site's
// * key, another site's, a key no site has, or none. (Since 12-12-2026 it is also the same whether the claim names a
// * site or not: TestARefusalDoesNotTellWhetherTheDomainIsRegistered.)
// *
// * MUTATION CHECK: answer a site known only by its key with another refusal (the natural reading of "a site is
// * known": the status or the body of a claim that names it) and the second claim's group goes red; put anything about
// * the key into the refusal's body and both groups go red.
func TestARefusalIsAnsweredTheSameWhateverTheKey(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)
	other := keyedSite("site-other", "other.net", keyOfOther)

	answer := func(claim string, key any) (int, string) {
		rig := newSiteKeyRig(t, example, other)
		fields := map[string]any{"domain": claim}
		if key != nil {
			fields["site"] = key
		}
		w := rig.post("elsewhere.org", fields, nil)
		if len(rig.stored) != 0 {
			t.Fatalf("claim %q key %v: an event was stored", claim, key)
		}
		return w.Code, w.Body.String()
	}

	for _, claim := range []string{"example.com", "no-such-site.net"} {
		wantCode, wantBody := answer(claim, nil)
		for _, key := range []any{keyOfExample, keyOfOther, keyOfNobody, "not a key", 42} {
			if code, body := answer(claim, key); code != wantCode || body != wantBody {
				t.Errorf("claim %q, key %v: answered %d %s, want what a tag without a key gets: %d %s", claim, key, code, body, wantCode, wantBody)
			}
		}
	}
}

// * A test from the person's own computer: refused in production as before, counted as the loopback refusal it
// * always was, and recorded for the site as a local page, under the one name every local host gets.
// *
// * MUTATION CHECK: drop the loopback counter from the refusal and its count goes red; record the host as it came
// * (skip sitesightings.Classify's local rule) and the kind goes red.
func TestALocalPageIsRefusedAndRecordedAsLocal(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)
	loopback := testutil.ToFloat64(metrics.IngestLoopbackOriginRefusals)

	rig := newSiteKeyRig(t, example)
	w := rig.post("localhost", map[string]any{"domain": "example.com", "site": keyOfExample},
		map[string]string{"Origin": "http://localhost:3000"})
	rig.requireRefused("a page on localhost", w, http.StatusForbidden)
	requireOneSighting(t, "a page on localhost", rig.seen(), "site-example", sitesightings.LocalHost, database.SightingKindLocal)

	if got := testutil.ToFloat64(metrics.IngestLoopbackOriginRefusals) - loopback; got != 1 {
		t.Errorf("pulse_ingest_loopback_origin_refusals_total rose by %v, want 1", got)
	}
}

// * Every tag pasted before the key has none. Its refusal is answered as it always was, and is now recorded for the
// * site its claim names, so a tag pasted on the wrong domain before 03-12-2026 can be shown to its team too.
// *
// * MUTATION CHECK: record only when a key named the site (guard the Note with `keySite != nil`) and the sighting
// * goes red; drop the claim label's counter and its count goes red.
func TestARefusedTagWithoutAKeyIsRecordedForTheSiteItsClaimNames(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)
	byClaim := testutil.ToFloat64(metrics.IngestOriginRefusals.WithLabelValues("claim"))

	rig := newSiteKeyRig(t, example)
	w := rig.post("example.org", map[string]any{"domain": "example.com"}, nil)
	rig.requireRefused("a tag without a key on another domain", w, http.StatusForbidden)
	requireOneSighting(t, "a tag without a key", rig.seen(), "site-example", "example.org", database.SightingKindOther)

	if got := testutil.ToFloat64(metrics.IngestOriginRefusals.WithLabelValues("claim")) - byClaim; got != 1 {
		t.Errorf(`pulse_ingest_origin_refusals_total{known="claim"} rose by %v, want 1`, got)
	}
}

// * A request with neither Origin nor Referer has no page a key could admit and no host to record: refused as before
// * the key, the key never asked, nothing recorded. The same for an opaque origin ("null").
// *
// * MUTATION CHECK: drop `pageHost != ""` from the key block's condition and the look-up count goes red; drop it
// * from the refusal's Note and the recorder is handed an empty host (counted as not kept, which this test reads).
func TestARequestWithoutAPageHostNeverAsksTheKey(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)
	notKept := testutil.ToFloat64(metrics.IngestScriptSightings.WithLabelValues("not_kept"))

	for _, tc := range []struct {
		label, claim string
		headers      map[string]string
		want         int
	}{
		{"no headers, the claim names the site", "example.com", map[string]string{"Origin": ""}, http.StatusForbidden},
		{"no headers, the claim names nothing", "no-such-site.net", map[string]string{"Origin": ""}, http.StatusForbidden},
		{"an opaque origin", "example.com", map[string]string{"Origin": "null"}, http.StatusForbidden},
	} {
		rig := newSiteKeyRig(t, example)
		w := rig.post("example.com", map[string]any{"domain": tc.claim, "site": keyOfExample}, tc.headers)
		rig.requireRefused(tc.label, w, tc.want)
		if len(rig.keyAsked) != 0 {
			t.Errorf("%s: the key was looked up; without a page host there is nothing it could admit", tc.label)
		}
		if got := rig.seen(); len(got) != 0 {
			t.Errorf("%s: a sighting was recorded without a host: %+v", tc.label, got)
		}
	}
	if got := testutil.ToFloat64(metrics.IngestScriptSightings.WithLabelValues("not_kept")) - notKept; got != 0 {
		t.Errorf("the recorder was handed %v empty host(s); a refusal without a page host records nothing", got)
	}
}

// * A damaged key never costs a visit: whatever stands in `site` (a number, an object, a list, a boolean, a string
// * that is no key, an empty string, null), a visit the address admits is stored as if the field were absent, and
// * never refused as a bad request. Something that is not a key and not empty is counted.
// *
// * MUTATION CHECK: type EventRequest.Site as a string and the number, the object, the list and the boolean go red
// * with 400; count an empty string or null as invalid and the count goes red.
func TestADamagedKeyNeverRefusesTheRequest(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)
	invalid := testutil.ToFloat64(metrics.IngestSiteKeyInvalid)

	// * Admitted by the address: stored, and the damaged key is not even read (rule 1 asks no key).
	for label, v := range map[string]any{
		"a number": 42, "an object": map[string]any{"k": "v"}, "a list": []any{"a"}, "a boolean": true,
		"a string that is no key": "ABCDEFG", "an empty string": "", "null": nil,
	} {
		rig := newSiteKeyRig(t, example)
		w := rig.post("example.com", map[string]any{"domain": "example.com", "site": v}, nil)
		rig.requireStoredOn(label, w, "site-example")
	}
	if got := testutil.ToFloat64(metrics.IngestSiteKeyInvalid) - invalid; got != 0 {
		t.Errorf("pulse_ingest_site_key_invalid_total rose by %v for visits the address admits; their key is never read", got)
	}

	// * Refused by the address: answered as a tag without a key, and what is not a key is counted, once each.
	for label, tc := range map[string]struct {
		v       any
		counted float64
	}{
		"a number": {42, 1}, "an object": {map[string]any{"k": "v"}, 1}, "a string that is no key": {"ABCDEFG", 1},
		"a key one character short": {keyOfExample[:15], 1}, "an empty string": {"", 0}, "null": {nil, 0},
	} {
		before := testutil.ToFloat64(metrics.IngestSiteKeyInvalid)
		rig := newSiteKeyRig(t, example)
		w := rig.post("example.org", map[string]any{"domain": "example.com", "site": tc.v}, nil)
		rig.requireRefused(label, w, http.StatusForbidden)
		if len(rig.keyAsked) != 0 {
			t.Errorf("%s: something that is not a key was looked up", label)
		}
		if got := testutil.ToFloat64(metrics.IngestSiteKeyInvalid) - before; got != tc.counted {
			t.Errorf("%s: pulse_ingest_site_key_invalid_total rose by %v, want %v", label, got, tc.counted)
		}
	}

	// * A key in upper case is the key: an attribute's case is not the tag's to keep.
	rig := newSiteKeyRig(t, example)
	w := rig.post("blog.example.com", map[string]any{"domain": "blog.example.com", "site": strings.ToUpper(keyOfExample)}, nil)
	rig.requireStoredOn("the key in upper case", w, "site-example")
}

// * The kill switch site-key-disabled returns ingest to the address alone: a visit only the key could save is refused
// * as before the key, the key is not looked up, and a refused page's host is not recorded. Released, both work again.
// * Until the rules have loaded the key is honoured (the switch fails open).
// *
// * MUTATION CHECK: ignore the switch in siteKeysOn and every engaged assertion goes red; make it fail closed and
// * the not-loaded case goes red.
func TestTheKillSwitchReturnsIngestToTheAddressAlone(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)
	saved := map[string]any{"domain": "blog.example.com", "site": keyOfExample}
	refused := map[string]any{"domain": "example.com", "site": keyOfExample}

	rig := newSiteKeyRig(t, example)
	rig.flags.Set(features.SiteKeyDisabled, true)
	w := rig.post("blog.example.com", saved, nil)
	rig.requireRefused("engaged: a visit only the key could save", w, http.StatusForbidden)
	w = rig.post("example.org", refused, nil)
	rig.requireRefused("engaged: a page outside the tree", w, http.StatusForbidden)
	if len(rig.keyAsked) != 0 {
		t.Errorf("engaged: the key was looked up %d time(s)", len(rig.keyAsked))
	}
	if got := rig.seen(); len(got) != 0 {
		t.Errorf("engaged: a sighting was recorded: %+v", got)
	}

	rig.flags.Set(features.SiteKeyDisabled, false)
	w = rig.post("blog.example.com", saved, nil)
	rig.requireStoredOn("released: the same visit", w, "site-example")

	rig = newSiteKeyRig(t, example)
	rig.flags.SetReady(false)
	w = rig.post("blog.example.com", saved, nil)
	rig.requireStoredOn("the rules have not loaded: the key is honoured", w, "site-example")
}

// * Without the option the handler is the one of before 03-12-2026: the key is not read and nothing is recorded.
// *
// * MUTATION CHECK: the option's absence is guarded twice (the key block's `options.siteKeys != nil` and
// * siteKeysOn's own). Drop both and the handler calls a nil store; drop either alone and nothing changes.
func TestWithoutTheOptionTheHandlerIgnoresTheKey(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)

	rig := newSiteKeyRig(t, example)
	rig.withoutOption = true
	w := rig.post("blog.example.com", map[string]any{"domain": "blog.example.com", "site": keyOfExample}, nil)
	rig.requireRefused("a visit only the key could save", w, http.StatusForbidden)
	w = rig.post("example.org", map[string]any{"domain": "example.com", "site": keyOfExample}, nil)
	rig.requireRefused("a page outside the tree", w, http.StatusForbidden)
	if len(rig.keyAsked) != 0 || len(rig.seen()) != 0 {
		t.Errorf("without the option the key was looked up (%d) or a sighting recorded", len(rig.keyAsked))
	}
}

// * A key look-up that fails is not a refusal: answered 500, as a failed domain look-up is, so the tracker and the
// * edge spool send the visit again and it is decided once the database answers. Nothing is stored or recorded.
// *
// * MUTATION CHECK: treat a failed look-up as "no such key" and this goes red (the refusal where 500 is wanted).
func TestAFailedKeyLookupIsAnsweredLikeAFailedDomainLookup(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)

	rig := newSiteKeyRig(t, example)
	rig.keyErr = errors.New("connection refused")
	w := rig.post("blog.example.com", map[string]any{"domain": "blog.example.com", "site": keyOfExample}, nil)
	rig.requireRefused("the key look-up failed", w, http.StatusInternalServerError)
	if got := strings.TrimSpace(w.Body.String()); got != `{"error":"Failed to process event"}` {
		t.Errorf("body %s, want the failed domain look-up's", got)
	}
	if got := rig.seen(); len(got) != 0 {
		t.Errorf("a sighting was recorded for a visit nothing was decided about: %+v", got)
	}
}

// * A site found by its key is the site for everything after it. The claim may be a subdomain the tag auto-detected or
// * the address the site had before, so a referrer is the site's own when it names the registered domain, and when
// * it names the claim: neither is a referral. A referrer from anywhere else is kept.
// *
// * MUTATION CHECK: compare referrers with the claim alone for a visit found by its key (use `domain` where
// * `ownDomain` stands) and the registered-domain case goes red: the site's own address is stored as a referrer.
func TestAVisitFoundByItsKeyReadsReferrersAgainstTheSitesOwnDomain(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)

	stored := func(referrer string) *database.Event {
		rig := newSiteKeyRig(t, example)
		w := rig.post("blog.example.com", map[string]any{"domain": "blog.example.com", "site": keyOfExample, "referrer": referrer}, nil)
		return rig.requireStoredOn("referrer "+referrer, w, "site-example")
	}
	referrerOf := func(e *database.Event) string {
		if e.Referrer == nil {
			return ""
		}
		return *e.Referrer
	}

	for _, own := range []string{"https://example.com/", "https://www.example.com/about", "https://blog.example.com/first-post"} {
		if got := referrerOf(stored(own)); strings.Contains(got, "example.com") {
			t.Errorf("referrer %s was stored as %q; it is the site's own address, not a referral", own, got)
		}
	}
	if got := referrerOf(stored("https://news.example.net/story")); got != "news.example.net" {
		t.Errorf("an outside referrer was stored as %q, want news.example.net", got)
	}
}

// * A visit found by its key is answered exactly like one found by its claim: the same status and the same body
// * shape (status, id, c), so the answer does not show which rule took the visit.
// *
// * MUTATION CHECK: add a field to the answer of a visit found by its key and the key sets differ.
func TestAVisitFoundByItsKeyIsAnsweredLikeAnyAcceptedVisit(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)

	keysOf := func(w *httptest.ResponseRecorder) string {
		var body map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("body is not JSON: %s", w.Body.String())
		}
		names := make([]string, 0, len(body))
		for k := range body {
			names = append(names, k)
		}
		return strings.Join(sortedStrings(names), ",") + " status=" + string(body["status"]) + " c=" + string(body["c"])
	}

	byClaim := newSiteKeyRig(t, example)
	wClaim := byClaim.post("example.com", map[string]any{"domain": "example.com", "site": keyOfExample}, nil)
	byClaim.requireStoredOn("found by its claim", wClaim, "site-example")

	byKey := newSiteKeyRig(t, example)
	wKey := byKey.post("blog.example.com", map[string]any{"domain": "blog.example.com", "site": keyOfExample}, nil)
	byKey.requireStoredOn("found by its key", wKey, "site-example")

	if a, b := keysOf(wClaim), keysOf(wKey); a != b || wClaim.Code != wKey.Code {
		t.Errorf("found by its key the visit is answered %d %s; found by its claim %d %s", wKey.Code, b, wClaim.Code, a)
	}
}

// * The demo site has a key like every site, and its fence does not care how the site was found: a request that
// * reaches it by its key is answered like an accepted event and nothing is stored, as for one that names its domain.
// *
// * MUTATION CHECK: move the demo fence above the key's look-up (so a site found by its key never passes it) and an
// * event is stored on the demo site.
func TestTheDemoSiteFoundByItsKeyStoresNothing(t *testing.T) {
	demo := keyedSite("site-demo", "demo-shop.example", keyOfExample)
	demo.IsDemo = true
	fenced := testutil.ToFloat64(metrics.IngestDemoSiteEvents)

	rig := newSiteKeyRig(t, demo)
	w := rig.post("www.demo-shop.example", map[string]any{"domain": "some-other-claim.net", "site": keyOfExample}, nil)
	if w.Code != http.StatusAccepted || len(rig.stored) != 0 {
		t.Fatalf("status %d with %d event(s) stored, want 202 and none", w.Code, len(rig.stored))
	}
	if got := testutil.ToFloat64(metrics.IngestDemoSiteEvents) - fenced; got != 1 {
		t.Errorf("pulse_ingest_demo_site_events_total rose by %v, want 1", got)
	}
}

// * A development server admits a page on localhost for every site (WithLoopbackOrigins), by the key as by the claim.
// *
// * MUTATION CHECK: pass false for the loopback rule in the key's admission and this goes red (the refusal).
func TestADevelopmentServerAdmitsALocalPageByKeyToo(t *testing.T) {
	example := keyedSite("site-example", "example.com", keyOfExample)

	rig := newSiteKeyRig(t, example)
	rig.loopback = true
	w := rig.post("localhost", map[string]any{"domain": "localhost", "site": keyOfExample},
		map[string]string{"Origin": "http://localhost:3000"})
	rig.requireStoredOn("a local page on a development server, found by its key", w, "site-example")
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// * The demo site's fence forbids every write for the demo site, and a sighting is one (site_script_sightings, flushed
// * to Postgres). A refused request whose KEY names the demo site records nothing, whatever its claim names: no site,
// * or an ordinary site whose tree the page is outside too. The control is the same request with an ordinary site's
// * key, which records that site's sighting.
// *
// * MUTATION CHECK: drop the demo test from either Note and its case goes red.
func TestAKeyThatNamesTheDemoSiteRecordsNoSighting(t *testing.T) {
	demo := keyedSite("site-demo", "demo-shop.example", keyOfExample)
	demo.IsDemo = true
	other := keyedSite("site-other", "other.net", keyOfOther)

	for _, tc := range []struct{ label, claim string }{
		{"the claim names no site", "no-such-site.net"},
		{"the claim names an ordinary site", "other.net"},
	} {
		rig := newSiteKeyRig(t, demo, other)
		w := rig.post("elsewhere.org", map[string]any{"domain": tc.claim, "site": keyOfExample}, nil)
		rig.requireRefused(tc.label, w, http.StatusForbidden)
		if got := rig.seen(); len(got) != 0 {
			t.Errorf("%s, the demo site's key: recorded %+v; nothing may be written for the demo site", tc.label, got)
		}
	}

	rig := newSiteKeyRig(t, demo, other)
	w := rig.post("elsewhere.org", map[string]any{"domain": "no-such-site.net", "site": keyOfOther}, nil)
	rig.requireRefused("control: an ordinary site's key", w, http.StatusForbidden)
	requireOneSighting(t, "control: an ordinary site's key", rig.seen(), "site-other", "elsewhere.org", database.SightingKindOther)
}
