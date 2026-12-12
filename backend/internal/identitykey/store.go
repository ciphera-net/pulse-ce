// Package identitykey holds the random keys that turn a visitor's IP address and
// browser string into the day's pseudonymous session id (PUL-37, 25-10-2026).
//
// ═══ WHAT IT REPLACES ═══
//
// Until the switch, every identity was an HMAC chain from a long-lived master secret
// (SEC-10's IDENTITY_HASH_SECRET since 1 October 2026, JWT_SECRET before). Whoever held
// the master could recompute any day's salt at any time, so an IP address and a browser
// string were enough to find a person's rows for as long as the master existed.
//
// Now each site has its own 32 random bytes for each of its days. A key is minted on the
// site's first request of its day, and Ciphera's services delete it five minutes after
// that day ends in the site's timezone, from every pod's memory and from Redis. Nothing
// derives it, and no copy is written anywhere else: Redis keeps no snapshot or log
// (`save ""`, no append-only file) and Redis tracing records no command arguments
// (cmd/server/main.go). Once a day's key is gone, Ciphera cannot recompute that day's ids.
//
// ⚠️ What remains is narrow, and stated so nobody widens it by accident: a SEALED value
// (below) opens under a key derived from HMAC_KEY, which lives as long as the environment.
// Anyone holding HMAC_KEY and a copy of a sealed value taken while its day was live (a
// packet capture inside the cluster, a MONITOR session) could still recover that day's
// key. Nothing in the estate keeps such a copy; a new one (span attributes, a Redis with
// persistence on, a log of command arguments) would break the sentence above.
// TestNoSpanCarriesTheSealedValue pins the tracing half. Redis's own slow log is not one:
// it keeps an argument's first 128 bytes only, and every sealed value starts with 128
// fixed bytes (sealPrefix), so a slow SET leaves those and nothing of the key
// (TestRedisSlowLogKeepsNoPartOfASealedKey). Nor is its crash report, which prints the
// executing command's arguments unless `hide-user-data-from-log yes` is set; the estate's
// Redis sets it (Infra, Kubernetes/workloads/redis/redis.yaml), and a Redis without it
// would break the sentence above on a crash during a day key's SET.
//
// ═══ WHY REDIS, AND WHY THE VALUE IS ENCRYPTED ═══
//
// pulse-backend runs two replicas behind one Service and a visitor's requests land on
// either, so keys minted per pod would give one visitor two ids. Redis is the meeting
// point (`SET NX`, the loser reads) and each pod keeps the keys it holds in memory: the
// hot path reads memory, and Redis is touched once per site-day per pod.
//
// That Redis is shared: production (DB 0), staging (DB 1) and id-backend use it as the
// same `default` user. So the stored value is AES-256-GCM under a wrap key derived from
// HMAC_KEY, which only this environment's pulse-backend holds, and the Redis key name
// carries the wrap key's fingerprint, so a pod holding another wrap key (another
// environment, or a rotated HMAC_KEY) never contends for the same name. The name is also
// the cipher's associated data, so one site-day's value cannot be replayed into another's.
// The wrap key comes from HKDF with HMAC_KEY as its input material, NOT as an HMAC key:
// HMAC_KEY also keys privacy.HashIdentifier (HMAC(HMAC_KEY, input)), so a derivation of
// the form HMAC(HMAC_KEY, label) would be one call away from any future code path that
// hashed a caller-chosen input and showed the result.
//
// This Redis is disposable by design (one replica, no persistence, restarted every few
// weeks when its certificate renews). Pod memory is the truth and Redis the meeting
// point: a key Redis lost is published again, unchanged, by the pods that hold it. When
// two pods hold different keys for one site-day (one minted while Redis was down or empty)
// both converge on the OLDER one, the key most of that day's rows were written under:
// every value carries the instant it was minted.
//
// ═══ FAILURE ═══
//
// No event is ever dropped for want of a key. When Redis is unreachable on a pod's first
// request of a site-day, the pod mints a key of its own (`failopen`), publishes it once
// Redis answers again, or switches to the one another pod published first (`conflict`).
// Until then that site-day's visitors may carry two ids, one per pod. Every outcome is
// counted on pulse_identity_daykey_total, and the bad ones are alerted on.
package identitykey

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

