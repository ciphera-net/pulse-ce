package identitykey

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

var hex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

// pod is one pulse-backend replica's store, on a shared miniredis whose clock the test
// owns: EXAT expiries are read against it, so the dates below never depend on today.
func pod(t *testing.T, m *miniredis.Miniredis, wrap string, now *time.Time) *Store {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	s := New(rdb, []byte(wrap))
	s.now = func() time.Time { return *now }
	return s
}

func redisAt(t *testing.T, now time.Time) *miniredis.Miniredis {
	t.Helper()
	m := miniredis.RunT(t)
	m.SetTime(now)
	return m
}

func count(outcome string) float64 {
	return testutil.ToFloat64(metrics.IdentityDayKey.WithLabelValues(outcome))
}

func brussels(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}
	return loc
}

const wrapProd = "production-hmac-key-production-hmac-key"

// Two replicas, one visitor: whichever pod a request lands on, the same site-day gives
// the same id. One pod creates the key, the other adopts it.
func TestTwoPodsAgreeOnOneSiteDayKey(t *testing.T) {
	loc := brussels(t)
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, loc)
	m := redisAt(t, now)
	a, b := pod(t, m, wrapProd, &now), pod(t, m, wrapProd, &now)
	created, adopted := count("created"), count("adopted")

	ctx := context.Background()
	idA := a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
	idB := b.Hash(ctx, "site-1", now.Add(3*time.Hour), "example.com", "203.0.113.9", "UA")

	if !hex32.MatchString(idA) {
		t.Fatalf("id %q is not 32 hex characters, the shape every reader expects", idA)
	}
	if idA != idB {
		t.Fatal("two pods gave one visitor two ids on the same site-day")
	}
	if got := count("created") - created; got != 1 {
		t.Errorf("created %v keys, want 1", got)
	}
	if got := count("adopted") - adopted; got != 1 {
		t.Errorf("adopted %v keys, want 1", got)
	}
}

// Each site and each day has its own key: the same visitor on two sites, or on one site
// on two days, has unrelated ids.
func TestKeysAreScopedToOneSiteAndOneDay(t *testing.T) {
	loc := brussels(t)
	now := time.Date(2026, time.November, 3, 23, 30, 0, 0, loc)
	m := redisAt(t, now)
	s := pod(t, m, wrapProd, &now)
	ctx := context.Background()

	base := s.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
	if s.Hash(ctx, "site-2", now, "example.com", "203.0.113.9", "UA") == base {
		t.Error("two sites shared a key")
	}
	if s.Hash(ctx, "site-1", now.Add(time.Hour), "example.com", "203.0.113.9", "UA") == base {
		t.Error("the next day reused the previous day's key")
	}
	if s.Hash(ctx, "site-1", now.Add(-time.Hour), "example.com", "203.0.113.9", "UA") != base {
		t.Error("one site-day gave two ids")
	}
}

// Every input moves the id, and the fields are length-prefixed: ("ab","c") and ("a","bc")
// were the same bytes under the old unseparated concatenation.
func TestEveryFieldCountsAndFieldsCannotRunTogether(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	s := pod(t, redisAt(t, now), wrapProd, &now)
	ctx := context.Background()
	base := s.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
	for name, f := range map[string][3]string{
		"domain": {"example.org", "203.0.113.9", "UA"},
		"ip":     {"example.com", "203.0.113.8", "UA"},
		"ua":     {"example.com", "203.0.113.9", "UB"},
	} {
		if s.Hash(ctx, "site-1", now, f[0], f[1], f[2]) == base {
			t.Errorf("%s does not take part in the id", name)
		}
	}
	if s.Hash(ctx, "site-1", now, "ab", "c") == s.Hash(ctx, "site-1", now, "a", "bc") {
		t.Error("field boundaries are not part of the hash")
	}
}

