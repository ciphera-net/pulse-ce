package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventbuffer"
	"github.com/ciphera/pulse-backend/internal/identityanchor"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/ratelimit"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/ciphera/pulse-backend/internal/realtimehub"
)

// * What these pin: the demo site's fence in CreateEventHandler, the branch straight after the site lookup,
// * which answers an event addressed to the demo site as accepted and stores nothing.
// *
// * The demo site is synthetic. Its generator writes every row straight into the stores, and its .example
// * domain resolves nowhere, so every event that reaches ingest for it is a forgery. The Origin/Referer match
// * is no defence against one: any script sets those headers (and until 16-11-2026 localhost passed for every
// * site). an internal note section 5b, E8.
// *
// * 🔑 THE ASSERTIONS ARE ON WHAT EACH COLLABORATOR SAW, never on the status code. The ingest endpoint answers
// * 202 on every path by design (events_retired_event_test.go), so a 202 passes against a handler with no
// * fence at all. Every collaborator below is the real one, wired as production wires it, and each is observed
// * by an effect it alone produces. Every "saw nothing" is paired with a CONTROL: the same request sent for an
// * ordinary site, in which the same observation fires. A harness that cannot see a thing proves nothing about
// * its absence.

const (
	ingestFenceOrdinaryID     = "site-fence-ordinary"
	ingestFenceOrdinaryDomain = "shop.example.com"
	ingestFenceDemoID         = "site-fence-demo"
	ingestFenceDemoDomain     = "haldencycles.example"

	// * An IANA zone no other test in this package uses. siteIdentityLocation memoises a zone on first use,
	// * so its presence in locationCache is how a test sees that an identity was derived for the request.
	ingestFenceTimezone = "Pacific/Marquesas"

	// * A well-formed anchor id: inheritIdentity reads the cache and the store only for a valid UUID.
	ingestFenceAnchorID = "6f1c1c36-5d3f-4b7f-8d4e-0c8d3f1a9b21"

	// * How long a request's goroutines (auto-verify) get to act before a "nothing happened" is read. A
	// * negative claim about a goroutine can only be bounded, never proven; the positive controls are what
	// * the claims rest on, and they wait for their goroutine rather than for this.
	ingestFenceSettle = 100 * time.Millisecond
)

// ingestFenceUA is the default request's browser, which the bot filter's request rules let through, and
// ingestFenceCrawlerUA a declared crawler they turn away (known_bot).
const (
	ingestFenceUA        = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
	ingestFenceCrawlerUA = "Googlebot/2.1 (+http://www.google.com/bot.html)"
)

// ingestFenceSite is one site for the rig: the same collection settings for both kinds, so the demo flag is the only
// difference between the ordinary control and the site under test. It is unverified, so auto-verify would fire,
// and bot-filtering is on, so the bot filter would judge it.
func ingestFenceSite(id, domain string, demo bool) *database.Site {
	org := "org-" + id
	return &database.Site{
		ID: id, Domain: domain, UserID: "u1", OrganizationID: &org,
		CollectPagePaths: true, CollectReferrers: true, CollectDeviceInfo: true,
		CollectGeoData: "none", CollectScreenResolution: true, FilterBots: true,
		IsVerified: false, Timezone: ingestFenceTimezone, IsDemo: demo,
	}
}

// ingestFenceRedisLog records every command the application issues on a go-redis client while armed. The anchor
// cache, the realtime tracker and hub, both rate limiters, the hard-ceiling flag and auto-verify all share one
// Redis, so what it was asked is the widest net over "this request left no trace".
type ingestFenceRedisLog struct {
	mu    sync.Mutex
	armed bool
	lines []string
}

func (l *ingestFenceRedisLog) arm() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.armed, l.lines = true, nil
}

// take disarms the log and returns what it saw.
func (l *ingestFenceRedisLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.armed = false
	return l.lines
}

func (l *ingestFenceRedisLog) record(cmds ...redis.Cmder) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.armed {
		return
	}
	for _, cmd := range cmds {
		// * go-redis announces itself on every new connection (HELLO, CLIENT SETINFO, CLIENT
		// * MAINT_NOTIFICATIONS). That is connection plumbing, sent only after a first real command, and it
		// * would bury the commands the handler actually asked for in a failure message.
		if name := cmd.Name(); name == "hello" || name == "client" {
			continue
		}
		args := cmd.Args()
		parts := make([]string, len(args))
		for i, a := range args {
			parts[i] = fmt.Sprint(a)
		}
		line := strings.Join(parts, " ")
		if len(line) > 160 {
			line = line[:160]
		}
		l.lines = append(l.lines, line)
	}
}

