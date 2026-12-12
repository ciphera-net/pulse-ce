package api

// The refresh rule while another request of the same visitor is still in flight. The verdict
// tests in reload_verdict_test.go send their requests one after another, so they cannot see
// WHEN the rule's record is written or taken back relative to the rest of the handler. These
// tests send a declared reload from inside a first load, at a chosen point of its processing,
// deterministically (a miniredis pre-hook runs before the command, with no lock held; a hook of
// the test's own runs on the way into the bot filter's request rules), and check the answer.

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2/server"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// overlap sends one declared reload of tc's page from inside a first load and keeps its answer.
type overlap struct {
	fired, nested atomic.Bool
	code          int
	out           map[string]any
	recordsThen   int // refresh records in Redis when the reload was sent
}

func (o *overlap) fire(r *reloadRig, ua, path, extra string) {
	if o.nested.Load() || !o.fired.CompareAndSwap(false, true) {
		return
	}
	o.nested.Store(true)
	defer o.nested.Store(false)
	o.recordsThen = r.reloadRecords()
	o.code, o.out = r.send(ua, r.body(path, extra+`"idempotency_key":"`+rvReloadKey+`","reload":true,`))
}

// atRedis fires the reload before the first Redis command whose key starts with prefix.
func (o *overlap) atRedis(r *reloadRig, cmds []string, prefix, ua, path, extra string) {
	r.m.Server().SetPreHook(func(_ *server.Peer, cmd string, args ...string) bool {
		for _, c := range cmds {
			if cmd != c {
				continue
			}
			for _, a := range args {
				if strings.HasPrefix(a, prefix) {
					o.fire(r, ua, path, extra)
					return false
				}
			}
		}
		return false
	})
}

func (o *overlap) require(t *testing.T, wantCode int, wantID string) {
	t.Helper()
	if !o.fired.Load() {
		t.Fatal("the overlap point was never reached")
	}
	if o.code != wantCode || (wantID != "" && o.out["id"] != wantID) {
		t.Fatalf("a declared reload sent from inside the first load (%d refresh record(s) then) was answered %d %v, want %d with id %q",
			o.recordsThen, o.code, o.out, wantCode, wantID)
	}
}

func eachVerdictInBothRegimes(t *testing.T, only func(verdictCase) bool, fn func(t *testing.T, tc verdictCase)) {
	SetTestTrafficDomains([]string{"testtraffic.example"})
	t.Cleanup(func() { SetTestTrafficDomains(nil) })
	for _, regime := range []struct {
		name string
		pin  func(*testing.T)
	}{{"legacy identity", withLegacyIdentity}, {"daily keys", withDailyIdentity}} {
		t.Run(regime.name, func(t *testing.T) {
			regime.pin(t)
			for _, tc := range verdictCases() {
				if only != nil && !only(tc) {
					continue
				}
				t.Run(tc.name, func(t *testing.T) { fn(t, tc) })
			}
		})
	}
}

func rigFor(t *testing.T, tc verdictCase, atBotCheck func()) *reloadRig {
	t.Helper()
	domain := tc.domain
	if domain == "" {
		domain = "example.com"
	}
	return newReloadRigWith(t, domain, tc.filterBots, tc.buffered, atBotCheck)
}

// sendFirst sends tc's first load and requires the uniform answer; the overlapped reload's
// answer is checked before the verdict, because a reload the rule misses is processed as a
// pageview of its own inside the first load and can change what becomes of the first.
func sendFirst(t *testing.T, r *reloadRig, tc verdictCase) {
	t.Helper()
	if tc.dedup {
		r.claimDedupBuckets(tc.ua)
	}
	code, first := r.send(tc.ua, `{"domain":"`+r.site.Domain+`","url":"https://`+r.site.Domain+tc.path+`",`+tc.extra+rvGeometry+`,"idempotency_key":"`+rvFirstKey+`"}`)
	if code != http.StatusAccepted || first["id"] != rvFirstKey {
		t.Fatalf("first answer %d %v, want 202 with the request's own key", code, first)
	}
}