// Deleted when the day ends: the key's Redis expiry is the site's midnight plus the
// margin, the pod forgets it then too, and the next day's id comes from a fresh key.
func TestTheKeyIsDeletedWhenTheSitesDayEnds(t *testing.T) {
	// The customer-facing promise names this number ("five minutes after your site's day
	// ends"): a change here is a change to that sentence, not a tuning knob.
	if Margin != 5*time.Minute {
		t.Fatalf("Margin = %v; the published promise says five minutes", Margin)
	}
	loc := brussels(t)
	now := time.Date(2026, time.November, 3, 22, 0, 0, 0, loc)
	m := redisAt(t, now)
	s := pod(t, m, wrapProd, &now)
	ctx := context.Background()
	s.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")

	name := s.name("site-1", now)
	midnight := time.Date(2026, time.November, 4, 0, 0, 0, 0, loc)
	if ttl := m.TTL(name); ttl != midnight.Add(Margin).Sub(now) {
		t.Fatalf("Redis TTL = %v, want the time to the site's midnight plus %v (%v)", ttl, Margin, midnight.Add(Margin).Sub(now))
	}

	// One second before the margin runs out the pod still holds the key.
	now = midnight.Add(Margin - time.Second)
	s.evictExpired(ctx)
	if len(s.held) != 1 {
		t.Fatal("evicted before the margin ran out")
	}
	now = midnight.Add(Margin)
	s.evictExpired(ctx)
	if len(s.held) != 0 {
		t.Fatal("the pod still holds a key whose day has ended")
	}
	if m.Exists(name) {
		t.Fatal("the key is still in Redis after its day ended")
	}
}

// What Redis holds is not the key: it is sealed under this environment's wrap key and
// bound to its own name, and another environment neither reads it nor contends for it.
func TestRedisNeverHoldsTheKeyInTheClear(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	m := redisAt(t, now)
	prod := pod(t, m, wrapProd, &now)
	staging := pod(t, m, "staging-hmac-key-staging-hmac-key-0000", &now)
	ctx := context.Background()

	idProd := prod.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
	idStaging := staging.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
	if idProd == idStaging {
		t.Fatal("two environments derived the same id")
	}

	keys := m.Keys()
	if len(keys) != 2 {
		t.Fatalf("Redis holds %d keys, want one per environment: %v", len(keys), keys)
	}
	if prod.fp == staging.fp || !strings.Contains(prod.name("site-1", now), prod.fp) {
		t.Fatal("the key name must carry the wrap key's fingerprint")
	}

	name := prod.name("site-1", now)
	raw, err := m.Get(name)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	prod.mu.RLock()
	clear := prod.held[name].key
	prod.mu.RUnlock()
	if bytes.Contains([]byte(raw), clear) {
		t.Fatal("Redis holds the key in the clear")
	}
	if _, _, err := staging.open(name, []byte(raw)); err == nil {
		t.Fatal("another wrap key opened the stored value")
	}
	// Bound to its own name: the same bytes under another site-day's name do not open.
	other := prod.name("site-2", now)
	if _, _, err := prod.open(other, []byte(raw)); err == nil {
		t.Fatal("one site-day's value opened under another's name")
	}
}

// Redis keeps a slow command's string arguments only up to their first 128 bytes, so a SET
// of a day key that is ever slower than slowlog-log-slower-than leaves the value's first
// 128 bytes in Redis's memory, possibly long after the key was deleted. Those bytes are
// the same fixed prefix in every value: the nonce, the mint instant and the key all sit
// behind it.
func TestRedisSlowLogKeepsNoPartOfASealedKey(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	m := redisAt(t, now)
	a := pod(t, m, wrapProd, &now)
	b := pod(t, m, wrapProd, &now)
	ctx := context.Background()
	a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
	b.Hash(ctx, "site-2", now, "example.org", "203.0.113.9", "UA")

	var logged [][]byte
	for _, site := range []string{"site-1", "site-2"} {
		name := a.name(site, now)
		raw, err := m.Get(name)
		if err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		v := []byte(raw)
		if want := slowLogArgBytes + a.aead.NonceSize() + sealedBytes + a.aead.Overhead(); len(v) != want {
			t.Fatalf("a sealed value is %d bytes, want %d: the fixed prefix and then the sealed key", len(v), want)
		}
		// What a slow-log entry keeps of the SET's value argument (Redis 7.4, slowlog.c).
		logged = append(logged, v[:slowLogArgBytes])
		if _, _, err := a.open(name, v); err != nil {
			t.Fatalf("open: %v", err)
		}
		if _, _, err := a.open(name, v[slowLogArgBytes:]); err == nil {
			t.Fatal("a value without the prefix opened: open does not check the format")
		}
		altered := bytes.Clone(v)
		altered[0] ^= 1
		if _, _, err := a.open(name, altered); err == nil {
			t.Fatal("a value with another prefix opened: open does not check the format")
		}
	}
	if !bytes.Equal(logged[0], sealPrefix) || !bytes.Equal(logged[1], sealPrefix) {
		t.Fatal("the part of a sealed value a slow log keeps is not the fixed prefix: it carries the nonce, the mint instant or the key")
	}
}

