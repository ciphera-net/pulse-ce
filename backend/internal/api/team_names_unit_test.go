//go:build !community

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/identity"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/teamnames"
)

// The team-names pieces that need no database: the per-person write limits, the refusal to mount the routes
// without what checks a key's proof, and the first key's proof (design §17.6). The proof tests run the key
// routes over an in-memory key store, with ciphera-id's consume route and identity read faked over HTTP
// (fakeReauthID, fakeIdentityRead in team_names_test.go), so what POST /me/team-key asks ciphera-id, and in
// which order, is checked on its own. The same routes against real Postgres are in team_names_test.go.

// One bucket per person, shared by every route given it: five key writes a minute between POST and PUT,
// the sixth answered 429 with Retry-After, and another person unaffected.
func TestPerPersonTeamNamesLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", c.GetHeader("X-Test-User")); c.Next() })
	limit := teamNamesLimit(rdb, "key", teamKeyRateLimit)
	ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	r.POST("/team-key", limit, ok)
	r.PUT("/team-key", limit, ok)

	call := func(method, user string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/team-key", nil)
		req.Header.Set("X-Test-User", user)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	a, b := uuid.NewString(), uuid.NewString()
	for i := 0; i < teamKeyRateLimit; i++ {
		method := http.MethodPost
		if i%2 == 1 {
			method = http.MethodPut
		}
		if w := call(method, a); w.Code != http.StatusNoContent {
			t.Fatalf("write %d of %d: %d", i+1, teamKeyRateLimit, w.Code)
		}
	}
	if w := call(http.MethodPut, a); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "60" {
		t.Errorf("write %d: %d, Retry-After %q; want 429 after 60 s", teamKeyRateLimit+1, w.Code, w.Header().Get("Retry-After"))
	}
	if w := call(http.MethodPost, b); w.Code != http.StatusNoContent {
		t.Errorf("another person's first write: %d, want it unaffected", w.Code)
	}
}

// Without REAUTH_CONSUME_PULSE_SECRET no key could ever be published, so the routes refuse to start.
func TestMountTeamNamesRefusesAnUnconfiguredConsumer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	defer func() {
		if recover() == nil {
			t.Fatal("MountTeamNames mounted the routes with no re-auth consume key")
		}
	}()
	r := gin.New()
	MountTeamNames(r.Group("/api/v1/me"), r.Group("/api/v1/organizations"), nil, &TeamNamesRoutes{
		DB: (*database.Client)(nil), Reauth: identity.NewReauthConsumer("http://id-backend", ""),
	})
}

// Without the identity read, a first key sent without a token could not be judged, so the routes refuse to start.
func TestMountTeamNamesRefusesNoIdentityRead(t *testing.T) {
	gin.SetMode(gin.TestMode)
	defer func() {
		if recover() == nil {
			t.Fatal("MountTeamNames mounted the routes with no identity read")
		}
	}()
	r := gin.New()
	MountTeamNames(r.Group("/api/v1/me"), r.Group("/api/v1/organizations"), nil, &TeamNamesRoutes{
		DB: &memTeamKeys{}, Reauth: identity.NewReauthConsumer("http://id-backend", fakeReauthIDKey),
	})
}

// memTeamKeys is the key half of the team-names store, in memory. The rest of the store is the nil interface
// embedded here: a route that reaches it panics, which fails the test.
type memTeamKeys struct {
	teamNamesStore
	mu   sync.Mutex
	keys map[string]database.TeamIdentityKey
}

func (s *memTeamKeys) GetTeamIdentityKey(_ context.Context, userID string) (*database.TeamIdentityKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k, ok := s.keys[userID]; ok {
		return &k, nil
	}
	return nil, nil
}

func (s *memTeamKeys) TeamPublicKeyTaken(_ context.Context, publicKey []byte, userID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, k := range s.keys {
		if id != userID && bytes.Equal(k.PublicKey, publicKey) {
			return true, nil
		}
	}
	return false, nil
}

