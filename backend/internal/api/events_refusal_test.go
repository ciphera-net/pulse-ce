package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/identityanchor"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
	"github.com/ciphera/pulse-backend/internal/ratelimit"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/ciphera/pulse-backend/internal/realtimehub"
	"github.com/ciphera/pulse-backend/internal/sitesightings"
)

// * Ingest's refusal of a page no site admits (R92, 12-12-2026).
// *
// * The page's address used to be ANSWERED last, after the site's verified mark, the hard ceiling and the per-site
// * rate limit: a request that only claimed a site's domain, from any page, marked the site verified and spent its
// * rate budget before it was refused. And the refusal told a request from any page whether the domain was
// * registered: 404 when the claim named no site, 403 (or a 202, 402 or 429 from a step above the check) when it
// * named one. The settings route was built not to tell (ScriptSettingsHandler answers an unknown domain with the
// * defaults).
// *
// * Now a page no site admits is answered ONE way, before anything is spent or recorded for a site, whether the claim
// * names a site or not and whatever key the tag carries. What that does not hide is refuseIngest's to say: a client
// * that sets Origin to the domain itself is admitted when it is registered (the control below pins it).

const (
	refusalPage       = "elsewhere.example"
	refusalUnknown    = "unregistered.example"
	refusalSiteDomain = "shop.example.com"
	refusalSiteKey    = "dddddddddddddddd"
	refusalOtherKey   = "eeeeeeeeeeeeeeee"
	refusalNobodysKey = "ffffffffffffffff"
)

// * The site's verified mark, its hard ceiling, its rate limits and its drop rows are only for pages the site
// * admits. A page outside it is refused before any of them, however the request is dressed (a retired event name, a
// * browser that sends Do Not Track, an organization over its ceiling, a site over its rate limit), and the refusal
// * leaves no trace in Redis and no drop row.
// *
// * The control is the same request from the site's own page: every observation below fires for it
// * (requireIngestFenceControl), so "nothing happened" for the refused page is a measurement, not a blind spot.
// *
// * MUTATION CHECK: answer the address check where it stood before (after the rate limit) and every row goes red: the
// * site is verified, the limits are read and spent, and the four armed rows answer 402, 429 or 202; move it only
// * below auto-verify and the verified mark comes back.
func TestARefusedPageNeitherVerifiesTheSiteNorSpendsItsLimits(t *testing.T) {
	ordinary := newIngestFenceRig(t, ingestFenceSite(ingestFenceOrdinaryID, ingestFenceOrdinaryDomain, false), true)
	requireIngestFenceControl(t, "control: the site's own page", ordinary.send(ingestFenceSend{awaitVerify: true}),
		ingestFenceOrdinaryID, "org-"+ingestFenceOrdinaryID, true)

	flagOrgOverCeiling := func(_ *testing.T, r *ingestFenceRig) {
		r.pageviewLimiter.SetOverHardLimit(context.Background(), *r.site.OrganizationID, 10_500, 10_000)
	}
	exhaustSiteRateLimit := func(t *testing.T, r *ingestFenceRig) {
		key := "pulse:events:site:" + r.site.ID
		if err := r.mr.Set(key, "1000"); err != nil {
			t.Fatalf("seed the per-site counter: %v", err)
		}
		r.mr.SetTTL(key, time.Minute)
	}

	const foreign = "https://attacker.example.net"
	for _, row := range []struct {
		name string
		arm  func(*testing.T, *ingestFenceRig)
		body map[string]any
		dnt  bool
	}{
		{name: "a pageview"},
		{name: "an organization over its hard ceiling", arm: flagOrgOverCeiling},
		{name: "a site over its per-site rate limit", arm: exhaustSiteRateLimit},
		{name: "a retired event name", body: map[string]any{"name": "rage_click"}},
		{name: "a browser that sends Do Not Track", dnt: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			r := newIngestFenceRig(t, ingestFenceSite(ingestFenceOrdinaryID, ingestFenceOrdinaryDomain, false), true)
			if row.arm != nil {
				row.arm(t, r)
			}
			send := ingestFenceSend{body: row.body, origin: foreign}
			if row.dnt {
				send.header = map[string]string{"DNT": "1"}
			}
			seen := r.send(send)
			for _, c := range []struct {
				what string
				saw  bool
			}{
				{fmt.Sprintf("auto-verify marked the site verified (%d call(s))", seen.verifies), seen.verifies != 0},
				{fmt.Sprintf("an event was handed to a write path (%d)", seen.events), seen.events != 0},
				{fmt.Sprintf("the drop recorder holds %v", seen.drops), len(seen.drops) != 0},
				{fmt.Sprintf("Redis was asked %d command(s): %v", len(seen.redis), seen.redis), len(seen.redis) != 0},
				{fmt.Sprintf("the Redis server received %d command(s), from any client", seen.redisServer), seen.redisServer != 0},
			} {
				if c.saw {
					t.Errorf("%s from a page the site does not admit: %s", row.name, c.what)
				}
			}
			requireIngestRefusal(t, row.name, seen.w)
		})
	}
}