// A value that opens under the wrap key but carries a plaintext of the wrong length is
// refused, not sliced: open runs on the loop goroutine, where a panic is not recovered.
func TestAValueOfTheWrongLengthDoesNotOpen(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	s := pod(t, redisAt(t, now), wrapProd, &now)
	name := s.name("site-1", now)
	nonce := make([]byte, s.aead.NonceSize())
	for _, n := range []int{0, 8, sealedBytes - 1, sealedBytes + 1} {
		v := append(append([]byte(nil), sealPrefix...), nonce...)
		v = s.aead.Seal(v, nonce, make([]byte, n), []byte(name))
		if _, _, err := s.open(name, v); err == nil {
			t.Errorf("a sealed plaintext of %d bytes opened", n)
		}
	}
}

// The first request of a site-day whose client has already left still creates the shared
// key: the fetch is detached from the caller's cancellation, so a gone client never makes
// the pod fail open and split the day (review 25-10-2026, S-DETACH).
func TestAFirstRequestWhoseClientLeftStillCreatesTheSharedKey(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	m := redisAt(t, now)
	a, b := pod(t, m, wrapProd, &now), pod(t, m, wrapProd, &now)
	failopen, created, adopted := count("failopen"), count("created"), count("adopted")
	gone, leave := context.WithCancel(context.Background())
	leave()
	idA := a.Hash(gone, "site-1", now, "example.com", "203.0.113.9", "UA")
	idB := b.Hash(context.Background(), "site-1", now, "example.com", "203.0.113.9", "UA")
	if got := count("failopen") - failopen; got != 0 {
		t.Fatalf("failopen +%v: a cancelled request context made the fetch fail open", got)
	}
	if count("created")-created != 1 || count("adopted")-adopted != 1 {
		t.Errorf("created +%v, adopted +%v; want one each", count("created")-created, count("adopted")-adopted)
	}
	if idA != idB {
		t.Fatal("two pods gave one visitor two ids on the same site-day")
	}
}

// Redis down on a pod's first request of a site-day: the request is still served, on a
// key of the pod's own, and once Redis is back both pods converge on one key.
func TestFailOpenThenConverge(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	m := redisAt(t, now)
	a, b := pod(t, m, wrapProd, &now), pod(t, m, wrapProd, &now)
	ctx := context.Background()
	failopen, published, conflict := count("failopen"), count("published"), count("conflict")

	m.SetError("LOADING Redis is loading the dataset in memory")
	idA := a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
	now = now.Add(time.Second) // b mints a second later: a's key is the older one
	idB := b.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
	if !hex32.MatchString(idA) || !hex32.MatchString(idB) {
		t.Fatal("a pod without Redis must still produce an id")
	}
	if got := count("failopen") - failopen; got != 2 {
		t.Fatalf("failopen = %v, want 2", got)
	}

	m.SetError("")
	a.reconcile(ctx) // a publishes its key first
	b.reconcile(ctx) // b finds a's older key and switches to it
	if got := count("published") - published; got != 1 {
		t.Errorf("published = %v, want 1", got)
	}
	if got := count("conflict") - conflict; got != 1 {
		t.Errorf("conflict = %v, want 1", got)
	}
	if a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA") !=
		b.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA") {
		t.Fatal("the pods did not converge on one key")
	}
	if a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA") != idA {
		t.Fatal("the pod whose key was published changed its ids")
	}
}

