package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventbuffer"
	"github.com/ciphera/pulse-backend/internal/identityanchor"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/ratelimit"
)

const (
	rvGeometry = `"screen":{"width":1440,"height":900},"timezone":"Europe/Brussels","language":"en-US"`
	rvHuman    = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120 Safari/537.36"
	// * The probe's browser string: the same browser and system as rvHuman, so a stored first
	// * pageview passes the anchor's profile guard and the probe inherits from it.
	rvHumanTweaked = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/121 Safari/537.36"
	rvCrawler      = "Googlebot/2.1 (+http://www.google.com/bot.html)"
	rvWindows      = "Mozilla/5.0 (Windows NT 10.0) AppleWebKit/537.36 Chrome/120 Safari/537.36"
	rvIP           = "203.0.113.7"
	rvFirstKey     = "11111111-1111-4111-8111-111111111111"
	rvReloadKey    = "22222222-2222-4222-8222-222222222222"
	rvProbeKey     = "33333333-3333-4333-8333-333333333333"
	rvProbeAgain   = "44444444-4444-4444-8444-444444444444"
)

// reloadVerdict is what became of a pageview: written by the handler, enqueued on the
// buffer, or dropped for a reason (the drop recorder's: the bot filter's, a page rule's, ...).
type reloadVerdict struct {
	stored, enqueued int32
	drop             string
}

// reloadRig is the ingest handler wired as production wires it (the event rate limiter on,
// the anchor cache on Redis), on a miniredis the test owns.
type reloadRig struct {
	t          *testing.T
	site       *database.Site
	m          *miniredis.Miniredis
	accepted   *ingestFenceAcceptedSpy
	buf        *eventbuffer.EventBuffer
	drops      *ingestFenceDropSpy
	recorder   *ingestdrops.Recorder
	stored     atomic.Int32
	failWrites atomic.Bool
	onWrite    func() // runs inside the store's write, before it succeeds or fails
	router     *gin.Engine
}

func newReloadRig(t *testing.T, domain string, filterBots, buffered bool) *reloadRig {
	t.Helper()
	return newReloadRigWith(t, domain, filterBots, buffered, nil)
}

// newReloadRigWith is newReloadRig with a hook of the test's own, which the handler runs on its way
// into the bot filter's request rules (withBeforeBotCheck).
func newReloadRigWith(t *testing.T, domain string, filterBots, buffered bool, atBotCheck func()) *reloadRig {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := &reloadRig{t: t, site: &database.Site{
		ID: "site-1", Domain: domain, UserID: "u1",
		CollectPagePaths: true, CollectReferrers: true, CollectDeviceInfo: true,
		CollectGeoData: "none", CollectScreenResolution: true, FilterBots: filterBots,
		PageRules: json.RawMessage(`[{"type":"exclude","pattern":"/admin/**"}]`),
	}}
	db := &mockEventStore{
		getSiteByDomain: func(context.Context, string) (*database.Site, error) { return r.site, nil },
		createEvent: func(context.Context, *database.Event) error {
			if r.onWrite != nil {
				r.onWrite()
			}
			if r.failWrites.Load() {
				return errors.New("write refused")
			}
			r.stored.Add(1)
			return nil
		},
	}
	r.m = miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: r.m.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	r.accepted = &ingestFenceAcceptedSpy{}
	if buffered {
		r.buf = eventbuffer.New(nil, nil) // never started: Enqueue is the persist point
		r.buf.SetAccepted(r.accepted)
	}
	r.drops = &ingestFenceDropSpy{}
	r.recorder = ingestdrops.New(r.drops, time.Hour)
	r.router = gin.New()
	r.router.Use(StoreClientIPMiddleware())
	// * The rule's bound is seconds here, not production's 300 ms: these tests assert what the
	// * rule leaves in Redis, and a test process the OS did not schedule for 300 ms would turn
	// * the bound into a result (TestAStalledRedisCostsTheRuleItsBoundNotSeconds keeps New).
	lists, err := botfilter.LoadLists("")
	if err != nil {
		t.Fatalf("bot filter lists: %v", err)
	}
	opts := []EventHandlerOption{WithBotFilter(lists)}
	if atBotCheck != nil {
		opts = append(opts, withBeforeBotCheck(atBotCheck))
	}
	r.router.POST("/events", CreateEventHandler(db, r.buf, ratelimit.NewEventRateLimiter(rdb), nil, nil,
		r.recorder, identityanchor.NewWithBound(rdb, 5*time.Second), nil, opts...))
	return r
}

func (r *reloadRig) send(ua, body string) (int, map[string]any) {
	r.t.Helper()
	return r.sendWith(context.Background(), ua, body)
}