func (l *ingestFenceRedisLog) DialHook(next redis.DialHook) redis.DialHook { return next }

func (l *ingestFenceRedisLog) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		l.record(cmd)
		return next(ctx, cmd)
	}
}

func (l *ingestFenceRedisLog) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		l.record(cmds...)
		return next(ctx, cmds)
	}
}

// ingestFenceAcceptedSpy is the event buffer's accepted-event sink: it counts what Enqueue took.
type ingestFenceAcceptedSpy struct{ n atomic.Int32 }

func (a *ingestFenceAcceptedSpy) Accepted(*database.Event) { a.n.Add(1) }

// ingestFenceDropSpy stands in for the table the drop recorder flushes to. Nothing reaches it unless Record ran.
type ingestFenceDropSpy struct {
	mu      sync.Mutex
	buckets []database.IngestDropBucket
}

func (s *ingestFenceDropSpy) FlushIngestDrops(_ context.Context, b []database.IngestDropBucket) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buckets = append(s.buckets, b...)
	return len(b), nil
}

// take returns the flushed buckets as "<site id>/<reason>", sorted, and forgets them.
func (s *ingestFenceDropSpy) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, b := range s.buckets {
		out = append(out, b.SiteID+"/"+b.Reason)
	}
	s.buckets = nil
	sort.Strings(out)
	return out
}

// ingestFenceRig is CreateEventHandler wired with every collaborator the fence must keep out of the demo site's
// way, as production wires it (cmd/server/main.go): the store, the event buffer, both rate limiters, the
// realtime tracker and hub, the bot filter, the drop recorder and the identity anchor cache.
type ingestFenceRig struct {
	t        *testing.T
	site     *database.Site
	buffered bool
	router   *gin.Engine

	// * The store, as seen by a mock.
	created       atomic.Int32 // CreateEvent calls: the synchronous write path
	anchorLookups atomic.Int32 // GetIdentityAnchor calls
	verifies      atomic.Int32 // VerifySite calls (auto-verify runs in a goroutine)
	botChecks     atomic.Int32 // requests that reached the bot filter's request rules (withBeforeBotCheck)

	// * One Redis behind the anchor cache, the tracker, the hub and both limiters.
	mr              *miniredis.Miniredis
	rdb             *redis.Client
	cmds            *ingestFenceRedisLog
	tracker         *realtime.Tracker
	pageviewLimiter *ratelimit.PageviewLimiter
	rateLimiter     *ratelimit.EventRateLimiter

	// * The rest.
	buf      *eventbuffer.EventBuffer // nil on the synchronous write path
	accepted *ingestFenceAcceptedSpy
	recorder *ingestdrops.Recorder
	drops    *ingestFenceDropSpy
}

// newIngestFenceRig wires the rig with the bot filter's request rules and a hook on the way into them
// (withBeforeBotCheck), which is what makes "the bot filter judged it" observable for the control.
func newIngestFenceRig(t *testing.T, site *database.Site, buffered bool) *ingestFenceRig {
	t.Helper()
	gin.SetMode(gin.TestMode)
	SetSessionSecret("test-master-secret-abcdefghij")
	lists, err := botfilter.LoadLists("")
	if err != nil {
		t.Fatalf("bot filter lists: %v", err)
	}

	r := &ingestFenceRig{t: t, site: site, buffered: buffered, cmds: &ingestFenceRedisLog{}}

	r.mr = miniredis.RunT(t)
	r.rdb = redis.NewClient(&redis.Options{Addr: r.mr.Addr()})
	r.rdb.AddHook(r.cmds)
	t.Cleanup(func() { _ = r.rdb.Close() })

	r.tracker = realtime.NewTracker(r.rdb)
	t.Cleanup(func() { _ = r.tracker.Close() })
	r.pageviewLimiter = ratelimit.NewPageviewLimiter(r.rdb)
	r.rateLimiter = ratelimit.NewEventRateLimiter(r.rdb)

	if buffered {
		// * Never Start()ed: Enqueue succeeds and nothing drains, so what was enqueued stays readable.
		r.buf = eventbuffer.New(nil, nil)
		r.accepted = &ingestFenceAcceptedSpy{}
		r.buf.SetAccepted(r.accepted)
	}

	r.drops = &ingestFenceDropSpy{}
	r.recorder = ingestdrops.New(r.drops, time.Hour)

	db := &mockEventStore{
		getSiteByDomain: func(context.Context, string) (*database.Site, error) { return site, nil },
		createEvent:     func(context.Context, *database.Event) error { r.created.Add(1); return nil },
		verifySite:      func(context.Context, string) error { r.verifies.Add(1); return nil },
		getIdentityAnchor: func(context.Context, string) (*database.IdentityAnchor, error) {
			r.anchorLookups.Add(1)
			return nil, nil
		},
	}
	r.router = gin.New()
	r.router.Use(StoreClientIPMiddleware())
	r.router.POST("/events", CreateEventHandler(db, r.buf, r.rateLimiter, r.pageviewLimiter, r.tracker,
		r.recorder, identityanchor.New(r.rdb), realtimehub.New(r.rdb, "test"),
		WithBotFilter(lists), withBeforeBotCheck(func() { r.botChecks.Add(1) })))
	return r
}