const (
	// KeyBytes is the size of one site-day key.
	KeyBytes = 32

	// Margin is how long a key outlives the end of its day. Pod clocks agree to
	// milliseconds (the skew gauge alerts at 5 s), and identities are computed when a
	// request arrives, never later, so five minutes covers a slow clock without
	// stretching "deleted when the day ends" into anything a reader would not recognise.
	Margin = 5 * time.Minute

	// FetchTimeout bounds the Redis round trips on a pod's first request of a site-day.
	// A request that loses it is still served, on a fail-open key. It is also the
	// request path's socket timeout (see New), because a context deadline does not reach
	// the socket on the estate's shared client. One stalled call costs about this; a slow
	// Redis on a new connection can cost two to four round trips of up to this each.
	FetchTimeout = 300 * time.Millisecond

	// LoopTimeout is the background loop's socket timeout (eviction, clock, reconcile):
	// longer than the request path's, so a slow Redis that makes first requests fail
	// open can still be repaired by the loop. Its contexts (5 s, 2 s) bound the retries.
	LoopTimeout = 2 * time.Second

	// ReconcileInterval is how often held keys are reconciled with Redis: the longest a
	// key Redis lost stays missing there, during which another pod could mint a second.
	ReconcileInterval = 20 * time.Second

	// EvictInterval is how often keys whose day has ended are dropped from memory, so a
	// key outlives its day by Margin plus at most this.
	EvictInterval = 10 * time.Second

	keyPrefix   = "pulse:idkey:v1:"
	wrapSalt    = "pulse/identity-daykey-wrap/v1"
	wrapInfo    = "aes-256-gcm"
	fpInfo      = "pulse/identity-daykey-fingerprint/v1"
	reconcileBy = 500          // GETs per pipeline in the reconcile loop
	sealedBytes = 8 + KeyBytes // big-endian mint instant (unix nanoseconds), then the key

	// slowLogArgBytes is how much of a string argument Redis keeps in its slow log:
	// SLOWLOG_ENTRY_MAX_STRING in slowlog.h, 128 in Redis 7.4 (production runs 7.4.11).
	slowLogArgBytes = 128
)

// sealPrefix is the first slowLogArgBytes of every sealed value, and fixed. A SET slower
// than slowlog-log-slower-than (10 ms on production) is kept in Redis's memory, arguments
// included, until 128 newer slow commands push it out, which can be long after the key it
// carried was deleted; an argument longer than slowLogArgBytes is kept as its first
// slowLogArgBytes and "... (N more bytes)". With these bytes in front, such an entry holds
// this constant and nothing of the nonce, the mint instant or the key.
var sealPrefix = func() []byte {
	p := make([]byte, slowLogArgBytes)
	copy(p, "pulse identity day key, sealed after byte 128")
	return p
}()

var errUndecryptable = errors.New("identity day key: stored value does not open under this wrap key")

type entry struct {
	key       []byte
	mintedAt  int64 // unix nanoseconds; the older of two keys for one site-day wins
	expiresAt time.Time
	// published: Redis is known to hold exactly this key now. False for a key minted while
	// Redis was unreachable, until the loop has offered it, and for a key Redis was seen to
	// lose, until it is back. It drives the unpublished gauge.
	published bool
	// shared: Redis has held exactly this key at some point. Never cleared. It decides the
	// label when a key reaches Redis: `republished` for one Redis had before, `published`
	// for one it never had (a fail-open key), and nothing when another pod put it back.
	shared bool
}

// older reports whether a (minted at am) should win over b (minted at bm). Ties, which
// only two pods minting in the same nanosecond produce, break on the key bytes so that
// every pod reaches the same answer.
func older(a []byte, am int64, b []byte, bm int64) bool {
	if am != bm {
		return am < bm
	}
	return bytes.Compare(a, b) < 0
}

// Store mints, shares and forgets site-day identity keys. Safe for concurrent use.
type Store struct {
	rdb  *redis.Client // the request path's client (FetchTimeout); nil: every key per-process
	loop *redis.Client // the background loop's client (LoopTimeout); nil with rdb
	aead cipher.AEAD
	fp   string
	now  func() time.Time

	mu   sync.RWMutex
	held map[string]*entry // Redis key name -> entry
	sf   singleflight.Group
}