// wantIngestRefusal is the body of ingest's one refusal, written out here rather than read from the handler, so a
// change of the public answer is a change of this test too.
const wantIngestRefusal = "No site in Pulse accepts events for this domain from this page"

// requireIngestRefusal fails unless w is ingest's one refusal: 403 with exactly its one body.
func requireIngestRefusal(t *testing.T, label string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusForbidden {
		t.Fatalf("%s: answered %d %s, want the refusal (403)", label, w.Code, strings.TrimSpace(w.Body.String()))
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body) != 1 || body["error"] != wantIngestRefusal {
		t.Fatalf("%s: refused with %s, want exactly {\"error\": %q}", label, strings.TrimSpace(w.Body.String()), wantIngestRefusal)
	}
}

// refusalRig is CreateEventHandler with the collaborators a refusal must not reach (the limits and auto-verify, over
// one Redis) and the site key switched on, over sites the test registers: a claim names a site only when the test
// registered one under it.
type refusalRig struct {
	t        *testing.T
	byClaim  map[string]*database.Site
	byKey    map[string]*database.Site
	mr       *miniredis.Miniredis
	pvLimit  *ratelimit.PageviewLimiter
	stored   atomic.Int32
	router   *gin.Engine
}

func newRefusalRig(t *testing.T, sites ...*database.Site) *refusalRig {
	t.Helper()
	gin.SetMode(gin.TestMode)
	SetSessionSecret("test-master-secret-abcdefghij")
	r := &refusalRig{t: t, byClaim: map[string]*database.Site{}, byKey: map[string]*database.Site{}}
	for _, s := range sites {
		r.byClaim[s.Domain] = s
		r.byKey[s.SiteKey] = s
	}
	r.mr = miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: r.mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	tracker := realtime.NewTracker(rdb)
	t.Cleanup(func() { _ = tracker.Close() })
	r.pvLimit = ratelimit.NewPageviewLimiter(rdb)
	sink := &sightingSink{}

	db := &mockEventStore{
		getSiteByDomain: func(_ context.Context, domain string) (*database.Site, error) {
			if s := r.byClaim[domain]; s != nil {
				cp := *s
				return &cp, nil
			}
			return nil, nil
		},
		createEvent: func(context.Context, *database.Event) error { r.stored.Add(1); return nil },
	}
	r.router = gin.New()
	r.router.Use(StoreClientIPMiddleware())
	r.router.POST("/events", CreateEventHandler(db, nil, ratelimit.NewEventRateLimiter(rdb), r.pvLimit, tracker,
		ingestdrops.New(&ingestFenceDropSpy{}, time.Hour), identityanchor.New(rdb), realtimehub.New(rdb, "test"),
		WithSiteKeys(r, featurestest.New(), sitesightings.New(sink, time.Hour))))
	return r
}

func (r *refusalRig) GetSiteForIngestKey(_ context.Context, key string) (*database.Site, error) {
	if s := r.byKey[key]; s != nil {
		cp := *s
		return &cp, nil
	}
	return nil, nil
}

// refusalAnswer is everything a caller can read off an answer.
type refusalAnswer struct {
	code    int
	body    string
	headers string
}