// ingestFenceSend is one request. body is merged over the default one, origin defaults to the site's own.
type ingestFenceSend struct {
	body   map[string]any
	origin string
	// * awaitVerify waits for the auto-verify goroutine: the control's positive claim about it.
	awaitVerify bool
	// * ua replaces the default user agent (a desktop browser the bot filter lets through).
	ua string
	// * quick skips the settle wait, for a caller that asserts only on the response and on what the handler did
	// * synchronously.
	quick bool
	// * header adds request headers (DNT, say) over the default ones.
	header map[string]string
}

// ingestFenceSeen is what every collaborator saw while one request was handled.
type ingestFenceSeen struct {
	w *httptest.ResponseRecorder

	events          int      // events handed to a write path: queued in the buffer, or CreateEvent calls
	accepted        int      // events the buffer counted as accepted
	liveVisitors    int      // the realtime tracker's current visitors for the site
	botChecks       int      // requests that reached the bot filter's request rules
	anchorLookups   int      // identity-anchor reads against the store
	verifies        int      // VerifySite calls
	identityDerived bool     // the site's time zone was resolved to derive an identity
	anchorCached    bool     // the anchor cache holds an entry under the id the response returned
	drops           []string // ingest drop rows flushed: "<site id>/<reason>"
	droppedMetric   float64  // growth of pulse_ingest_dropped_total, over every reason
	demoMetric      float64  // growth of pulse_ingest_demo_site_events_total
	redis           []string // every Redis command the handler issued through the rig's client
	// * redisServer is how many commands the miniredis server itself received. The hook above
	// * sees only the rig's client; identityanchor and identitykey talk to Redis through
	// * WithTimeout clones of it, which go-redis (v9.18) builds without its hooks, so their
	// * commands (the refresh rule's record, say) reach only this count.
	redisServer int
	// * reloadRecorded: the Redis server holds a refresh-rule record (pulse:reload:*) after the
	// * request, written through the rule's hook-less client.
	reloadRecorded bool
}