func (s *memTeamKeys) InsertTeamIdentityKey(_ context.Context, userID string, publicKey, keyID, sealedPrivateKey []byte) (*database.TeamIdentityKey, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k, ok := s.keys[userID]; ok {
		return &k, false, nil
	}
	k := database.TeamIdentityKey{UserID: userID, PublicKey: publicKey, KeyID: keyID, SealedPrivateKey: sealedPrivateKey, CreatedAt: time.Now()}
	s.keys[userID] = k
	return &k, true, nil
}

func (s *memTeamKeys) ResetTeamIdentityKey(_ context.Context, userID string, publicKey, keyID, sealedPrivateKey []byte) (*database.TeamIdentityKey, database.TeamNamesErasure, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed database.TeamNamesErasure
	if _, ok := s.keys[userID]; ok {
		removed.Keys = 1
	}
	k := database.TeamIdentityKey{UserID: userID, PublicKey: publicKey, KeyID: keyID, SealedPrivateKey: sealedPrivateKey, CreatedAt: time.Now()}
	s.keys[userID] = k
	return &k, removed, nil
}

// storedKey is the public key stored for the person, or nil when they have none.
func (s *memTeamKeys) storedKey(userID string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k, ok := s.keys[userID]; ok {
		return k.PublicKey
	}
	return nil
}

// keyRoutes is the team-names routes mounted as cmd/server mounts them, over memTeamKeys; the caller is the
// X-Test-User header.
type keyRoutes struct {
	t      *testing.T
	store  *memTeamKeys
	reauth *fakeReauthID
	idRead *fakeIdentityRead
	r      *gin.Engine
}

func newKeyRoutes(t *testing.T) *keyRoutes {
	gin.SetMode(gin.TestMode)
	k := &keyRoutes{
		t:      t,
		store:  &memTeamKeys{keys: map[string]database.TeamIdentityKey{}},
		reauth: newFakeReauthID(t),
		idRead: newFakeIdentityRead(t),
		r:      gin.New(),
	}
	who := func(c *gin.Context) {
		if u := c.GetHeader("X-Test-User"); u != "" {
			c.Set("userID", u)
		}
		c.Next()
	}
	MountTeamNames(k.r.Group("/api/v1/me", who), k.r.Group("/api/v1/organizations", who), nil, &TeamNamesRoutes{
		DB:       k.store,
		Reauth:   identity.NewReauthConsumer(k.reauth.srv.URL, fakeReauthIDKey),
		Identity: identity.New(k.idRead.srv.URL, fakeIdentityReadKey),
	})
	return k
}

// keyPerson is a person as their browser holds them: a key pair from crypto/ecdh and the identity envelope.
func keyPerson(t *testing.T) *tnPerson {
	t.Helper()
	key, pub := newTNKey(t)
	tag := randomBytes(t, teamnames.TagSecretLen)
	u := uuid.New()
	return &tnPerson{id: u.String(), uid: u, key: key, pub: pub, keyID: teamnames.KeyID(pub), tagSecret: tag, envelope: tnEnvelope(t, key, tag)}
}