// post sends one event from the page https://elsewhere.example/pricing (unless headers say otherwise), claiming claim.
func (r *refusalRig) post(claim string, fields map[string]any, headers map[string]string) refusalAnswer {
	r.t.Helper()
	body := map[string]any{"domain": claim, "url": "https://" + refusalPage + "/pricing", "screen": map[string]any{"width": 1600, "height": 1200}}
	for k, v := range fields {
		body[k] = v
	}
	raw, err := json.Marshal(body)
	if err != nil {
		r.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", ingestFenceUA)
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	req.Header.Set("Origin", "https://"+refusalPage)
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	w := httptest.NewRecorder()
	r.router.ServeHTTP(w, req)
	keys := make([]string, 0, len(w.Header()))
	for k, v := range w.Header() {
		keys = append(keys, k+"="+strings.Join(v, ","))
	}
	sort.Strings(keys)
	return refusalAnswer{code: w.Code, body: w.Body.String(), headers: strings.Join(keys, "; ")}
}

// * A request from a page outside the claimed domain's tree cannot learn from ingest whether the domain is registered
// * with Pulse: a page no site admits gets one answer, byte for byte (status, body, headers), whether its claim names
// * a site or no site, and whatever it sends (an event name, a privacy signal, the site's key, another site's, a key
// * no site has, no page at all), and whatever state the site is in (over its organization's hard ceiling, over its
// * rate limit). Before, the claim decided: 404 for no site, and for a site 403, or the 202, 402 or 429 of a step that
// * answered above the check.
// *
// * What site_key.go keeps is kept: no answer shows whether a key exists. Both claims are asked with every key.
// *
// * MUTATION CHECK: answer an unknown claim 404 again and every row goes red; answer the address check where it stood
// * (after the limits) and the retired, Do Not Track, ceiling and rate-limit rows go red; let a key that names a site
// * change the refusal (answer 404 for "no site by its claim, a site by its key") and the key rows go red.
func TestARefusalDoesNotTellWhetherTheDomainIsRegistered(t *testing.T) {
	orgID := "org-refusal"
	site := func() *database.Site {
		return &database.Site{
			ID: "site-refusal", Domain: refusalSiteDomain, SiteKey: refusalSiteKey, UserID: "u1", OrganizationID: &orgID,
			CollectPagePaths: true, CollectReferrers: true, CollectGeoData: "none", Timezone: "UTC",
		}
	}
	other := &database.Site{ID: "site-other-refusal", Domain: "other.example.org", SiteKey: refusalOtherKey, UserID: "u1",
		CollectPagePaths: true, CollectGeoData: "none", Timezone: "UTC"}

	arms := map[string]func(*refusalRig){
		"over the ceiling": func(r *refusalRig) {
			r.pvLimit.SetOverHardLimit(context.Background(), orgID, 10_500, 10_000)
		},
		"over the rate limit": func(r *refusalRig) {
			_ = r.mr.Set("pulse:events:site:site-refusal", "1000")
			r.mr.SetTTL("pulse:events:site:site-refusal", time.Minute)
		},
	}
	var first *refusalAnswer
	for _, row := range []struct {
		name    string
		fields  map[string]any
		headers map[string]string
		arm     string
	}{
		{name: "a pageview"},
		{name: "a custom event", fields: map[string]any{"name": "signup"}},
		{name: "a retired event name", fields: map[string]any{"name": "rage_click"}},
		{name: "a browser that sends Do Not Track", headers: map[string]string{"DNT": "1"}},
		{name: "the registered site's key", fields: map[string]any{"site": refusalSiteKey}},
		{name: "another site's key", fields: map[string]any{"site": refusalOtherKey}},
		{name: "a key no site has", fields: map[string]any{"site": refusalNobodysKey}},
		{name: "something that is not a key", fields: map[string]any{"site": 42}},
		{name: "no Origin and no Referer", headers: map[string]string{"Origin": ""}},
		{name: "an opaque origin", headers: map[string]string{"Origin": "null"}},
		{name: "the organization over its hard ceiling", arm: "over the ceiling"},
		{name: "the site over its rate limit", arm: "over the rate limit"},
	} {
		answers := map[string]refusalAnswer{}
		for _, claim := range []string{refusalSiteDomain, refusalUnknown} {
			r := newRefusalRig(t, site(), other)
			if row.arm != "" {
				arms[row.arm](r)
			}
			a := r.post(claim, row.fields, row.headers)
			answers[claim] = a
			if n := r.stored.Load(); n != 0 {
				t.Errorf("%s, claim %s: %d event(s) stored for a page no site admits", row.name, claim, n)
			}
		}
		reg, unk := answers[refusalSiteDomain], answers[refusalUnknown]
		if reg != unk {
			t.Errorf("%s: the answer tells whether the domain is registered:\n  registered:   %d %s [%s]\n  unregistered: %d %s [%s]",
				row.name, reg.code, strings.TrimSpace(reg.body), reg.headers, unk.code, strings.TrimSpace(unk.body), unk.headers)
			continue
		}
		if first == nil {
			first = &reg
			continue
		}
		if reg != *first {
			t.Errorf("%s: refused with %d %s [%s], where a plain pageview is refused with %d %s [%s]; a refusal has one answer",
				row.name, reg.code, strings.TrimSpace(reg.body), reg.headers, first.code, strings.TrimSpace(first.body), first.headers)
		}
	}
	if first != nil {
		w := httptest.NewRecorder()
		w.WriteHeader(first.code)
		_, _ = w.WriteString(first.body)
		requireIngestRefusal(t, "the one answer", w)
	}

	// * The control, which is also the limit refuseIngest names: the registered site's own page is counted, and an
	// * unregistered claim from its own page is refused with that same answer (it names no site, so no page is its own).
	// * A client that sets Origin to the domain itself therefore still tells the two apart.
	r := newRefusalRig(t, site(), other)
	own := r.post(refusalSiteDomain, nil, map[string]string{"Origin": "https://" + refusalSiteDomain})
	if own.code != http.StatusAccepted || r.stored.Load() != 1 {
		t.Fatalf("control: the site's own page answered %d (%d stored), want 202 and one event; the refusals above prove nothing", own.code, r.stored.Load())
	}
	r = newRefusalRig(t, site(), other)
	if a := r.post(refusalUnknown, nil, map[string]string{"Origin": "https://" + refusalUnknown}); first != nil && a != *first {
		t.Errorf("an unregistered claim from its own page answered %d %s, want the one refusal", a.code, strings.TrimSpace(a.body))
	}
}