// New returns a Store that meets other pods in rdb and wraps keys under a key derived
// from wrapSecret (HMAC_KEY). rdb may be nil: every key is then per-process and counted
// `local`, which is right for a test and wrong anywhere with two replicas. An empty
// wrapSecret only happens in development (config.Load refuses to boot without HMAC_KEY
// anywhere else); a random per-process wrap key is used then.
//
// The store talks to Redis through rdb.WithTimeout(FetchTimeout), which shares rdb's
// pool: go-redis applies a context deadline to the pool wait and the dial but not to
// socket reads and writes unless ContextTimeoutEnabled is set, and the shared client does
// not set it, so a Redis that accepted the connection and never answered held a first
// request for the client's 3 s ReadTimeout despite the 300 ms context (measured
// 25-10-2026). ⚠️ go-redis (v9.18) clones a client WITHOUT its hooks: a hook added to rdb
// (tracing, a test's fault injector) does not apply to the store's calls, and they make no
// trace spans. Outcomes are counted on pulse_identity_daykey_total instead.
func New(rdb *redis.Client, wrapSecret []byte) *Store {
	if len(wrapSecret) == 0 {
		wrapSecret = randomKey()
		slog.Warn("identity day keys: HMAC_KEY is empty; wrapping under a random per-process key (development only)")
	}
	// The wrap key and its fingerprint are two outputs of one HKDF, each under its own
	// info string: the fingerprint is not computed WITH the wrap key, so the AES key is
	// used for nothing but AES.
	wrap, err := hkdf.Key(sha256.New, wrapSecret, []byte(wrapSalt), wrapInfo, 32)
	if err != nil {
		panic("identity day keys: " + err.Error()) // unreachable: 32 bytes is far inside HKDF's limit
	}
	var loop *redis.Client
	if rdb != nil {
		rdb, loop = rdb.WithTimeout(FetchTimeout), rdb.WithTimeout(LoopTimeout)
	}
	block, err := aes.NewCipher(wrap)
	if err != nil {
		panic("identity day keys: " + err.Error()) // unreachable: wrap is always 32 bytes
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic("identity day keys: " + err.Error()) // unreachable for AES
	}
	s := &Store{
		rdb:  rdb,
		loop: loop,
		aead: aead,
		fp:   Fingerprint(wrapSecret),
		now:  time.Now,
		held: map[string]*entry{},
	}
	store := "redis"
	if rdb == nil {
		store = "local"
	}
	zero(wrap)
	// The fingerprint names the wrap key without revealing it: two environments
	// logging the same one share a wrap key, which they must not, and two production
	// pods showing different ones never share a key (PulseIdentityDayKeyWrapKeysDiffer).
	slog.Info("identity day keys ready", "store", store, "wrap_fingerprint", s.fp)
	metrics.IdentityDayKeyStore.WithLabelValues(store, s.fp).Set(1)
	return s
}

// Fingerprint is the eight hex characters naming the wrap key New derives from wrapSecret
// (HMAC_KEY): what the boot log and pulse_identity_daykey_store print, and what prefixes the
// Redis key names. Exported so a test can tell which secret a running binary wraps under.
func Fingerprint(wrapSecret []byte) string {
	fp, err := hkdf.Key(sha256.New, wrapSecret, []byte(wrapSalt), fpInfo, 4)
	if err != nil {
		panic("identity day keys: " + err.Error()) // unreachable: 4 bytes is far inside HKDF's limit
	}
	return hex.EncodeToString(fp)
}

// Hash returns hex(HMAC-SHA256(key, fields))[:32] under siteID's key for the civil date
// of localNow, which must already be in the site's timezone. Every field is
// length-prefixed, so ("ab", "c") and ("a", "bc") cannot collide the way the old
// unseparated concatenation could. The key itself never leaves this package.
func (s *Store) Hash(ctx context.Context, siteID string, localNow time.Time, fields ...string) string {
	name := s.name(siteID, localNow)
	s.mu.RLock()
	if e, ok := s.held[name]; ok {
		sum := keyedHash(e.key, fields)
		s.mu.RUnlock()
		return sum
	}
	s.mu.RUnlock()
	return keyedHash(s.load(ctx, name, dayEnd(localNow)), fields)
}

// name is the Redis key for siteID's day containing localNow. The zone is part of it,
// so a site that changes timezone gets a new key at once (its identities re-mint at the
// edit, as they always have) and each key's expiry belongs to exactly one zone's day.
func (s *Store) name(siteID string, localNow time.Time) string {
	return keyPrefix + s.fp + ":" + siteID + ":" + localNow.Location().String() + ":" + localNow.Format("2006-01-02")
}