// keyRoute sends method /api/v1/me/team-key as p, with p's key and the token, under ctx.
func (k *keyRoutes) keyRoute(ctx context.Context, method string, p *tnPerson, token string) *httptest.ResponseRecorder {
	k.t.Helper()
	body, err := json.Marshal(map[string]any{"reauth_token": token, "public_key": p.pub, "sealed_private_key": p.envelope})
	if err != nil {
		k.t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, method, "/api/v1/me/team-key", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", p.id)
	w := httptest.NewRecorder()
	k.r.ServeHTTP(w, req)
	return w
}

// firstKeyAs is POST /api/v1/me/team-key as p.
func (k *keyRoutes) firstKeyAs(p *tnPerson, token string) *httptest.ResponseRecorder {
	k.t.Helper()
	return k.keyRoute(context.Background(), http.MethodPost, p, token)
}

func teamNamesOutcome(outcome string) float64 {
	return testutil.ToFloat64(metrics.TeamNamesWritesTotal.WithLabelValues(outcome))
}

// A first key with a token is stored once ciphera-id has spent that token for purpose tkp and the caller. The
// identity read is not asked: the token is the proof.
func TestPublishTeamKeySpendsAProofTokenForTheCaller(t *testing.T) {
	k := newKeyRoutes(t)
	p := keyPerson(t)
	k.idRead.register(p.id)
	token := k.reauth.mintProof(p.id)

	w := k.firstKeyAs(p, token)
	if w.Code != http.StatusCreated || !bytes.Equal(k.store.storedKey(p.id), p.pub) {
		t.Fatalf("first key with a proof token: %d %s, stored %x; want 201 and the key", w.Code, w.Body.String(), k.store.storedKey(p.id))
	}
	req, ok := k.reauth.lastRequest()
	if !ok || k.reauth.callCount() != 1 || req.token != token || req.purpose != "tkp" || req.userID != p.id {
		t.Errorf("%d consume requests, the last %+v; want one, for the token, purpose tkp and the caller", k.reauth.callCount(), req)
	}
	if k.reauth.live(token) {
		t.Error("the proof token is still live after the key was stored")
	}
	if n := k.idRead.callCount(); n != 0 {
		t.Errorf("a first key with a token asked the identity read %d times, want 0", n)
	}
}

// A token ciphera-id will not spend for this person and purpose tkp is 401 reauth_required and writes nothing: a
// spent one, a reset's (tmk), another person's. A blank or over-long token is refused the same way without a call.
// None of them asks the identity read: a request that carries a token is judged by the token alone.
func TestPublishTeamKeyRefusesATokenThatIsNotALiveProof(t *testing.T) {
	k := newKeyRoutes(t)
	p, other := keyPerson(t), keyPerson(t)
	k.idRead.register(p.id)
	spent := k.reauth.mintProof(p.id)
	k.reauth.spend(spent)
	before := teamNamesOutcome("reauth_required")

	for what, c := range map[string]struct {
		token string
		calls int // the consume requests it costs
	}{
		"a spent token":          {spent, 1},
		"a reset's token":        {k.reauth.mint(p.id), 1},
		"another person's token": {k.reauth.mintProof(other.id), 1},
		"a blank token":          {" \t ", 0},
		"a 257-character token":  {strings.Repeat("a", teamNamesMaxTokenLen+1), 0},
	} {
		calls := k.reauth.callCount()
		w := k.firstKeyAs(p, c.token)
		if w.Code != http.StatusUnauthorized || errorCode(t, w) != "reauth_required" {
			t.Errorf("%s: %d %s, want 401 reauth_required", what, w.Code, w.Body.String())
		}
		if n := k.reauth.callCount() - calls; n != c.calls {
			t.Errorf("%s: %d consume requests, want %d", what, n, c.calls)
		}
	}
	if k.store.storedKey(p.id) != nil {
		t.Error("a refused token stored a key")
	}
	if n := k.idRead.callCount(); n != 0 {
		t.Errorf("a first key with a token asked the identity read %d times, want 0", n)
	}
	if n := teamNamesOutcome("reauth_required") - before; n != 5 {
		t.Errorf("writes{outcome=reauth_required} rose by %v, want 5", n)
	}
}

// ciphera-id unable to spend a token (its token store down, or our key refused) is 503 unavailable, never the
// person's fault, and writes nothing.
func TestPublishTeamKeyAnswers503WhenTheTokenCannotBeSpent(t *testing.T) {
	k := newKeyRoutes(t)
	p := keyPerson(t)
	for what, state := range map[string][2]bool{"its token store down": {true, false}, "our key refused": {false, true}} {
		k.reauth.set(state[0], state[1])
		if w := k.firstKeyAs(p, k.reauth.mintProof(p.id)); w.Code != http.StatusServiceUnavailable || errorCode(t, w) != "unavailable" {
			t.Errorf("%s: %d %s, want 503 unavailable", what, w.Code, w.Body.String())
		}
	}
	if k.store.storedKey(p.id) != nil {
		t.Error("a token that could not be spent stored a key")
	}
}

// Without a token the identity read decides, asked about the caller. An account with a vault-proof key is 401
// reauth_required (its browser makes the proof) with no row and no token spent; one without publishes.
func TestPublishTeamKeyWithoutATokenAsksWhetherTheAccountHasAProofKey(t *testing.T) {
	k := newKeyRoutes(t)
	registered, unregistered := keyPerson(t), keyPerson(t)
	k.idRead.register(registered.id)

	w := k.firstKeyAs(registered, "")
	if w.Code != http.StatusUnauthorized || errorCode(t, w) != "reauth_required" || k.store.storedKey(registered.id) != nil {
		t.Errorf("no token, a proof key registered: %d %s, stored %x; want 401 reauth_required and no key", w.Code, w.Body.String(), k.store.storedKey(registered.id))
	}
	if who := k.idRead.askedAbout(); who != registered.id {
		t.Errorf("the identity read was asked about %q, want the caller", who)
	}
	if w := k.firstKeyAs(unregistered, ""); w.Code != http.StatusCreated || !bytes.Equal(k.store.storedKey(unregistered.id), unregistered.pub) {
		t.Errorf("no token, no proof key: %d %s; want 201 and the key stored", w.Code, w.Body.String())
	}
	if n := k.reauth.callCount(); n != 0 {
		t.Errorf("first keys without a token reached the token store %d times, want 0", n)
	}
	if n := k.idRead.callCount(); n != 2 {
		t.Errorf("the identity read was asked %d times for 2 first keys without a token, want 2", n)
	}
}

// The identity read failing, by a status, by a 200 without the flag (a wrong host or path, or a ciphera-id without
// the proof key) or by no answer in time, is 503 unavailable with no row and no token spent: a broken lookup is never
// taken as "no proof key".
func TestPublishTeamKeyWithoutATokenFailsClosedWhenTheIdentityReadFails(t *testing.T) {
	k := newKeyRoutes(t)
	p := keyPerson(t)
	before := teamNamesOutcome("error")
	for _, status := range []int{http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusNotFound, http.StatusUnauthorized} {
		k.idRead.answer(status, false, false)
		if w := k.firstKeyAs(p, ""); w.Code != http.StatusServiceUnavailable || errorCode(t, w) != "unavailable" {
			t.Errorf("the identity read answering %d: %d %s, want 503 unavailable", status, w.Code, w.Body.String())
		}
	}
	k.idRead.answer(0, true, false)
	if w := k.firstKeyAs(p, ""); w.Code != http.StatusServiceUnavailable || errorCode(t, w) != "unavailable" {
		t.Errorf("the identity read answering 200 without the flag: %d %s, want 503 unavailable", w.Code, w.Body.String())
	}
	// No answer at all: the request's deadline ends the call here, as the client's own 4 s timeout does in
	// production.
	k.idRead.answer(0, false, true)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if w := k.keyRoute(ctx, http.MethodPost, p, ""); w.Code != http.StatusServiceUnavailable || errorCode(t, w) != "unavailable" {
		t.Errorf("the identity read not answering: %d %s, want 503 unavailable", w.Code, w.Body.String())
	}
	if k.store.storedKey(p.id) != nil || k.reauth.callCount() != 0 {
		t.Error("a failed identity read stored a key or spent a token")
	}
	if n := teamNamesOutcome("error") - before; n != 6 {
		t.Errorf("writes{outcome=error} rose by %v, want 6", n)
	}
}

// A key that stands already is answered 200 with it before ciphera-id is asked anything: whatever the request
// carries, no token is spent and the identity read is not asked.
func TestPublishTeamKeyAnswersAStandingKeyBeforeAskingCipheraID(t *testing.T) {
	k := newKeyRoutes(t)
	p := keyPerson(t)
	if w := k.firstKeyAs(p, ""); w.Code != http.StatusCreated {
		t.Fatalf("first key: %d %s", w.Code, w.Body.String())
	}
	k.idRead.register(p.id)
	reads := k.idRead.callCount()
	second := *p
	second.key, second.pub = newTNKey(t)
	second.envelope = tnEnvelope(t, second.key, second.tagSecret)
	token := k.reauth.mintProof(p.id)
	for what, tok := range map[string]string{"no token": "", "a proof token": token, "an over-long token": strings.Repeat("a", 300)} {
		w := k.firstKeyAs(&second, tok)
		var got teamKeyResponse
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != http.StatusOK || !bytes.Equal(got.PublicKey, p.pub) {
			t.Errorf("another device's key, %s: %d, key %x; want 200 with the standing key", what, w.Code, got.PublicKey)
		}
	}
	if k.reauth.callCount() != 0 || !k.reauth.live(token) {
		t.Error("a POST over a standing key spent a token")
	}
	if n := k.idRead.callCount() - reads; n != 0 {
		t.Errorf("a POST over a standing key asked the identity read %d times", n)
	}
}

// A public key someone else holds is 409 key_in_use before ciphera-id is asked anything: a token sent with it is
// left live, and without one the identity read is not asked.
func TestPublishTeamKeyRefusesSomeoneElsesKeyBeforeSpendingTheToken(t *testing.T) {
	k := newKeyRoutes(t)
	p, q := keyPerson(t), keyPerson(t)
	if w := k.firstKeyAs(p, ""); w.Code != http.StatusCreated {
		t.Fatalf("p's first key: %d %s", w.Code, w.Body.String())
	}
	k.idRead.register(q.id)
	reads := k.idRead.callCount()
	copycat := *q
	copycat.pub = p.pub
	token := k.reauth.mintProof(q.id)
	for _, tok := range []string{token, ""} {
		if w := k.firstKeyAs(&copycat, tok); w.Code != http.StatusConflict || errorCode(t, w) != "key_in_use" {
			t.Errorf("someone else's public key (token %t): %d %s, want 409 key_in_use", tok != "", w.Code, w.Body.String())
		}
	}
	if k.reauth.callCount() != 0 || !k.reauth.live(token) {
		t.Error("the token was spent on a key that could not be stored")
	}
	if n := k.idRead.callCount() - reads; n != 0 {
		t.Errorf("a key that could not be stored asked the identity read %d times", n)
	}
	if k.store.storedKey(q.id) != nil {
		t.Error("q holds a key")
	}
}

// The reset spends a tmk token, the password's: a tkp token does not reset a key, and a reset asks the identity
// read nothing.
func TestResetTeamKeyStillSpendsAPasswordToken(t *testing.T) {
	k := newKeyRoutes(t)
	p := keyPerson(t)
	if w := k.firstKeyAs(p, ""); w.Code != http.StatusCreated {
		t.Fatalf("first key: %d %s", w.Code, w.Body.String())
	}
	reads := k.idRead.callCount()
	fresh := *p
	fresh.key, fresh.pub = newTNKey(t)
	fresh.keyID, fresh.envelope = teamnames.KeyID(fresh.pub), tnEnvelope(t, fresh.key, p.tagSecret)

	proof := k.reauth.mintProof(p.id)
	if w := k.keyRoute(context.Background(), http.MethodPut, &fresh, proof); w.Code != http.StatusUnauthorized || !bytes.Equal(k.store.storedKey(p.id), p.pub) {
		t.Errorf("a reset with a proof token: %d %s; want 401 and the old key kept", w.Code, w.Body.String())
	}
	if req, ok := k.reauth.lastRequest(); !ok || req.purpose != "tmk" {
		t.Errorf("the reset sent %+v, want purpose tmk", req)
	}
	password := k.reauth.mint(p.id)
	if w := k.keyRoute(context.Background(), http.MethodPut, &fresh, password); w.Code != http.StatusOK || !bytes.Equal(k.store.storedKey(p.id), fresh.pub) {
		t.Errorf("a reset with a password token: %d %s; want 200 and the new key", w.Code, w.Body.String())
	}
	if req, ok := k.reauth.lastRequest(); !ok || req.token != password || req.purpose != "tmk" || req.userID != p.id {
		t.Errorf("the reset sent %+v, want the password token, purpose tmk and the caller", req)
	}
	if n := k.idRead.callCount() - reads; n != 0 {
		t.Errorf("a reset asked the identity read %d times", n)
	}
}