// sendWith is send on the request context ctx, which the test may cancel mid-request (a
// client that left).
func (r *reloadRig) sendWith(ctx context.Context, ua, body string) (int, map[string]any) {
	r.t.Helper()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://"+r.site.Domain)
	req.Header.Set("User-Agent", ua)
	req.Header.Set("X-Forwarded-For", rvIP)
	w := httptest.NewRecorder()
	r.router.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// body is a pageview of path with extra JSON fields (each ending in a comma) spliced in.
func (r *reloadRig) body(path, extra string) string {
	return `{"domain":"` + r.site.Domain + `","url":"https://` + r.site.Domain + path + `",` + extra + rvGeometry + `}`
}

// session is the session the handler derives for ua from rvIP, today, on this site.
func (r *reloadRig) session(ua string) string {
	s, _ := computeIdentity(context.Background(), r.site.ID, r.site.Domain, rvIP, ua, siteIdentityLocation(r.site), r.site.IdentityWindowDays)
	return s
}

// claimDedupBuckets makes the next five seconds of pageviews from ua's session repeats a bot
// farm's twin request already claimed (the same-session dedup's 100 ms buckets).
func (r *reloadRig) claimDedupBuckets(ua string) {
	bucket := time.Now().UnixMilli() / 100
	for b := bucket; b < bucket+50; b++ {
		r.m.Set(fmt.Sprintf("pulse:dedup:%s:%s:%s:%d", r.site.ID, ratelimit.HashSessionID(r.session(ua)),
			ratelimit.HashSessionID("pageview"), b), "1")
	}
}

// saturate puts ua's session at the per-session limit, so its next request answers 429.
func (r *reloadRig) saturate(ua string) {
	r.m.Set("pulse:events:session:"+ratelimit.HashSessionID(r.session(ua)), "60")
}

// verdict is what became of the request just sent.
func (r *reloadRig) verdict() reloadVerdict {
	r.recorder.Flush(context.Background())
	v := reloadVerdict{stored: r.stored.Load(), enqueued: r.accepted.n.Load()}
	if reasons := r.drops.take(); len(reasons) > 0 {
		v.drop = strings.TrimPrefix(reasons[0], r.site.ID+"/")
	}
	return v
}

// reloadRecords is how many refresh-rule records Redis holds.
func (r *reloadRig) reloadRecords() int {
	n := 0
	for _, k := range r.m.Keys() {
		if strings.HasPrefix(k, "pulse:reload:") {
			n++
		}
	}
	return n
}

// verdictCase is a first pageview that reaches one verdict.
type verdictCase struct {
	name, domain, path, extra, ua, probeUA string
	filterBots, buffered, dedup            bool
	want                                   reloadVerdict
	// * inherits: the probe takes the first pageview's session through the anchor, which happens
	// * exactly when the first pageview was persisted (Put): the path every leak went through.
	inherits bool
}

func verdictCases() []verdictCase {
	return []verdictCase{
		{name: "stored", path: "/page", ua: rvHuman, probeUA: rvHumanTweaked, filterBots: true,
			want: reloadVerdict{stored: 1}, inherits: true},
		{name: "stored with bot filtering off", path: "/page", ua: rvHuman, probeUA: rvHumanTweaked,
			want: reloadVerdict{stored: 1}, inherits: true},
		{name: "stored through the buffer", path: "/page", ua: rvHuman, probeUA: rvHumanTweaked, filterBots: true, buffered: true,
			want: reloadVerdict{enqueued: 1}, inherits: true},
		{name: "test traffic", domain: "testtraffic.example", path: "/page", ua: rvHuman, probeUA: rvHumanTweaked, filterBots: true,
			want: reloadVerdict{drop: string(ingestdrops.ReasonTestTraffic)}},
		// * Production's path for test traffic: enqueued (and so cached as an anchor) and dropped
		// * by the buffer at write time, so the probe does inherit from it.
		{name: "test traffic through the buffer", domain: "testtraffic.example", path: "/page", ua: rvHuman, probeUA: rvHumanTweaked,
			filterBots: true, buffered: true, want: reloadVerdict{enqueued: 1}, inherits: true},
		{name: "declared crawler filtered", path: "/page", ua: rvCrawler, probeUA: rvCrawler + " x", filterBots: true,
			want: reloadVerdict{drop: "bot_known_bot"}},
		{name: "spam referrer filtered", path: "/page", extra: `"referrer":"https://01casino-x.ru/x",`,
			ua: rvWindows, probeUA: strings.Replace(rvWindows, "Chrome/120", "Chrome/121", 1), filterBots: true,
			want: reloadVerdict{drop: "bot_known_bot"}},
		{name: "excluded by a page rule", path: "/admin/users", ua: rvHuman, probeUA: rvHumanTweaked, filterBots: true,
			want: reloadVerdict{drop: string(ingestdrops.ReasonPageRuleExclude)}},
		{name: "dropped as a same-session duplicate", path: "/page", ua: rvHuman, probeUA: rvHumanTweaked, filterBots: true, dedup: true,
			want: reloadVerdict{drop: string(ingestdrops.ReasonSessionDedup)}},
	}
}

// forEachVerdict runs fn for every case, under both identity regimes (the session every
// answer keys on is derived by either), with the case's rig and its first pageview sent and
// proven to have reached the verdict it is named for.
func forEachVerdict(t *testing.T, fn func(t *testing.T, tc verdictCase, r *reloadRig, first map[string]any)) {
	SetTestTrafficDomains([]string{"testtraffic.example"})
	t.Cleanup(func() { SetTestTrafficDomains(nil) })
	for _, regime := range []struct {
		name string
		pin  func(*testing.T)
	}{{"legacy identity", withLegacyIdentity}, {"daily keys", withDailyIdentity}} {
		t.Run(regime.name, func(t *testing.T) {
			regime.pin(t)
			for _, tc := range verdictCases() {
				t.Run(tc.name, func(t *testing.T) {
					domain := tc.domain
					if domain == "" {
						domain = "example.com"
					}
					r := newReloadRig(t, domain, tc.filterBots, tc.buffered)
					if tc.dedup {
						r.claimDedupBuckets(tc.ua)
					}
					code, first := r.send(tc.ua, `{"domain":"`+domain+`","url":"https://`+domain+tc.path+`",`+tc.extra+rvGeometry+`,"idempotency_key":"`+rvFirstKey+`"}`)
					if code != http.StatusAccepted || first["id"] != rvFirstKey {
						t.Fatalf("first answer %d %v, want 202 with the request's own key", code, first)
					}
					if got := r.verdict(); got != tc.want {
						t.Fatalf("the first pageview's verdict is %+v, want %+v: the case does not test what it is named for", got, tc.want)
					}
					fn(t, tc, r, first)
				})
			}
		})
	}
}

// TestADeclaredReloadIsAnsweredTheSameWhateverTheVerdict keeps the server's refresh rule
// from reopening the oracle TestIngestResponseIsVerdictInvariant closes.
//
// The rule answers a declared reload with the id of the page's first load. Every way it has
// leaked the first load's verdict, each reproduced in review:
//
//  1. Remembered only where the event was STORED, a reload came back with the first id
//     ("kept") or a fresh one ("quarantined or dropped"). With idempotency keys a caller
//     needs no memory at all.
//  2. Keyed on the session AFTER anchor inheritance, the read came back through the anchor:
//     a reload naming the first pageview as its anchor, from a browser string one version
//     off, inherits the first session only if that pageview was stored (the anchor cache is
//     written at the persist points), so it hit the rule exactly then.
//  3. The same through the WRITE: the probe's own load, remembered under the inherited
//     session, left its own later reload unanswered exactly when the first was stored.
//
// So the rule reads and writes on the session the request's own address and browser give,
// and writes once, before any verdict. Each case first proves it reached its verdict, then:
// the anchor probe must get its own key back, the probe's own reload its key too, and the
// honest reload the first load's key, in every case.
func TestADeclaredReloadIsAnsweredTheSameWhateverTheVerdict(t *testing.T) {
	forEachVerdict(t, func(t *testing.T, tc verdictCase, r *reloadRig, first map[string]any) {
		path := tc.path
		inherited := testutil.ToFloat64(metrics.IdentityAnchor.WithLabelValues("inherited"))
		persisted := r.stored.Load() + r.accepted.n.Load()
		code, probe := r.send(tc.probeUA, r.body(path, tc.extra+`"idempotency_key":"`+rvProbeKey+`","anchor_id":"`+rvFirstKey+`","reload":true,`))
		if code != http.StatusAccepted || probe["id"] != rvProbeKey {
			t.Fatalf("the anchor probe was answered %d %v: whether it gets the first load's id must not depend on the verdict", code, probe)
		}
		if didInherit := testutil.ToFloat64(metrics.IdentityAnchor.WithLabelValues("inherited")) > inherited; didInherit != tc.inherits {
			t.Fatalf("the probe inherited the first pageview's identity: %v, want %v", didInherit, tc.inherits)
		}
		// * The same-session dedup keys on the session the probe derives, so a probe that
		// * inherited the first pageview's session is not dropped as its twin (it arrives in
		// * the same 100 ms bucket): it is kept like any pageview from a new session.
		if tc.inherits && r.stored.Load()+r.accepted.n.Load() != persisted+1 {
			t.Fatal("the probe that inherited the first session was not kept: the dedup followed the inherited session")
		}

		code, again := r.send(tc.probeUA, r.body(path, tc.extra+`"idempotency_key":"`+rvProbeAgain+`","reload":true,`))
		if code != http.StatusAccepted || again["id"] != rvProbeKey {
			t.Fatalf("the probe's own reload was answered %d %v, want the probe's id: the rule must remember a load under the session its request derives, whatever it inherited", code, again)
		}

		code, reload := r.send(tc.ua, r.body(path, tc.extra+`"idempotency_key":"`+rvReloadKey+`","reload":true,`))
		if code != http.StatusAccepted || reload["id"] != rvFirstKey {
			t.Fatalf("the reload was answered %d %v: whether it gets the first load's id must not depend on the verdict", code, reload)
		}
		for _, other := range []map[string]any{probe, again, reload} {
			if len(other) != len(first) || other["status"] != first["status"] {
				t.Fatalf("response shapes differ: %v vs %v", first, other)
			}
		}
	})
}

// TestTheSessionLimitDoesNotFollowAnInheritedSession: a second session from the same address
// is at its limit, and one request from it names the first pageview as its anchor. Charged
// to the inherited session the request was answered 202 exactly when the first pageview had
// been stored (it inherited), and 429 otherwise: the verdict again, through the limiter
// (review 25-10-2026, ANCHOR-LIMITER; on main since the anchor). Charged to the session the
// request itself derives, it is 429 whatever became of the first pageview.
func TestTheSessionLimitDoesNotFollowAnInheritedSession(t *testing.T) {
	forEachVerdict(t, func(t *testing.T, tc verdictCase, r *reloadRig, _ map[string]any) {
		r.saturate(tc.probeUA)
		code, out := r.send(tc.probeUA, r.body("/elsewhere", `"idempotency_key":"`+rvProbeKey+`","anchor_id":"`+rvFirstKey+`",`))
		if code != http.StatusTooManyRequests {
			t.Fatalf("a request from a session at its limit was answered %d %v, want 429 whatever became of the anchored pageview", code, out)
		}
	})
}

// A pageview answered without an id and kept nowhere (the session limit, a full buffer, a
// failed write) takes back the refresh rule's record of it, so a reload of that page is
// handled as a pageview, never folded into one nobody kept. A stored pageview leaves its
// record (the control).
func TestALoadThatKeepsNothingIsTakenBack(t *testing.T) {
	SetTestTrafficDomains(nil)
	t.Run("control: a stored pageview is remembered", func(t *testing.T) {
		r := newReloadRig(t, "example.com", true, false)
		if code, _ := r.send(rvHuman, r.body("/page", "")); code != http.StatusAccepted || r.reloadRecords() != 1 {
			t.Fatalf("status %d, %d record(s); want 202 and one", code, r.reloadRecords())
		}
	})
	t.Run("the session limit", func(t *testing.T) {
		r := newReloadRig(t, "example.com", true, false)
		r.saturate(rvHuman)
		if code, _ := r.send(rvHuman, r.body("/page", "")); code != http.StatusTooManyRequests {
			t.Fatalf("status %d, want 429", code)
		}
		if n := r.reloadRecords(); n != 0 {
			t.Fatalf("%d refresh record(s) left by a pageview the limit refused", n)
		}
	})
	t.Run("a full buffer", func(t *testing.T) {
		r := newReloadRig(t, "example.com", true, true)
		for r.buf.Enqueue(&database.Event{ID: "filler", SiteID: "site-1", EventName: "pageview"}) {
		}
		if code, _ := r.send(rvHuman, r.body("/page", "")); code != http.StatusServiceUnavailable {
			t.Fatalf("status %d, want 503", code)
		}
		if n := r.reloadRecords(); n != 0 {
			t.Fatalf("%d refresh record(s) left by a pageview the buffer refused", n)
		}
	})
	t.Run("a failed write", func(t *testing.T) {
		r := newReloadRig(t, "example.com", true, false)
		r.failWrites.Store(true)
		if code, _ := r.send(rvHuman, r.body("/page", "")); code != http.StatusInternalServerError {
			t.Fatalf("status %d, want 500", code)
		}
		if n := r.reloadRecords(); n != 0 {
			t.Fatalf("%d refresh record(s) left by a pageview that was not written", n)
		}
	})
	t.Run("a failed write after the client left", func(t *testing.T) {
		r := newReloadRig(t, "example.com", true, false)
		r.failWrites.Store(true)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.onWrite = cancel
		if code, _ := r.sendWith(ctx, rvHuman, r.body("/page", "")); code != http.StatusInternalServerError {
			t.Fatalf("status %d, want 500", code)
		}
		if n := r.reloadRecords(); n != 0 {
			t.Fatalf("%d refresh record(s) left by a pageview whose client left before the take-back", n)
		}
	})
}