// dayEnd is when the day containing localNow ends in its own zone, plus Margin.
//
// ⚠️ Not simply the next day's 00:00. A zone that moves its clocks forward AT midnight
// has no 00:00 on that date, and time.Date may resolve the missing time to an instant
// still inside this day: for America/Havana on 8 March 2026 it answers 23:00 on the 7th,
// which would have expired a site's key an hour before its day ended. The day then ends
// where the offset it is in ends. TestDayEndAcrossMidnightDST checks every day of 2026 in
// the zones that do this.
func dayEnd(localNow time.Time) time.Time {
	y, m, d := localNow.Date()
	end := time.Date(y, m, d+1, 0, 0, 0, 0, localNow.Location())
	if ey, em, ed := end.Date(); ey == y && em == m && ed == d {
		if _, zoneEnd := end.ZoneBounds(); !zoneEnd.IsZero() {
			end = zoneEnd
		}
	}
	return end.Add(Margin)
}

// load returns name's key, fetching or minting it on a miss. Concurrent misses for one
// name on this pod share one Redis round trip.
func (s *Store) load(ctx context.Context, name string, expiresAt time.Time) []byte {
	v, _, _ := s.sf.Do(name, func() (any, error) {
		s.mu.RLock()
		if e, ok := s.held[name]; ok {
			k := clone(e.key)
			s.mu.RUnlock()
			return k, nil
		}
		s.mu.RUnlock()

		e := s.fetchOrCreate(ctx, name, expiresAt)
		s.mu.Lock()
		if prev, ok := s.held[name]; ok {
			zero(e.key)
			e = prev
		} else {
			s.held[name] = e
		}
		k := clone(e.key)
		s.mu.Unlock()
		s.setGauges()
		return k, nil
	})
	return v.([]byte)
}

// fetchOrCreate reads name's key from Redis, or mints one and offers it. It never fails:
// whatever goes wrong, the caller gets a key and the outcome is counted.
func (s *Store) fetchOrCreate(ctx context.Context, name string, expiresAt time.Time) *entry {
	if s.rdb == nil {
		metrics.IdentityDayKey.WithLabelValues("local").Inc()
		return &entry{key: randomKey(), mintedAt: s.now().UnixNano(), expiresAt: expiresAt}
	}
	// Detached from the request, because the key is shared with every request waiting on
	// this flight, and bounded, because a hung Redis must not hold a pageview.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), FetchTimeout)
	defer cancel()

	k, at, err := s.read(ctx, s.rdb, name)
	switch {
	case err == nil && k != nil:
		metrics.IdentityDayKey.WithLabelValues("adopted").Inc()
		return &entry{key: k, mintedAt: at, expiresAt: expiresAt, published: true, shared: true}
	case errors.Is(err, errUndecryptable):
		// Not ours to read, under our own fingerprint: corruption, in practice. Clear it
		// and take the ordinary path, which another pod doing the same converges on.
		metrics.IdentityDayKey.WithLabelValues("undecryptable").Inc()
		slog.Warn("identity day key: replacing a stored value this pod cannot open", "key", name)
		if err := s.rdb.Del(ctx, name).Err(); err != nil {
			return s.failOpen(name, expiresAt, err, randomKey(), s.now().UnixNano())
		}
	case err != nil:
		return s.failOpen(name, expiresAt, err, randomKey(), s.now().UnixNano())
	}

	mint, at := randomKey(), s.now().UnixNano()
	err = s.rdb.SetArgs(ctx, name, s.seal(name, mint, at), redis.SetArgs{Mode: "NX", ExpireAt: expiresAt}).Err()
	switch {
	case err == nil:
		metrics.IdentityDayKey.WithLabelValues("created").Inc()
		return &entry{key: mint, mintedAt: at, expiresAt: expiresAt, published: true, shared: true}
	case errors.Is(err, redis.Nil):
		// Another pod's SET won between our read and our write: take its key.
		zero(mint)
		k, at, err := s.read(ctx, s.rdb, name)
		if err == nil && k != nil {
			metrics.IdentityDayKey.WithLabelValues("adopted").Inc()
			return &entry{key: k, mintedAt: at, expiresAt: expiresAt, published: true, shared: true}
		}
		if err == nil {
			err = errors.New("key vanished between a refused SET NX and the read")
		}
		return s.failOpen(name, expiresAt, err, randomKey(), s.now().UnixNano())
	default:
		// The SET may have landed and only its reply been lost: keep the instant it
		// sealed, so this pod and Redis agree on the key's age if it did.
		return s.failOpen(name, expiresAt, err, mint, at)
	}
}