// send drives one request through the handler and reads what each collaborator saw.
func (r *ingestFenceRig) send(o ingestFenceSend) ingestFenceSeen {
	r.t.Helper()
	body := map[string]any{
		"domain":    r.site.Domain,
		"url":       "https://" + r.site.Domain + "/login",
		"referrer":  "https://bing.com/",
		"screen":    map[string]any{"width": 1600, "height": 1200},
		"timezone":  "UTC",
		"language":  "en-US",
		"anchor_id": ingestFenceAnchorID,
	}
	for k, v := range o.body {
		body[k] = v
	}
	raw, err := json.Marshal(body)
	if err != nil {
		r.t.Fatalf("marshal request: %v", err)
	}
	origin := o.origin
	if origin == "" {
		origin = "https://" + r.site.Domain
	}
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	ua := o.ua
	if ua == "" {
		ua = ingestFenceUA
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	for k, v := range o.header {
		req.Header.Set(k, v)
	}

	// * Forget a zone an earlier test resolved, so its presence afterwards is this request's doing.
	locationCache.Delete(ingestFenceTimezone)
	droppedBefore := ingestFenceDroppedAll(r.t)
	demoBefore := testutil.ToFloat64(metrics.IngestDemoSiteEvents)

	r.cmds.arm()
	serverBefore := r.mr.CommandCount()
	w := httptest.NewRecorder()
	r.router.ServeHTTP(w, req)
	switch {
	case o.awaitVerify:
		if !ingestFenceWaitUntil(2*time.Second, func() bool { return r.verifies.Load() >= 1 }) {
			r.t.Error("auto-verify never called VerifySite for the control")
		}
	case !o.quick:
		time.Sleep(ingestFenceSettle)
	}
	seen := ingestFenceSeen{w: w, redis: r.cmds.take(), redisServer: r.mr.CommandCount() - serverBefore}
	for _, k := range r.mr.Keys() {
		if strings.HasPrefix(k, "pulse:reload:") {
			seen.reloadRecorded = true
		}
	}

	seen.events = int(r.created.Swap(0))
	if r.buf != nil {
		for {
			if _, ok := r.buf.TryDequeueForTest(); !ok {
				break
			}
			seen.events++
		}
		seen.accepted = int(r.accepted.n.Swap(0))
	}
	n, err := r.tracker.GetActiveVisitorsCount(r.site.ID)
	if err != nil {
		r.t.Fatalf("GetActiveVisitorsCount: %v", err)
	}
	seen.liveVisitors = n
	seen.botChecks = int(r.botChecks.Swap(0))
	seen.anchorLookups = int(r.anchorLookups.Swap(0))
	seen.verifies = int(r.verifies.Swap(0))
	_, seen.identityDerived = locationCache.Load(ingestFenceTimezone)
	if id := ingestFenceResponseID(r.t, w); id != "" {
		seen.anchorCached = r.mr.Exists("pulse:anchor:" + id)
	}
	r.recorder.Flush(context.Background())
	seen.drops = r.drops.take()
	seen.droppedMetric = ingestFenceDroppedAll(r.t) - droppedBefore
	seen.demoMetric = testutil.ToFloat64(metrics.IngestDemoSiteEvents) - demoBefore
	return seen
}

// ingestFenceWaitUntil polls cond until it holds or the timeout passes. Only for a POSITIVE claim about a goroutine.
func ingestFenceWaitUntil(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

// ingestFenceDroppedAll sums pulse_ingest_dropped_total over EVERY reason, read off the gatherer so that a reason
// nobody has listed is counted too (ingestDropCount reads one named reason).
func ingestFenceDroppedAll(t *testing.T) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var total float64
	for _, mf := range mfs {
		if mf.GetName() != "pulse_ingest_dropped_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			total += m.GetCounter().GetValue()
		}
	}
	return total
}

// ingestFenceResponseID is the id an ingest response carries, or "" when the response has none (a 402, a 403).
func ingestFenceResponseID(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v (%s)", err, w.Body.String())
	}
	return resp.ID
}

// ingestFenceSawCommand reports whether any recorded Redis command line contains substr.
func ingestFenceSawCommand(lines []string, substr string) bool {
	for _, l := range lines {
		if strings.Contains(l, substr) {
			return true
		}
	}
	return false
}

// requireIngestFenceHeld fails for every collaborator that saw a request addressed to the demo site, and for any
// answer that differs from an accepted event's. The one thing that must have happened is the counter.
func requireIngestFenceHeld(t *testing.T, label string, s ingestFenceSeen) {
	t.Helper()
	assertUniformIngestResponse(t, s.w, label)
	for _, c := range []struct {
		collaborator string
		saw          bool
	}{
		{fmt.Sprintf("the write path was handed %d event(s)", s.events), s.events != 0},
		{fmt.Sprintf("the event buffer accepted %d event(s)", s.accepted), s.accepted != 0},
		{fmt.Sprintf("the realtime tracker holds %d live visitor(s)", s.liveVisitors), s.liveVisitors != 0},
		{fmt.Sprintf("the bot filter judged it (%d time(s))", s.botChecks), s.botChecks != 0},
		{fmt.Sprintf("the store was asked for the identity anchor %d time(s)", s.anchorLookups), s.anchorLookups != 0},
		{fmt.Sprintf("auto-verify marked the site verified (%d call(s))", s.verifies), s.verifies != 0},
		{"an identity was derived (the site's time zone was resolved)", s.identityDerived},
		{"the identity anchor cache holds the returned id", s.anchorCached},
		{fmt.Sprintf("the drop recorder holds %v", s.drops), len(s.drops) != 0},
		{fmt.Sprintf("pulse_ingest_dropped_total grew by %v", s.droppedMetric), s.droppedMetric != 0},
		{fmt.Sprintf("Redis was asked %d command(s): %v", len(s.redis), s.redis), len(s.redis) != 0},
		{fmt.Sprintf("the Redis server received %d command(s), from any client", s.redisServer), s.redisServer != 0},
		{"the refresh rule recorded the load", s.reloadRecorded},
	} {
		if c.saw {
			t.Errorf("%s: for the demo site, %s — the fence is open or sits below the step that did it", label, c.collaborator)
		}
	}
	if s.demoMetric != 1 {
		t.Errorf("%s: pulse_ingest_demo_site_events_total rose by %v, want exactly 1", label, s.demoMetric)
	}
}