// Redis restarts (no persistence, by design) while the pods hold the key: the loop
// puts the SAME key back, so nobody's id changes and a pod starting later adopts it.
func TestALostKeyIsRepublishedUnchanged(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	m := redisAt(t, now)
	a := pod(t, m, wrapProd, &now)
	ctx := context.Background()
	before := a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
	republished := count("republished")

	m.FlushAll()
	a.reconcile(ctx)
	if got := count("republished") - republished; got != 1 {
		t.Fatalf("republished = %v, want 1", got)
	}
	// Put back with the day's expiry: without it the key would outlive its day whenever no
	// pod holds it at the deadline to delete it.
	name := a.name("site-1", now)
	if ttl, want := m.TTL(name), time.Date(2026, time.November, 4, 0, 0, 0, 0, time.UTC).Add(Margin).Sub(now); ttl != want {
		t.Fatalf("the republished key's TTL is %v, want %v (the site's midnight plus the margin)", ttl, want)
	}
	late := pod(t, m, wrapProd, &now)
	if late.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA") != before {
		t.Fatal("a pod starting after the Redis restart got another key")
	}
}

// A stored value this environment cannot open (corruption, in practice) is replaced,
// counted, and never stops a request.
func TestAnUnreadableValueIsReplaced(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	m := redisAt(t, now)
	s := pod(t, m, wrapProd, &now)
	ctx := context.Background()
	undecryptable, created := count("undecryptable"), count("created")
	if err := m.Set(s.name("site-1", now), "not a sealed key"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if id := s.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA"); !hex32.MatchString(id) {
		t.Fatalf("id %q", id)
	}
	if count("undecryptable")-undecryptable != 1 || count("created")-created != 1 {
		t.Fatal("an unreadable value must be counted and replaced by a created key")
	}
	if _, _, err := s.read(ctx, s.rdb, s.name("site-1", now)); err != nil {
		t.Fatalf("the replacement does not read back: %v", err)
	}
}

// No Redis at all is a development machine or a test: per-process keys, counted
// `local`, so production can never run on them unnoticed.
func TestWithoutRedisEveryProcessHasItsOwnKeys(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	local := count("local")
	a, b := New(nil, []byte(wrapProd)), New(nil, []byte(wrapProd))
	ctx := context.Background()
	if a.Hash(ctx, "site-1", now, "x") == b.Hash(ctx, "site-1", now, "x") {
		t.Fatal("two processes without Redis shared a key")
	}
	if count("local")-local != 2 {
		t.Fatal("per-process keys must be counted as local")
	}
}

// A pod that stops forgets every key it held.
func TestRunWipesKeysOnShutdown(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	s := pod(t, redisAt(t, now), wrapProd, &now)
	s.Hash(context.Background(), "site-1", now, "x")
	s.mu.RLock()
	var held []byte
	for _, e := range s.held {
		held = e.key
	}
	s.mu.RUnlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	cancel()
	<-done
	if len(s.held) != 0 {
		t.Fatal("keys survived shutdown")
	}
	if !bytes.Equal(held, make([]byte, KeyBytes)) {
		t.Fatal("a held key was dropped without being zeroed")
	}
}

func TestClockSkewIsMeasured(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	m := redisAt(t, now.Add(7*time.Second))
	s := pod(t, m, wrapProd, &now)
	s.measureSkew(context.Background())
	if got := testutil.ToFloat64(metrics.IdentityDayKeyRedisClockSkew); got < 6.9 || got > 7.1 {
		t.Fatalf("skew = %v s, want 7", got)
	}
}

// The day ends at the first instant of the next local date, DST or not. Every day of
// 2026 in zones that move their clocks at midnight (Africa/Cairo, America/Havana,
// Asia/Beirut), by half an hour (Australia/Lord_Howe), at the usual hours
// (Europe/Brussels, America/New_York), not at all (Asia/Karachi), and the extremes
// (Pacific/Kiritimati, Etc/GMT+12).
func TestDayEndAcrossMidnightDST(t *testing.T) {
	for _, tz := range []string{
		"Africa/Cairo", "America/Havana", "Asia/Beirut", "Australia/Lord_Howe",
		"Europe/Brussels", "America/New_York", "Asia/Karachi", "Pacific/Kiritimati", "Etc/GMT+12",
	} {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			t.Fatalf("load %s: %v", tz, err)
		}
		for d := time.Date(2026, time.January, 1, 12, 0, 0, 0, loc); d.Year() == 2026; d = d.AddDate(0, 0, 1) {
			end := dayEnd(d).Add(-Margin)
			if end.In(loc).Format("2006-01-02") == d.Format("2006-01-02") {
				t.Fatalf("%s %s: the day 'ends' at %s, still inside it", tz, d.Format("2006-01-02"), end.In(loc))
			}
			if end.Add(-time.Nanosecond).In(loc).Format("2006-01-02") != d.Format("2006-01-02") {
				t.Fatalf("%s %s: the day ends at %s, after the next one began", tz, d.Format("2006-01-02"), end.In(loc))
			}
		}
	}
}