func requireVerdict(t *testing.T, r *reloadRig, tc verdictCase) {
	t.Helper()
	if got := r.verdict(); got != tc.want {
		t.Fatalf("the first pageview's verdict is %+v, want %+v: the case does not test what it is named for", got, tc.want)
	}
}

// The record is written once, before anything decides what becomes of the event, so a
// declared reload that overlaps the first load is answered with the first load's id
// whatever its verdict. Written at each exit instead, it landed earlier on the quarantine
// and drop paths than on the stored ones, and such a reload hit or missed by the verdict
// (review 25-10-2026, RELOAD-RACE and H1). Here: from inside the first load's session-limit
// call, every verdict, both identity regimes.
func TestAReloadOverlappingTheFirstLoadAtTheSessionLimitGetsTheFirstID(t *testing.T) {
	eachVerdictInBothRegimes(t, nil, func(t *testing.T, tc verdictCase) {
		r, o := rigFor(t, tc, nil), &overlap{}
		o.atRedis(r, []string{"EVAL", "EVALSHA"}, "pulse:events:session:", tc.ua, tc.path, tc.extra)
		sendFirst(t, r, tc)
		o.require(t, http.StatusAccepted, rvFirstKey)
		requireVerdict(t, r, tc)
	})
}

// The same from inside the first load's entry into the bot filter's request rules, which no Redis
// command marks, for the cases with bot filtering on.
func TestAReloadOverlappingTheFirstLoadAtTheBotFilterGetsTheFirstID(t *testing.T) {
	eachVerdictInBothRegimes(t, func(tc verdictCase) bool { return tc.filterBots }, func(t *testing.T, tc verdictCase) {
		o := &overlap{}
		var r *reloadRig
		r = rigFor(t, tc, func() { o.fire(r, tc.ua, tc.path, tc.extra) })
		sendFirst(t, r, tc)
		o.require(t, http.StatusAccepted, rvFirstKey)
		requireVerdict(t, r, tc)
	})
}

// Control: from inside the per-site limit, which comes before the write, there is no record
// yet and the reload is a pageview of its own: the harness tells before the write from after.
func TestAReloadBeforeTheFirstLoadsWriteIsAPageviewOfItsOwn(t *testing.T) {
	eachVerdictInBothRegimes(t, func(tc verdictCase) bool { return tc.name == "stored" || tc.name == "declared crawler filtered" }, func(t *testing.T, tc verdictCase) {
		r, o := rigFor(t, tc, nil), &overlap{}
		o.atRedis(r, []string{"EVAL", "EVALSHA"}, "pulse:events:site:", tc.ua, tc.path, tc.extra)
		sendFirst(t, r, tc)
		if !o.fired.Load() {
			t.Fatal("the overlap point was never reached")
		}
		if o.recordsThen != 0 || o.out["id"] != rvReloadKey {
			t.Fatalf("before the write: %d record(s), the reload was answered %v; want none and its own id", o.recordsThen, o.out)
		}
	})
}