// requireIngestFenceControl is the positive control for requireIngestFenceHeld: every observation it relies on fires for an
// ordinary site's request, so "the demo site's request produced none" is a measurement and not a blind spot.
func requireIngestFenceControl(t *testing.T, label string, s ingestFenceSeen, siteID, orgID string, buffered bool) {
	t.Helper()
	assertUniformIngestResponse(t, s.w, label)
	checks := []struct {
		collaborator string
		saw          bool
	}{
		{"the write path (one event)", s.events == 1},
		{"the realtime tracker (one live visitor)", s.liveVisitors == 1},
		{"the bot filter's request rules (one judgement)", s.botChecks == 1},
		{"the store's identity-anchor read", s.anchorLookups == 1},
		{"auto-verify", s.verifies == 1},
		{"identity derivation (the time zone resolved)", s.identityDerived},
		{"the identity anchor cache (an entry under the returned id)", s.anchorCached},
		{"the hard-ceiling flag read", ingestFenceSawCommand(s.redis, "get pulse:org_over_hard_limit:"+orgID)},
		{"the per-site rate limiter", ingestFenceSawCommand(s.redis, "pulse:events:site:"+siteID)},
		{"the per-session rate limiter", ingestFenceSawCommand(s.redis, "pulse:events:session:")},
		{"the realtime tracker's Redis write", ingestFenceSawCommand(s.redis, "zadd pulse:realtime:sessions:"+siteID)},
		{"the realtime hub's publish", ingestFenceSawCommand(s.redis, "publish pulse:rt:test:"+siteID)},
		{"auto-verify's Redis dedup", ingestFenceSawCommand(s.redis, "pulse:verify:"+siteID)},
		// * Only the server sees this one: the rule's client is a hook-less clone, so the
		// * server-side count is what would catch it for the demo site.
		{"the refresh rule's record, on the Redis server", s.reloadRecorded},
	}
	if buffered {
		checks = append(checks, struct {
			collaborator string
			saw          bool
		}{"the event buffer (one accepted event)", s.accepted == 1})
	}
	for _, c := range checks {
		if !c.saw {
			t.Errorf("%s: an ordinary site's request never reached %s, so the harness cannot see it and its absence for "+
				"the demo site would prove nothing (redis saw %v)", label, c.collaborator, s.redis)
		}
	}
	if s.demoMetric != 0 {
		t.Errorf("%s: pulse_ingest_demo_site_events_total rose by %v for an ordinary site, want 0", label, s.demoMetric)
	}
}

// * The headline: a request addressed to the demo site is answered as an accepted event and every collaborator
// * sees nothing, over BOTH write paths (the buffered one is what production runs).
// *
// * The request is the one that would reach the most of the handler for an ordinary site: a desktop browser
// * on a 1600x1200 viewport arriving from a bare search-engine apex (the bot filter judges it), naming an anchor
// * (a cache read and a store read), on an unverified site (auto-verify), under a hard-ceiling flag that is not
// * set and a rate limit that is not reached (both Redis reads still happen), from a matching Origin.
// *
// * MUTATION CHECK: delete the fence and every collaborator below sees the request.
func TestCreateEventHandler_DemoSite_AnswersAsAcceptedAndRecordsNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		buffered bool
	}{
		{"buffered write path (production)", true},
		{"synchronous write path", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ordinary := newIngestFenceRig(t, ingestFenceSite(ingestFenceOrdinaryID, ingestFenceOrdinaryDomain, false), tc.buffered)
			requireIngestFenceControl(t, "control: an ordinary site",
				ordinary.send(ingestFenceSend{awaitVerify: true}),
				ingestFenceOrdinaryID, "org-"+ingestFenceOrdinaryID, tc.buffered)

			demo := newIngestFenceRig(t, ingestFenceSite(ingestFenceDemoID, ingestFenceDemoDomain, true), tc.buffered)
			requireIngestFenceHeld(t, "the demo site", demo.send(ingestFenceSend{}))
		})
	}
}