// The review's case: Redis restarts empty, and before the pod holding the morning's key
// has put it back, the OTHER pod gets the site's next request and mints a second key. Both
// pods must end on the morning's key, the one most of the day's rows were written under,
// whichever reconciles first; ids from before the restart stay valid.
func TestAfterARedisRestartBothPodsKeepTheOlderKey(t *testing.T) {
	for _, order := range []string{"holder reconciles first", "newcomer reconciles first"} {
		t.Run(order, func(t *testing.T) {
			now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
			m := redisAt(t, now)
			a, b := pod(t, m, wrapProd, &now), pod(t, m, wrapProd, &now)
			ctx := context.Background()
			morning := a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")

			m.FlushAll() // a restart: no persistence
			now = now.Add(30 * time.Minute)
			if got := b.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA"); got == morning {
				t.Fatal("setup: b should have minted a second key")
			}
			reasserted, conflict := count("reasserted"), count("conflict")
			if order == "holder reconciles first" {
				a.reconcile(ctx)
				b.reconcile(ctx)
			} else {
				b.reconcile(ctx)
				a.reconcile(ctx)
				b.reconcile(ctx)
			}
			for name, p := range map[string]*Store{"holder": a, "newcomer": b} {
				if got := p.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA"); got != morning {
					t.Errorf("%s ended on the newer key", name)
				}
			}
			if count("reasserted")-reasserted != 1 || count("conflict")-conflict != 1 {
				t.Errorf("reasserted +%v, conflict +%v; want one each", count("reasserted")-reasserted, count("conflict")-conflict)
			}
			// m's clock stayed at 09:00 (redisAt); its TTLs count from there.
			name := a.name("site-1", now)
			if ttl, want := m.TTL(name), time.Date(2026, time.November, 4, 0, 5, 0, 0, time.UTC).Sub(time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)); ttl != want {
				t.Errorf("the reasserted key's TTL is %v, want %v (the site's midnight plus the margin)", ttl, want)
			}
			late := pod(t, m, wrapProd, &now)
			if late.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA") != morning {
				t.Error("Redis does not hold the older key")
			}
		})
	}
}

// hookBoth adds h to both of the store's clients. New gives the request path and the loop
// WithTimeout clones of their own, and go-redis (v9.18) clones a client WITHOUT its hooks,
// so a hook added to the client passed to New reaches neither.
func hookBoth(s *Store, h redis.Hook) {
	s.rdb.AddHook(h)
	s.loop.AddHook(h)
}

// refuseWrites makes Redis serve reads and refuse every SET, as a full or read-only
// Redis does.
type refuseWrites struct{}

func (refuseWrites) DialHook(next redis.DialHook) redis.DialHook { return next }
func (refuseWrites) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "set" {
			err := errors.New("READONLY You can't write against a read only replica.")
			cmd.SetErr(err)
			return err
		}
		return next(ctx, cmd)
	}
}
func (refuseWrites) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// A key Redis will not take stays visible for as long as that lasts: the failopen count
// moves once, the unpublished gauge stays up through every round, and drops when the key
// is finally shared.
func TestAKeyRedisWillNotTakeStaysVisible(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	m := redisAt(t, now)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	s := New(rdb, []byte(wrapProd))
	hookBoth(s, refuseWrites{})
	s.now = func() time.Time { return now }
	ctx := context.Background()
	failopen := count("failopen")

	s.Hash(ctx, "site-1", now, "x")
	for i := 0; i < 3; i++ {
		s.reconcile(ctx)
	}
	if count("failopen")-failopen != 1 {
		t.Fatalf("failopen moved %v times, want once", count("failopen")-failopen)
	}
	if got := testutil.ToFloat64(metrics.IdentityDayKeysUnpublished); got != 1 {
		t.Fatalf("unpublished = %v after three refused rounds, want 1", got)
	}

	healthy := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { _ = healthy.Close() })
	s.rdb, s.loop = healthy, healthy
	s.reconcile(ctx)
	if got := testutil.ToFloat64(metrics.IdentityDayKeysUnpublished); got != 0 {
		t.Fatalf("unpublished = %v once Redis takes writes again, want 0", got)
	}
}