// A load that names an anchor looks it up before anything else decides its fate, and the
// lookup takes longer when the anchored pageview was not stored (a cache miss, then the
// database). The rule's read, mint and write therefore sit ABOVE that lookup: a reload sent
// while the load is inside it finds the load's record whether or not the anchor was stored,
// and is answered with the load's id; from a saturated session it is answered 429, as every
// request of that session is, so the moment a refused load takes its record back says
// nothing either (review 25-10-2026, H5).
func TestAReloadDuringTheLoadsAnchorLookupIsAnsweredTheSameWhetherTheAnchorWasStored(t *testing.T) {
	for _, regime := range []struct {
		name string
		pin  func(*testing.T)
	}{{"legacy identity", withLegacyIdentity}, {"daily keys", withDailyIdentity}} {
		t.Run(regime.name, func(t *testing.T) {
			regime.pin(t)
			SetTestTrafficDomains(nil)
			for _, anchor := range []struct {
				name, id string
			}{{"a stored anchor", rvFirstKey}, {"an anchor never stored", "55555555-5555-4555-8555-555555555555"}} {
				for _, saturated := range []bool{false, true} {
					t.Run(anchor.name+map[bool]string{false: "", true: ", saturated session"}[saturated], func(t *testing.T) {
						r, o := newReloadRig(t, "example.com", false, false), &overlap{}
						if code, first := r.send(rvHuman, r.body("/page", `"idempotency_key":"`+rvFirstKey+`",`)); code != http.StatusAccepted || first["id"] != rvFirstKey || r.stored.Load() != 1 {
							t.Fatalf("setup: the anchored pageview was answered %d %v, stored %d", code, first, r.stored.Load())
						}
						if saturated {
							r.saturate(rvHuman)
						}
						o.atRedis(r, []string{"GET"}, "pulse:anchor:", rvHuman, "/load", "")
						code, out := r.send(rvHuman, r.body("/load", `"idempotency_key":"`+rvProbeKey+`","anchor_id":"`+anchor.id+`",`))
						if saturated {
							if code != http.StatusTooManyRequests {
								t.Fatalf("setup: the load from a saturated session was answered %d %v, want 429", code, out)
							}
							o.require(t, http.StatusTooManyRequests, "")
							return
						}
						if code != http.StatusAccepted || out["id"] != rvProbeKey {
							t.Fatalf("setup: the load was answered %d %v", code, out)
						}
						o.require(t, http.StatusAccepted, rvProbeKey)
					})
				}
			}
		})
	}
}

// The handler takes back only a record THIS request may have written: a retry of a stored
// pageview with the same key, refused by the session limit, finds the record held (NX
// refused) and must leave it, though a compare-and-delete could not tell the two apart (both
// hold the same id) (review 25-10-2026, H2).
func TestARefusedRetryKeepsTheStoredLoadsRecord(t *testing.T) {
	for _, regime := range []struct {
		name string
		pin  func(*testing.T)
	}{{"legacy identity", withLegacyIdentity}, {"daily keys", withDailyIdentity}} {
		t.Run(regime.name, func(t *testing.T) {
			regime.pin(t)
			SetTestTrafficDomains(nil)
			r := newReloadRig(t, "example.com", true, false)
			code, first := r.send(rvHuman, r.body("/page", `"idempotency_key":"`+rvFirstKey+`",`))
			if code != http.StatusAccepted || first["id"] != rvFirstKey || r.stored.Load() != 1 || r.reloadRecords() != 1 {
				t.Fatalf("setup: first load %d %v stored=%d records=%d, want 202 with its key, stored once, one record",
					code, first, r.stored.Load(), r.reloadRecords())
			}
			r.saturate(rvHuman)
			if code, out := r.send(rvHuman, r.body("/page", `"idempotency_key":"`+rvFirstKey+`",`)); code != http.StatusTooManyRequests {
				t.Fatalf("setup: the retry from a saturated session was answered %d %v, want 429", code, out)
			}
			var held []string
			for _, k := range r.m.Keys() {
				if strings.HasPrefix(k, "pulse:reload:") {
					v, _ := r.m.Get(k)
					held = append(held, v)
				}
			}
			if len(held) != 1 || held[0] != rvFirstKey {
				t.Fatalf("the refused retry took back a record its request did not write: records %v, want the stored load's", held)
			}
		})
	}
}