// * The bot filter's verdict is part of what the fence must hold above: an ordinary site's request from a declared
// * crawler is filtered at arrival (a bot_known_bot drop, nothing stored), and for the demo site the same request must
// * reach nothing at all, the bot filter included.
// *
// * MUTATION CHECK: delete the fence, or move it below the bot filter's branch, and the demo site's request is
// * judged and dropped.
func TestCreateEventHandler_DemoSite_IsNeverFiltered(t *testing.T) {
	ordinary := newIngestFenceRig(t, ingestFenceSite(ingestFenceOrdinaryID, ingestFenceOrdinaryDomain, false), true)
	seen := ordinary.send(ingestFenceSend{ua: ingestFenceCrawlerUA})
	assertUniformIngestResponse(t, seen.w, "control: an ordinary site")
	if want := []string{ingestFenceOrdinaryID + "/bot_known_bot"}; len(seen.drops) != 1 || seen.drops[0] != want[0] {
		t.Errorf("control: an ordinary site's crawler request left drops %v, want %v — the harness cannot see a "+
			"filtered request, so its absence for the demo site would prove nothing", seen.drops, want)
	}
	if seen.events != 0 {
		t.Errorf("control: an ordinary site's filtered request also stored %d event(s), want 0", seen.events)
	}

	demo := newIngestFenceRig(t, ingestFenceSite(ingestFenceDemoID, ingestFenceDemoDomain, true), true)
	requireIngestFenceHeld(t, "the demo site, a declared crawler", demo.send(ingestFenceSend{ua: ingestFenceCrawlerUA}))
}

// * The fence is above every gate that would have answered the demo site something else, and above the retired
// * branch that would have recorded a row for it. Each row sends ONE request to an ordinary site and to the
// * demo site: the ordinary site proves the gate fires (and what it does), the demo site is answered as an
// * accepted event with nothing recorded. Placement is the whole point: a fence below a gate turns into that
// * gate's answer (402, 429, 403), and a fence below the retired-event drop queues a per-site drop row.
// *
// * The last row was the attack itself until 16-11-2026, when localhost passed the Origin check for EVERY site.
// * Production now refuses a localhost page like any address outside the site (WithLoopbackOrigins; only a
// * development server admits one), so the ordinary site answers 403, and the row pins that the demo site is
// * still answered above that refusal. A forged Origin naming a site's own domain still passes the check; the
// * fence is the only defence against that.
// *
// * MUTATION CHECK: move the fence below the retired-event branch, the hard-ceiling check, the per-site rate
// * limit or the Origin check and the matching row goes red.
func TestCreateEventHandler_DemoSite_IsAnsweredAboveEveryGate(t *testing.T) {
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

	for _, row := range []struct {
		name string
		arm  func(*testing.T, *ingestFenceRig)
		send ingestFenceSend
		// * What the same request does to an ordinary site.
		wantOrdinaryCode   int
		wantOrdinaryDrops  []string
		wantOrdinaryEvents int
	}{
		{
			name: "an org over its hard ceiling",
			arm:  flagOrgOverCeiling, send: ingestFenceSend{},
			wantOrdinaryCode: http.StatusPaymentRequired, wantOrdinaryDrops: []string{ingestFenceOrdinaryID + "/over_hard_ceiling"},
		},
		{
			name: "a site over its per-site rate limit",
			arm:  exhaustSiteRateLimit, send: ingestFenceSend{},
			wantOrdinaryCode: http.StatusTooManyRequests, wantOrdinaryDrops: []string{ingestFenceOrdinaryID + "/site_rate_limit"},
		},
		{
			name:             "an Origin that does not match the domain",
			send:             ingestFenceSend{origin: "https://attacker.example.net"},
			wantOrdinaryCode: http.StatusForbidden,
		},
		{
			name:             "a retired event name, which an ordinary site drops with a recorded row",
			send:             ingestFenceSend{body: map[string]any{"name": "rage_click"}},
			wantOrdinaryCode: http.StatusAccepted, wantOrdinaryDrops: []string{ingestFenceOrdinaryID + "/retired_event"},
		},
		{
			name:             "a localhost Origin, which production refuses for every site since 16-11-2026",
			send:             ingestFenceSend{origin: "http://localhost:5173"},
			wantOrdinaryCode: http.StatusForbidden,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			ordinary := newIngestFenceRig(t, ingestFenceSite(ingestFenceOrdinaryID, ingestFenceOrdinaryDomain, false), true)
			if row.arm != nil {
				row.arm(t, ordinary)
			}
			got := ordinary.send(row.send)
			if got.w.Code != row.wantOrdinaryCode {
				t.Fatalf("control: an ordinary site answered %d, want %d (%s) — the gate under test does not fire here, "+
					"so the demo site passing it proves nothing", got.w.Code, row.wantOrdinaryCode, got.w.Body.String())
			}
			if strings.Join(got.drops, ",") != strings.Join(row.wantOrdinaryDrops, ",") {
				t.Errorf("control: an ordinary site recorded drops %v, want %v", got.drops, row.wantOrdinaryDrops)
			}
			if got.events != row.wantOrdinaryEvents {
				t.Errorf("control: an ordinary site stored %d event(s), want %d", got.events, row.wantOrdinaryEvents)
			}

			demo := newIngestFenceRig(t, ingestFenceSite(ingestFenceDemoID, ingestFenceDemoDomain, true), true)
			if row.arm != nil {
				row.arm(t, demo)
			}
			requireIngestFenceHeld(t, "the demo site", demo.send(row.send))
		})
	}
}