// refuseWritesWhile refuses every SET while on is set, and serves everything else.
type refuseWritesWhile struct{ on *bool }

func (r refuseWritesWhile) DialHook(next redis.DialHook) redis.DialHook { return next }
func (r refuseWritesWhile) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if *r.on && cmd.Name() == "set" {
			err := errors.New("READONLY You can't write against a read only replica.")
			cmd.SetErr(err)
			return err
		}
		return next(ctx, cmd)
	}
}
func (r refuseWritesWhile) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// A key that WAS published and can no longer be put back is as unshared as one that failed
// open, and the gauge says so: Redis restarts empty and then refuses writes (case 1), or
// another pod fills the empty Redis with a newer key and this pod cannot restore its older
// one (case 2). Before the fix both left the entry `published` and the gauge at 0, so the
// unpublished alert could never fire for a key with a morning behind it.
func TestAPublishedKeyThatCannotBePutBackIsUnpublished(t *testing.T) {
	for _, tc := range []string{"Redis lost it and refuses the SET", "another pod's newer key and the restore is refused"} {
		t.Run(tc, func(t *testing.T) {
			now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
			m := redisAt(t, now)
			a := pod(t, m, wrapProd, &now)
			refusing := false
			hookBoth(a, refuseWritesWhile{on: &refusing})
			ctx := context.Background()
			morning := a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
			a.reconcile(ctx)
			if got := testutil.ToFloat64(metrics.IdentityDayKeysUnpublished); got != 0 {
				t.Fatalf("setup: unpublished = %v for a created key, want 0", got)
			}

			m.FlushAll()
			if tc != "Redis lost it and refuses the SET" {
				now = now.Add(30 * time.Minute)
				b := pod(t, m, wrapProd, &now)
				if b.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA") == morning {
					t.Fatal("setup: the other pod should have minted a newer key")
				}
			}
			refusing = true
			a.reconcile(ctx)
			if got := testutil.ToFloat64(metrics.IdentityDayKeysUnpublished); got != 1 {
				t.Fatalf("unpublished = %v while Redis does not hold this pod's key, want 1", got)
			}
			if a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA") != morning {
				t.Fatal("the pod gave up its older key")
			}

			refusing = false
			a.reconcile(ctx)
			if got := testutil.ToFloat64(metrics.IdentityDayKeysUnpublished); got != 0 {
				t.Fatalf("unpublished = %v once Redis takes the key back, want 0", got)
			}
			late := pod(t, m, wrapProd, &now)
			if late.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA") != morning {
				t.Fatal("Redis does not hold the older key")
			}
		})
	}
}

// loseSetReply lets every SET reach Redis and then reports a timeout, as a reply lost on
// the way back does.
type loseSetReply struct{}

func (loseSetReply) DialHook(next redis.DialHook) redis.DialHook { return next }
func (loseSetReply) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err == nil && cmd.Name() == "set" {
			err = errors.New("i/o timeout")
			cmd.SetErr(err)
		}
		return err
	}
}
func (loseSetReply) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// A SET that landed but whose reply was lost leaves the pod failing open on the key it
// sent, stamped with the instant it SEALED, not the instant the reply was given up on: the
// pod and Redis then agree on the key's age, which is what the older-key rule compares.
func TestALostSetReplyKeepsTheSealedStamp(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	m := redisAt(t, now)
	a := pod(t, m, wrapProd, &now)
	a.rdb.AddHook(loseSetReply{})
	ctx := context.Background()
	clock := now
	a.now = func() time.Time { clock = clock.Add(250 * time.Millisecond); return clock }
	a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")

	name := a.name("site-1", now)
	raw, err := m.Get(name)
	if err != nil {
		t.Fatalf("setup: the SET did not land: %v", err)
	}
	k, at, err := a.open(name, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	a.mu.RLock()
	e := a.held[name]
	a.mu.RUnlock()
	if !bytes.Equal(e.key, k) || e.mintedAt != at {
		t.Fatalf("held stamp %d, Redis's %d (same key: %v); want the stamp the SET sealed", e.mintedAt, at, bytes.Equal(e.key, k))
	}
	if e.published {
		t.Fatal("a key whose SET reply was lost is not known to be published")
	}
}

// A pod's first request of a site-day waits on Redis for FetchTimeout at most, also when
// Redis accepts the connection and never answers, which a context deadline alone does not
// bound on the shared client (measured 3.0 s before New gave the store its own socket
// timeout). The request is still served, on a fail-open key.
func TestAStalledRedisCostsTheFirstRequestItsBound(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					if _, err := c.Read(buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	opt, err := redis.ParseURL("redis://" + l.Addr().String() + "/0")
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })
	s := New(rdb, []byte(wrapProd))
	failopen := count("failopen")

	start := time.Now()
	id := s.Hash(context.Background(), "site-1", time.Now().UTC(), "example.com", "203.0.113.9", "UA")
	if took := time.Since(start); took > time.Second {
		t.Fatalf("the first request of a site-day waited %v on a stalled Redis", took)
	}
	if !hex32.MatchString(id) || count("failopen")-failopen != 1 {
		t.Fatalf("id %q, failopen +%v; want an id on a fail-open key", id, count("failopen")-failopen)
	}
}