// failOpen serves key k, minted at mintedAt, until the loop can share it. A fresh key is
// the newest for its site-day, so it gives way to any key another pod already published.
func (s *Store) failOpen(name string, expiresAt time.Time, cause error, k []byte, mintedAt int64) *entry {
	metrics.IdentityDayKey.WithLabelValues("failopen").Inc()
	slog.Warn("identity day key: Redis unavailable, using a key of this pod's own until it can be shared",
		"key", name, "error", cause)
	return &entry{key: k, mintedAt: mintedAt, expiresAt: expiresAt}
}

// read returns name's key and the instant it was minted: (nil, 0, nil) when there is none.
// c is the request path's client or the loop's.
func (s *Store) read(ctx context.Context, c *redis.Client, name string) ([]byte, int64, error) {
	raw, err := c.Get(ctx, name).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	return s.open(name, raw)
}

// seal encrypts the mint instant and the key under the wrap key, bound to name, behind
// sealPrefix: sealPrefix, then the nonce, then the ciphertext and its tag.
func (s *Store) seal(name string, key []byte, mintedAt int64) []byte {
	plain := make([]byte, sealedBytes)
	binary.BigEndian.PutUint64(plain[:8], uint64(mintedAt))
	copy(plain[8:], key)
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic("identity day keys: no randomness: " + err.Error())
	}
	out := make([]byte, 0, len(sealPrefix)+len(nonce)+sealedBytes+s.aead.Overhead())
	out = append(append(out, sealPrefix...), nonce...)
	out = s.aead.Seal(out, nonce, plain, []byte(name))
	zero(plain)
	return out
}

func (s *Store) open(name string, raw []byte) ([]byte, int64, error) {
	n := s.aead.NonceSize()
	if len(raw) < len(sealPrefix)+n+s.aead.Overhead() || !bytes.Equal(raw[:len(sealPrefix)], sealPrefix) {
		return nil, 0, errUndecryptable
	}
	raw = raw[len(sealPrefix):]
	plain, err := s.aead.Open(nil, raw[:n], raw[n:], []byte(name))
	if err != nil || len(plain) != sealedBytes {
		return nil, 0, errUndecryptable
	}
	at := int64(binary.BigEndian.Uint64(plain[:8]))
	k := clone(plain[8:])
	zero(plain)
	return k, at, nil
}

// Run evicts keys whose day has ended every EvictInterval and, with Redis, reconciles the
// held keys every ReconcileInterval, until ctx ends. On the way out it wipes every key it
// holds: a pod that stops forgets them.
func (s *Store) Run(ctx context.Context) {
	slog.Info("identity day keys: eviction and reconcile loop running",
		"evict_every", EvictInterval, "reconcile_every", ReconcileInterval, "redis", s.rdb != nil)
	evict := time.NewTicker(EvictInterval)
	defer evict.Stop()
	reconcile := time.NewTicker(ReconcileInterval)
	defer reconcile.Stop()
	for {
		select {
		case <-ctx.Done():
			s.wipe()
			return
		case <-evict.C:
			s.evictExpired(ctx)
		case <-reconcile.C:
			if s.loop != nil {
				s.measureSkew(ctx)
				s.reconcile(ctx)
			}
		}
	}
}

// evictExpired zeroes and drops every key whose day ended more than Margin ago, and
// deletes it from Redis too rather than leaving that to Redis's own expiry, which by
// design reclaims expired keys lazily.
func (s *Store) evictExpired(ctx context.Context) {
	now := s.now()
	var gone []string
	s.mu.Lock()
	for name, e := range s.held {
		if !now.Before(e.expiresAt) {
			zero(e.key)
			delete(s.held, name)
			gone = append(gone, name)
		}
	}
	s.mu.Unlock()
	s.setGauges()
	if s.loop == nil || len(gone) == 0 {
		return
	}
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.loop.Del(dctx, gone...).Err(); err != nil {
		slog.Warn("identity day keys: deleting ended days from Redis failed; Redis's own expiry still removes them", "error", err)
	}
}