// * The answer is the answer of a stored event, byte for byte: 202 with exactly {id, status:queued}, and the
// * id is resolved the way the main flow resolves it. A client's idempotency key is echoed when it is a
// * plausible UUID, and an id is minted otherwise, so the response cannot be told from a stored event's.
// *
// * MUTATION CHECK: change the fence's status, drop the id, or mint a different id and a case goes red.
func TestCreateEventHandler_DemoSite_AnswersLikeAStoredEvent(t *testing.T) {
	const key = "3f2504e0-4f89-11d3-9a0c-0305e82c3301"
	for _, tc := range []struct {
		name string
		key  string
		echo bool
	}{
		{"a valid idempotency key is echoed", key, true},
		{"no key mints an id", "", false},
		{"a key that is not a UUID is not echoed", "not-a-uuid", false},
		{"a key over 64 characters is not echoed", strings.Repeat("a", 65), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{}
			if tc.key != "" {
				body["idempotency_key"] = tc.key
			}
			ordinary := newIngestFenceRig(t, ingestFenceSite(ingestFenceOrdinaryID, ingestFenceOrdinaryDomain, false), true).send(ingestFenceSend{body: body, quick: true})
			demo := newIngestFenceRig(t, ingestFenceSite(ingestFenceDemoID, ingestFenceDemoDomain, true), true).send(ingestFenceSend{body: body, quick: true})
			assertUniformIngestResponse(t, ordinary.w, "ordinary site")
			assertUniformIngestResponse(t, demo.w, "demo site")

			oID, dID := ingestFenceResponseID(t, ordinary.w), ingestFenceResponseID(t, demo.w)
			if tc.echo {
				if dID != key {
					t.Errorf("demo site answered id %q, want the client's key %q", dID, key)
				}
				if demo.w.Body.String() != ordinary.w.Body.String() {
					t.Errorf("the demo site's answer differs from a stored event's:\n  demo:     %s\n  ordinary: %s",
						demo.w.Body.String(), ordinary.w.Body.String())
				}
				return
			}
			for label, id := range map[string]string{"ordinary site": oID, "demo site": dID} {
				u, err := uuid.Parse(id)
				if err != nil || u.Version() != 7 {
					t.Errorf("%s answered id %q, want a freshly minted UUIDv7 (database.NewEventID)", label, id)
				}
				if tc.key != "" && id == tc.key {
					t.Errorf("%s echoed the implausible key %q", label, tc.key)
				}
			}
			if oID == dID {
				t.Errorf("both sites answered the same minted id %q", oID)
			}
		})
	}
}