// Two pods hold one key and Redis loses it (a restart). Both reconcile; the one whose SET
// NX lands counts `republished`, the other finds its own key back and counts nothing. Neither
// counts `published`, which means a key minted while Redis was down reached it: nothing was.
// A key whose first SET after the loss is refused counts `republished` when it lands later.
func TestPuttingAKeyBackIsNeverCountedAsPublishingANewOne(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	ctx := context.Background()

	t.Run("two pods put the same key back", func(t *testing.T) {
		m := redisAt(t, now)
		a, b := pod(t, m, wrapProd, &now), pod(t, m, wrapProd, &now)
		id := a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
		if b.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA") != id {
			t.Fatal("setup: the pods should share one key")
		}
		m.FlushAll()
		// The race: b reads nothing, then a's SET lands before b's SET NX, which Redis refuses;
		// b reads its own key back.
		hookBoth(b, beforeFirstSet{fn: func() { a.reconcile(ctx) }, done: new(bool)})
		republished, published := count("republished"), count("published")
		b.reconcile(ctx)
		if got := count("republished") - republished; got != 1 {
			t.Errorf("republished +%v, want 1 (the pod whose SET landed)", got)
		}
		if got := count("published") - published; got != 0 {
			t.Errorf("published +%v, want 0: no key minted while Redis was down reached it", got)
		}
		if got := testutil.ToFloat64(metrics.IdentityDayKeysUnpublished); got != 0 {
			t.Errorf("unpublished = %v, want 0: Redis holds the key both pods hold", got)
		}
	})

	t.Run("a refused SET, then one that lands", func(t *testing.T) {
		m := redisAt(t, now)
		a := pod(t, m, wrapProd, &now)
		refusing := false
		hookBoth(a, refuseWritesWhile{on: &refusing})
		a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
		m.FlushAll()
		republished, published := count("republished"), count("published")
		refusing = true
		a.reconcile(ctx)
		refusing = false
		a.reconcile(ctx)
		if count("republished")-republished != 1 || count("published")-published != 0 {
			t.Fatalf("republished +%v, published +%v; want 1, 0", count("republished")-republished, count("published")-published)
		}
	})
}

// beforeFirstSet runs fn just before the first SET it sees, once.
type beforeFirstSet struct {
	fn   func()
	done *bool
}

func (h beforeFirstSet) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h beforeFirstSet) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "set" && !*h.done {
			*h.done = true
			h.fn()
		}
		return next(ctx, cmd)
	}
}
func (h beforeFirstSet) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// refuseDeletes makes Redis refuse every DEL, as a read-only Redis does.
type refuseDeletes struct{}