// The take-back keys on the session the record was written under, the derived one, never on
// an inherited one: keyed on the inherited session it would miss the record exactly when the
// anchor was stored, and the record of a refused pageview would answer reloads by the verdict
// (review 25-10-2026, H2).
func TestTheTakeBackKeysOnTheDerivedSession(t *testing.T) {
	forEachVerdict(t, func(t *testing.T, tc verdictCase, r *reloadRig, _ map[string]any) {
		if n := r.reloadRecords(); n != 1 {
			t.Fatalf("setup: %d record(s) after the first pageview, want 1", n)
		}
		inherited := testutil.ToFloat64(metrics.IdentityAnchor.WithLabelValues("inherited"))
		r.saturate(tc.probeUA)
		code, out := r.send(tc.probeUA, r.body("/elsewhere", `"idempotency_key":"`+rvProbeKey+`","anchor_id":"`+rvFirstKey+`",`))
		if code != http.StatusTooManyRequests {
			t.Fatalf("setup: the anchored probe from a saturated session was answered %d %v, want 429", code, out)
		}
		didInherit := testutil.ToFloat64(metrics.IdentityAnchor.WithLabelValues("inherited")) > inherited
		if didInherit != tc.inherits {
			t.Fatalf("setup: the probe inherited the first pageview's identity: %v, want %v", didInherit, tc.inherits)
		}
		if n := r.reloadRecords(); n != 1 {
			t.Errorf("the refused anchored probe left its refresh record (inherits=%v): %d record(s), want only the first pageview's", didInherit, n)
		}
		if code, reload := r.send(tc.probeUA, r.body("/elsewhere", `"idempotency_key":"`+rvProbeAgain+`","reload":true,`)); code != http.StatusTooManyRequests {
			t.Fatalf("the reload after a refused anchored pageview was answered %d %v (inherits=%v), want 429", code, reload, didInherit)
		}
	})
}

// The same at the other two exits that keep nothing, a full buffer (503) and a failed write
// (500), with the anchored probe inheriting from a stored first pageview. Bot filtering is off
// so the same-session dedup does not answer the quick second request on its own.
func TestTheTakeBackKeysOnTheDerivedSessionAtTheOtherExits(t *testing.T) {
	for _, regime := range []struct {
		name string
		pin  func(*testing.T)
	}{{"legacy identity", withLegacyIdentity}, {"daily keys", withDailyIdentity}} {
		t.Run(regime.name, func(t *testing.T) {
			regime.pin(t)
			SetTestTrafficDomains(nil)
			for _, exit := range []struct {
				name     string
				buffered bool
				want     int
				fail     func(*reloadRig)
			}{
				{"a full buffer", true, http.StatusServiceUnavailable, func(r *reloadRig) {
					for r.buf.Enqueue(&database.Event{ID: "filler", SiteID: "site-1", EventName: "pageview"}) {
					}
				}},
				{"a failed write", false, http.StatusInternalServerError, func(r *reloadRig) { r.failWrites.Store(true) }},
			} {
				t.Run(exit.name, func(t *testing.T) {
					r := newReloadRig(t, "example.com", false, exit.buffered)
					code, first := r.send(rvHuman, `{"domain":"example.com","url":"https://example.com/page",`+rvGeometry+`,"idempotency_key":"`+rvFirstKey+`"}`)
					if code != http.StatusAccepted || first["id"] != rvFirstKey {
						t.Fatalf("setup: first load %d %v", code, first)
					}
					exit.fail(r)
					inherited := testutil.ToFloat64(metrics.IdentityAnchor.WithLabelValues("inherited"))
					if code, out := r.send(rvHumanTweaked, r.body("/elsewhere", `"idempotency_key":"`+rvProbeKey+`","anchor_id":"`+rvFirstKey+`",`)); code != exit.want {
						t.Fatalf("setup: the anchored probe was answered %d %v, want %d", code, out, exit.want)
					}
					if testutil.ToFloat64(metrics.IdentityAnchor.WithLabelValues("inherited")) <= inherited {
						t.Fatal("setup: the probe did not inherit the stored first pageview's identity")
					}
					if n := r.reloadRecords(); n != 1 {
						t.Errorf("the refused anchored probe left its refresh record: %d record(s), want only the first pageview's", n)
					}
					if code, reload := r.send(rvHumanTweaked, r.body("/elsewhere", `"idempotency_key":"`+rvProbeAgain+`","reload":true,`)); code != exit.want {
						t.Fatalf("the reload after a refused anchored pageview was answered %d %v, want %d: the take-back left the record", code, reload, exit.want)
					}
				})
			}
		})
	}
}