func (s *Store) measureSkew(ctx context.Context) {
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	t0 := s.now()
	redisNow, err := s.loop.Time(tctx).Result()
	t1 := s.now()
	if err != nil {
		return
	}
	metrics.IdentityDayKeyRedisClockSkew.Set(redisNow.Sub(t0.Add(t1.Sub(t0) / 2)).Seconds())
}

// reconcile makes Redis and this pod agree on every held key: a key Redis lost is
// offered again, a fail-open key is offered for the first time, and where Redis holds a
// different key the older of the two wins, on every pod.
func (s *Store) reconcile(ctx context.Context) {
	defer s.setGauges()
	s.mu.RLock()
	names := make([]string, 0, len(s.held))
	for name := range s.held {
		names = append(names, name)
	}
	s.mu.RUnlock()

	for len(names) > 0 {
		batch := names[:min(reconcileBy, len(names))]
		names = names[len(batch):]
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		cmds := make([]*redis.StringCmd, len(batch))
		_, err := s.loop.Pipelined(rctx, func(p redis.Pipeliner) error {
			for i, name := range batch {
				cmds[i] = p.Get(rctx, name)
			}
			return nil
		})
		if err != nil && !errors.Is(err, redis.Nil) {
			cancel()
			slog.Warn("identity day keys: reconcile read failed; retrying next round", "keys", len(batch), "error", err)
			return
		}
		failed := 0
		var lastErr error
		for i, name := range batch {
			raw, err := cmds[i].Bytes()
			switch {
			case errors.Is(err, redis.Nil):
				s.offer(rctx, name)
			case err != nil:
				failed, lastErr = failed+1, err
			default:
				k, at, err := s.open(name, raw)
				if err != nil {
					metrics.IdentityDayKey.WithLabelValues("undecryptable").Inc()
					slog.Warn("identity day key: replacing a stored value this pod cannot open", "key", name)
					// Redis does not hold this pod's key: unpublished until offer puts it
					// back, which a refused DEL prevents (and the gauge then says so).
					s.unpublish(name)
					if s.loop.Del(rctx, name).Err() == nil {
						s.offer(rctx, name)
					}
					continue
				}
				s.align(rctx, name, k, at)
			}
		}
		if failed > 0 {
			slog.Warn("identity day keys: reconcile reads failed; retrying next round", "keys", failed, "error", lastErr)
		}
		cancel()
	}
}

// offer stores this pod's key for name with SET NX; when another pod's SET got there
// first, the older of the two keys wins (align).
//
// Called when Redis has just been seen NOT to hold the key (a reconcile read found
// nothing, or a value this pod could not open was deleted), so the key is unpublished
// from here until a SET or align proves otherwise: a refused SET must leave the gauge up,
// whatever the key's history (a key published in the morning and lost in a Redis
// restart is as unshared as one that failed open).
func (s *Store) offer(ctx context.Context, name string) {
	s.mu.Lock()
	e, ok := s.held[name]
	if !ok {
		s.mu.Unlock()
		return
	}
	value, expiresAt, wasShared := s.seal(name, e.key, e.mintedAt), e.expiresAt, e.shared
	e.published = false
	s.mu.Unlock()

	err := s.loop.SetArgs(ctx, name, value, redis.SetArgs{Mode: "NX", ExpireAt: expiresAt}).Err()
	switch {
	case err == nil:
		s.mu.Lock()
		if e, ok := s.held[name]; ok {
			e.published, e.shared = true, true
		}
		s.mu.Unlock()
		if wasShared {
			metrics.IdentityDayKey.WithLabelValues("republished").Inc()
		} else {
			metrics.IdentityDayKey.WithLabelValues("published").Inc()
		}
	case errors.Is(err, redis.Nil):
		// Something got there first: another pod putting the same key back, or a key of
		// its own. Read it and settle (align), or say why not.
		k, at, rerr := s.read(ctx, s.loop, name)
		switch {
		case rerr == nil && k != nil:
			s.align(ctx, name, k, at)
		case errors.Is(rerr, errUndecryptable):
			metrics.IdentityDayKey.WithLabelValues("undecryptable").Inc()
			slog.Warn("identity day key: Redis refused this pod's key and holds a value it cannot open; retrying next round", "key", name)
		case rerr != nil:
			slog.Warn("identity day keys: Redis refused this pod's key and the read that followed failed; retrying next round", "key", name, "error", rerr)
		default:
			slog.Warn("identity day keys: Redis refused this pod's key, then held none; retrying next round", "key", name)
		}
	default:
		slog.Warn("identity day keys: offering a key to Redis failed; retrying next round", "key", name, "error", err)
	}
}