func (refuseDeletes) DialHook(next redis.DialHook) redis.DialHook { return next }
func (refuseDeletes) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "del" {
			err := errors.New("READONLY You can't write against a read only replica.")
			cmd.SetErr(err)
			return err
		}
		return next(ctx, cmd)
	}
}
func (refuseDeletes) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// Redis holds a value this pod cannot open where its published key was, and refuses the DEL
// that would make room: Redis does not hold this pod's key, and the unpublished gauge says so
// for as long as that lasts.
func TestAnUnreadableValueThatCannotBeDeletedLeavesTheKeyUnpublished(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	m := redisAt(t, now)
	a := pod(t, m, wrapProd, &now)
	ctx := context.Background()
	a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
	a.reconcile(ctx)
	if got := testutil.ToFloat64(metrics.IdentityDayKeysUnpublished); got != 0 {
		t.Fatalf("setup: unpublished = %v, want 0", got)
	}
	if err := m.Set(a.name("site-1", now), "not a sealed value"); err != nil {
		t.Fatal(err)
	}
	hookBoth(a, refuseDeletes{})
	undecryptable := count("undecryptable")
	a.reconcile(ctx)
	if got := testutil.ToFloat64(metrics.IdentityDayKeysUnpublished); got != 1 {
		t.Fatalf("unpublished = %v while Redis holds a value this pod cannot open, want 1", got)
	}
	if count("undecryptable")-undecryptable != 1 {
		t.Fatal("the unreadable value was not counted")
	}
}

// raceWriter answers this pod's SET NX as if another writer had got there first, and leaves
// that writer's value in Redis: unreadable when the value is garbage.
type raceWriter struct {
	m     *miniredis.Miniredis
	value string
}

func (r raceWriter) DialHook(next redis.DialHook) redis.DialHook { return next }
func (r raceWriter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "set" {
			if key, ok := cmd.Args()[1].(string); ok {
				_ = r.m.Set(key, r.value)
			}
			cmd.SetErr(redis.Nil)
			return redis.Nil
		}
		return next(ctx, cmd)
	}
}
func (r raceWriter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// When this pod's SET NX is refused and what got there first cannot be opened, the loop says
// so (`undecryptable`) instead of moving on silently, and the key stays unpublished.
func TestARefusedOfferThatFindsAnUnreadableValueIsCounted(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	m := redisAt(t, now)
	a := pod(t, m, wrapProd, &now)
	ctx := context.Background()
	a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
	m.FlushAll()
	hookBoth(a, raceWriter{m: m, value: "not a sealed value"})
	undecryptable := count("undecryptable")
	a.reconcile(ctx)
	if count("undecryptable")-undecryptable != 1 {
		t.Fatalf("undecryptable +%v, want 1", count("undecryptable")-undecryptable)
	}
	if got := testutil.ToFloat64(metrics.IdentityDayKeysUnpublished); got != 1 {
		t.Fatalf("unpublished = %v, want 1", got)
	}
}

// slowRedis forwards to target and holds every reply for delay: a Redis that answers, slowly.
func slowRedis(t *testing.T, target string, delay time.Duration) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer client.Close()
				server, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer server.Close()
				go func() { _, _ = io.Copy(server, client) }()
				buf := make([]byte, 32<<10)
				for {
					n, err := server.Read(buf)
					if n > 0 {
						time.Sleep(delay)
						if _, werr := client.Write(buf[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return l.Addr().String()
}

// A Redis that answers in 600 ms: the first request of a site-day gives up at its 300 ms bound
// and fails open, and the loop, on its own 2 s client, still publishes the key, so the next
// pod adopts it. On the request path's client the loop would fail the same way and the split
// would last until Redis was fast again (review 25-10-2026, RC-2).
func TestTheLoopRepairsWhatASlowRedisMadeARequestFailOpen(t *testing.T) {
	now := time.Date(2026, time.November, 3, 9, 0, 0, 0, time.UTC)
	m := redisAt(t, now)
	rdb := redis.NewClient(&redis.Options{Addr: slowRedis(t, m.Addr(), 600*time.Millisecond)})
	t.Cleanup(func() { _ = rdb.Close() })
	a := New(rdb, []byte(wrapProd))
	a.now = func() time.Time { return now }
	ctx := context.Background()
	failopen, published := count("failopen"), count("published")

	id := a.Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA")
	if count("failopen")-failopen != 1 {
		t.Fatalf("failopen +%v: the first request should have given up on a 600 ms Redis", count("failopen")-failopen)
	}
	a.reconcile(ctx)
	if count("published")-published != 1 {
		t.Fatalf("published +%v: the loop should have shared the key on its 2 s client", count("published")-published)
	}
	if pod(t, m, wrapProd, &now).Hash(ctx, "site-1", now, "example.com", "203.0.113.9", "UA") != id {
		t.Fatal("a pod starting afterwards did not adopt the published key")
	}
}