// * Every shape of event is swallowed, and each is counted on the demo counter exactly once and never as an
// * ingest drop: a pageview, a custom event with properties and revenue, a pageview of a 404 page (which an
// * ordinary site stores TWICE), a retired name and a pageview carrying UTM parameters.
// *
// * 🔴 The counter is its own metric and not a pulse_ingest_dropped_total reason on purpose: ingestdrops.Record
// * queues a per-site row for Postgres (a write, which the fence forbids), so that counter must not move for
// * the demo site.
// *
// * MUTATION CHECK: delete the counter increment, or route the branch through dropRecorder.Record, and this
// * goes red.
func TestCreateEventHandler_DemoSite_CountsEveryEventOnItsOwnCounter(t *testing.T) {
	r := newIngestFenceRig(t, ingestFenceSite(ingestFenceDemoID, ingestFenceDemoDomain, true), true)
	shapes := []struct {
		name string
		body map[string]any
	}{
		{"a pageview", nil},
		{"a custom event with properties and revenue", map[string]any{"name": "purchase", "revenue": 49.5, "props": map[string]any{"plan": "pro"}}},
		{"a pageview of a 404 page", map[string]any{"title": "404 Not Found"}},
		{"a retired event name", map[string]any{"name": "rage_click"}},
		{"a pageview carrying UTM parameters", map[string]any{"url": "https://" + ingestFenceDemoDomain + "/?utm_source=newsletter&utm_medium=email"}},
	}
	before := testutil.ToFloat64(metrics.IngestDemoSiteEvents)
	for _, sh := range shapes {
		requireIngestFenceHeld(t, sh.name, r.send(ingestFenceSend{body: sh.body}))
	}
	if got := testutil.ToFloat64(metrics.IngestDemoSiteEvents) - before; got != float64(len(shapes)) {
		t.Errorf("pulse_ingest_demo_site_events_total rose by %v over %d events, want exactly %d", got, len(shapes), len(shapes))
	}

	// * And the control: the same 404 page on an ordinary site is stored twice and moves no demo counter, so
	// * the five counts above are the fence's doing and the two stored events show what no fence would produce.
	ordinary := newIngestFenceRig(t, ingestFenceSite(ingestFenceOrdinaryID, ingestFenceOrdinaryDomain, false), true)
	seen := ordinary.send(ingestFenceSend{body: map[string]any{"title": "404 Not Found"}, awaitVerify: true})
	if seen.events != 2 {
		t.Errorf("control: a 404 page on an ordinary site stored %d event(s), want 2 (the pageview and its 404 event)", seen.events)
	}
	if seen.demoMetric != 0 {
		t.Errorf("control: an ordinary site moved the demo counter by %v", seen.demoMetric)
	}
}

// * The fence reads site.IsDemo off the row the lookup returns, and the lookup is cached in process
// * (WithSiteDomainCache, cmd/server/main.go). The cache hands out copies of the struct, so the flag must
// * survive every way a copy is made: a fresh read, a hit, a refresh and the stale-if-error copy served
// * through a database stall. A cache that remembered a narrower shape would open the fence for the whole
// * stall, with every handler test green, because they hand the handler a Site directly.
// *
// * MUTATION CHECK: build the cache entry without IsDemo and the first hit goes red.
func TestSiteDomainCacheCarriesIsDemoOnEveryPath(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	store := &countingSiteStore{site: &database.Site{ID: "demo-site", Domain: ingestFenceDemoDomain, IsDemo: true}}
	c := newTestSiteCache(store, &now)
	lookup := func(label string) {
		t.Helper()
		got, err := c.GetSiteForIngestDomain(context.Background(), ingestFenceDemoDomain)
		if err != nil || got == nil {
			t.Fatalf("%s: got %v, %v", label, got, err)
		}
		if !got.IsDemo {
			t.Errorf("%s: IsDemo = false, want true — the ingest fence would not engage", label)
		}
	}

	lookup("a fresh read")
	now = now.Add(5 * time.Second)
	lookup("a hit inside the TTL")
	if store.calls != 1 {
		t.Fatalf("setup: %d database calls, want 1 — the hit must be served from memory for this to test the cache's copy", store.calls)
	}
	now = now.Add(time.Minute)
	lookup("a refresh after the TTL")
	store.err = fmt.Errorf("get site by domain: context deadline exceeded")
	now = now.Add(time.Minute)
	lookup("the last good copy served through a database stall")
}