// unpublish marks name's key as not held by Redis, if this pod holds it.
func (s *Store) unpublish(name string) {
	s.mu.Lock()
	if e, ok := s.held[name]; ok {
		e.published = false
	}
	s.mu.Unlock()
}

// align settles a difference between this pod's key for name and Redis's (k, minted at
// at): the OLDER key wins, because most of the site-day's rows were written under it. A
// newer key in Redis (minted by a pod that found Redis empty after a restart, or by a
// pod that failed open) is overwritten with ours (`reasserted`), and every pod holding it
// switches at its next round; an older one is adopted (`conflict`).
func (s *Store) align(ctx context.Context, name string, k []byte, at int64) {
	s.mu.Lock()
	e, ok := s.held[name]
	if !ok {
		s.mu.Unlock()
		zero(k)
		return
	}
	if hmac.Equal(e.key, k) {
		if !e.published && !e.shared {
			// Our own SET of a key Redis never had landed, and its reply was lost.
			metrics.IdentityDayKey.WithLabelValues("published").Inc()
		}
		// Otherwise another pod put back a key Redis had held (both pods held it), which
		// counts nothing here: the pod that wrote it counted `republished`.
		e.published, e.shared = true, true
		s.mu.Unlock()
		zero(k)
		return
	}
	if older(e.key, e.mintedAt, k, at) {
		value, expiresAt := s.seal(name, e.key, e.mintedAt), e.expiresAt
		s.mu.Unlock()
		zero(k)
		if err := s.loop.SetArgs(ctx, name, value, redis.SetArgs{ExpireAt: expiresAt}).Err(); err != nil {
			// Redis holds another pod's newer key: until ours is back, this pod and that
			// one give a visitor different ids, which is what the gauge reports.
			s.mu.Lock()
			if e, ok := s.held[name]; ok {
				e.published = false
			}
			s.mu.Unlock()
			slog.Warn("identity day keys: restoring the older key to Redis failed; retrying next round", "key", name, "error", err)
			return
		}
		s.mu.Lock()
		if e, ok := s.held[name]; ok {
			e.published, e.shared = true, true
		}
		s.mu.Unlock()
		metrics.IdentityDayKey.WithLabelValues("reasserted").Inc()
		slog.Warn("identity day key: Redis held a newer key for a site-day; restored this pod's older one", "key", name)
		return
	}
	zero(e.key)
	e.key, e.mintedAt, e.published, e.shared = k, at, true, true
	s.mu.Unlock()
	metrics.IdentityDayKey.WithLabelValues("conflict").Inc()
	slog.Warn("identity day key: this pod held a newer key for a site-day and switched to Redis's older one", "key", name)
}

// setGauges publishes how many keys this pod holds, and how many of them Redis is not
// known to hold. The second is the one to watch: an unpublished key means this pod's
// visitors for that site-day may carry ids the other pod does not.
func (s *Store) setGauges() {
	s.mu.RLock()
	held, unpublished := len(s.held), 0
	for _, e := range s.held {
		if !e.published {
			unpublished++
		}
	}
	s.mu.RUnlock()
	metrics.IdentityDayKeysHeld.Set(float64(held))
	metrics.IdentityDayKeysUnpublished.Set(float64(unpublished))
}

func (s *Store) wipe() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, e := range s.held {
		zero(e.key)
		delete(s.held, name)
	}
	metrics.IdentityDayKeysHeld.Set(0)
	metrics.IdentityDayKeysUnpublished.Set(0)
}

func keyedHash(key []byte, fields []string) string {
	mac := hmac.New(sha256.New, key)
	var n [4]byte
	for _, f := range fields {
		binary.BigEndian.PutUint32(n[:], uint32(len(f)))
		mac.Write(n[:])
		mac.Write([]byte(f))
	}
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

func randomKey() []byte {
	k := make([]byte, KeyBytes)
	if _, err := rand.Read(k); err != nil {
		panic("identity day keys: no randomness: " + err.Error())
	}
	return k
}

func clone(b []byte) []byte { return append([]byte(nil), b...) }

// zero overwrites a key before it is dropped. Best effort: the garbage collector may
// already have copied it, and HMAC keeps derived pads, but nothing this package holds
// outlives its day in a readable slice.
func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
