//go:build !community

package api

// End-to-end encrypted team names, the routes against a real Postgres: migration 260's foreign keys,
// triggers and cascades ARE the behaviour under test, so none of this is reproducible against a mock.
// DB-backed; self-skips without TEST_DATABASE_URL. Selected in CI by
// ci/selectors/test/integration/internal/api/team-names.txt. The rows are real: keys from crypto/ecdh,
// envelopes and sealed names from internal/teamnames, so every row a test stores is one a browser could.

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/identity"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/teamnames"
)

// fakeReauthID is ciphera-id's POST /internal/reauth/v1/consume as its docs/API.md states it, over HTTP, so the
// routes run the real identity.ReauthConsumer against the exact answers: 401 without our key, 400 for a
// malformed request or a purpose the route does not spend (tmk and tkp are the ones it does; nothing spent),
// 503 while the token store cannot be asked, 403 for any token that is not live for this person and this
// purpose (and a token that reached the store is spent either way), and 200 {} when it is spent.
type fakeReauthID struct {
	mu        sync.Mutex
	srv       *httptest.Server
	tokens    map[string]fakeReauthGrant // live tokens
	requests  []fakeConsumeRequest       // requests that reached the token store, in order
	storeDown bool
	keyMoved  bool // ciphera-id's copy of our key changed: every request answers 401
}

// fakeReauthGrant is what a token was minted for: one person, one purpose.
type fakeReauthGrant struct{ userID, purpose string }

// fakeConsumeRequest is one request as the token store saw it.
type fakeConsumeRequest struct{ token, purpose, userID string }

const fakeReauthIDKey = "reauth-consume-key-for-tests-only-0123456789"

func newFakeReauthID(t *testing.T) *fakeReauthID {
	f := &fakeReauthID{tokens: map[string]fakeReauthGrant{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeReauthID) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method != http.MethodPost || r.URL.Path != "/internal/reauth/v1/consume" {
		http.NotFound(w, r)
		return
	}
	if f.keyMoved || r.Header.Get("X-Internal-Secret") != fakeReauthIDKey {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}
	var req struct {
		Token   string `json:"token"`
		Purpose string `json:"purpose"`
		UserID  string `json:"user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
		(req.Purpose != identity.ReauthPurposeTeamKey && req.Purpose != identity.ReauthPurposeTeamKeyProof) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if u, err := uuid.Parse(req.UserID); err != nil || u.String() != req.UserID {
		w.WriteHeader(http.StatusBadRequest) // not a canonical uuid
		return
	}
	f.requests = append(f.requests, fakeConsumeRequest{token: req.Token, purpose: req.Purpose, userID: req.UserID})
	if f.storeDown {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	grant, ok := f.tokens[req.Token]
	delete(f.tokens, req.Token)
	if !ok || grant.userID != req.UserID || grant.purpose != req.Purpose {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"re-authentication token refused"}`))
		return
	}
	_, _ = w.Write([]byte(`{}`))
}

// mint is a token from the person's password ceremony, purpose tmk: the reset's proof.
func (f *fakeReauthID) mint(userID string) string {
	return f.mintFor(userID, identity.ReauthPurposeTeamKey)
}

// mintProof is a token from the person's vault-proof signature, purpose tkp: a first key's proof.
func (f *fakeReauthID) mintProof(userID string) string {
	return f.mintFor(userID, identity.ReauthPurposeTeamKeyProof)
}

func (f *fakeReauthID) mintFor(userID, purpose string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")[:43]
	f.tokens[tok] = fakeReauthGrant{userID: userID, purpose: purpose}
	return tok
}

// spend is the token spent elsewhere first (the person's other tab, a replay).
func (f *fakeReauthID) spend(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.tokens, token)
}

func (f *fakeReauthID) set(storeDown, keyMoved bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.storeDown, f.keyMoved = storeDown, keyMoved
}

func (f *fakeReauthID) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// lastRequest is the newest request that reached the token store; ok is false when none did.
func (f *fakeReauthID) lastRequest() (req fakeConsumeRequest, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		return req, false
	}
	return f.requests[len(f.requests)-1], true
}

func (f *fakeReauthID) live(token string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.tokens[token]
	return ok
}

// fakeIdentityRead is ciphera-id's GET /internal/identity-read/v1/users/:id as its handler answers it, over HTTP,
// so the routes run the real identity.Client: 401 without our read key, and 200 with vault_proof_registered for
// the person (true once register has been called for them). Told to, it answers with another status, leaves the
// field out (as a wrong host, or a ciphera-id without the proof key, would), or answers nothing until its caller
// gives up.
type fakeIdentityRead struct {
	mu         sync.Mutex
	srv        *httptest.Server
	registered map[string]bool // people with a vault-proof key
	asked      []string        // the user ids asked about, in order
	status     int             // when set, every request is answered with this status and no flag
	noField    bool
	hang       bool
	stop       chan struct{} // closed at cleanup: a hanging answer ends before the server closes
}

const fakeIdentityReadKey = "identity-read-key-for-tests-only-0123456789"

func newFakeIdentityRead(t *testing.T) *fakeIdentityRead {
	f := &fakeIdentityRead{registered: map[string]bool{}, stop: make(chan struct{})}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	t.Cleanup(func() { close(f.stop) }) // runs first: cleanups run last-registered first
	return f
}

func (f *fakeIdentityRead) serve(w http.ResponseWriter, r *http.Request) {
	userID, found := strings.CutPrefix(r.URL.Path, "/internal/identity-read/v1/users/")
	if r.Method != http.MethodGet || !found || strings.Contains(userID, "/") {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("X-Internal-Secret") != fakeIdentityReadKey {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}
	f.mu.Lock()
	f.asked = append(f.asked, userID)
	status, noField, hang, registered := f.status, f.noField, f.hang, f.registered[userID]
	f.mu.Unlock()
	switch {
	case hang:
		select {
		case <-r.Context().Done(): // the caller gave up
		case <-f.stop:
		}
	case status != 0:
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"could not look up the account"}`))
	case noField:
		_, _ = w.Write([]byte(`{}`))
	default:
		_ = json.NewEncoder(w).Encode(map[string]bool{"vault_proof_registered": registered})
	}
}

// register gives the person a vault-proof key, as their first credential ceremony after ciphera-id's deploy does.
func (f *fakeIdentityRead) register(userID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registered[userID] = true
}

// answer sets how every later request is answered: status 0 is the flag, noField leaves it out, hang answers
// nothing.
func (f *fakeIdentityRead) answer(status int, noField, hang bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.noField, f.hang = status, noField, hang
}

func (f *fakeIdentityRead) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.asked)
}

// askedAbout is the user id of the newest request; empty when none came.
func (f *fakeIdentityRead) askedAbout() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.asked) == 0 {
		return ""
	}
	return f.asked[len(f.asked)-1]
}

// tnPerson is a person as their browser would hold them: a key pair from crypto/ecdh, a tag secret and the
// identity envelope sealed under a vault key.
type tnPerson struct {
	id        string
	uid       uuid.UUID
	key       *ecdh.PrivateKey
	pub       []byte
	keyID     []byte
	tagSecret []byte
	envelope  []byte
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func newTNKey(t *testing.T) (*ecdh.PrivateKey, []byte) {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k, k.PublicKey().Bytes()
}

func tnEnvelope(t *testing.T, key *ecdh.PrivateKey, tagSecret []byte) []byte {
	t.Helper()
	pt, err := teamnames.IdentityPlaintext(key.Bytes(), key.PublicKey().Bytes(), tagSecret)
	if err != nil {
		t.Fatal(err)
	}
	env, err := teamnames.SealEnvelope(randomBytes(t, 32), teamnames.IdentityContext, pt)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func (h *tnHarness) person() *tnPerson {
	h.t.Helper()
	key, pub := newTNKey(h.t)
	tag := randomBytes(h.t, teamnames.TagSecretLen)
	u := uuid.New()
	p := &tnPerson{id: u.String(), uid: u, key: key, pub: pub, keyID: teamnames.KeyID(pub), tagSecret: tag, envelope: tnEnvelope(h.t, key, tag)}
	h.t.Cleanup(func() {
		_, _ = h.db.DB().Exec(`DELETE FROM team_identity_keys WHERE user_id = $1`, p.id)
		_, _ = h.db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, p.id)
	})
	return p
}

type tnHarness struct {
	t      *testing.T
	db     *database.Client
	reauth *fakeReauthID
	idRead *fakeIdentityRead
	r      *gin.Engine
}

// newTNHarness mounts the routes exactly as cmd/server does, on /api/v1/me and /api/v1/organizations, with
// ciphera-id's consume route and identity read faked. The caller is the X-Test-User header; X-Test-Active-Team
// stands for the team ResolveTeam would have left in the context, which these routes must ignore. Nobody has a
// vault-proof key until the test registers one (h.idRead.register).
func newTNHarness(t *testing.T) *tnHarness {
	db := dbtesting.OpenDB(t)
	h := &tnHarness{t: t, db: db, reauth: newFakeReauthID(t), idRead: newFakeIdentityRead(t)}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	who := func(c *gin.Context) {
		if u := c.GetHeader("X-Test-User"); u != "" {
			c.Set("userID", u)
		}
		if team := c.GetHeader("X-Test-Active-Team"); team != "" {
			c.Set("organizationID", team)
		}
		c.Next()
	}
	MountTeamNames(r.Group("/api/v1/me", who), r.Group("/api/v1/organizations", who), nil, &TeamNamesRoutes{
		DB:       db,
		Reauth:   identity.NewReauthConsumer(h.reauth.srv.URL, fakeReauthIDKey),
		Identity: identity.New(h.idRead.srv.URL, fakeIdentityReadKey),
	})
	h.r = r
	return h
}

func (h *tnHarness) do(method, path string, p *tnPerson, body any, headers ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	var reader *bytes.Reader
	switch b := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case string:
		reader = bytes.NewReader([]byte(b))
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			h.t.Fatalf("marshal: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	if p != nil {
		req.Header.Set("X-Test-User", p.id)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.r.ServeHTTP(w, req)
	return w
}

// team seeds a team, its owner and its members.
func (h *tnHarness) team(owner *tnPerson, members ...*tnPerson) string {
	h.t.Helper()
	org := dbtesting.SeedOrg(h.t, h.db)
	dbtesting.SeedOrgMemberAs(h.t, h.db, org, owner.id, "owner")
	for _, m := range members {
		dbtesting.SeedOrgMemberAs(h.t, h.db, org, m.id, "member")
	}
	return org
}

func (h *tnHarness) keyBody(p *tnPerson, token string) map[string]any {
	return map[string]any{"reauth_token": token, "public_key": p.pub, "sealed_private_key": p.envelope}
}

// publish creates the person's first key without a token, as the browser of an account with no vault-proof key
// does.
func (h *tnHarness) publish(ps ...*tnPerson) {
	h.t.Helper()
	for _, p := range ps {
		if w := h.do(http.MethodPost, "/api/v1/me/team-key", p, h.keyBody(p, "")); w.Code != http.StatusCreated {
			h.t.Fatalf("publish %s: %d %s", p.id, w.Code, w.Body.String())
		}
	}
}

// entry is a row a browser of sender would write for recipient in org: really sealed, really tagged.
func (h *tnHarness) entry(org string, sender, recipient *tnPerson, name string) map[string]any {
	h.t.Helper()
	team := uuid.MustParse(org)
	sealed, err := teamnames.SealName(team, sender.uid, recipient.uid, recipient.key.PublicKey(), sender.key, name)
	if err != nil {
		h.t.Fatal(err)
	}
	tag, err := teamnames.NameTag(sender.tagSecret, name, team, recipient.keyID, teamnames.SealedHash(sealed))
	if err != nil {
		h.t.Fatal(err)
	}
	return map[string]any{
		"recipient_id":     recipient.id,
		"recipient_key_id": recipient.keyID,
		"sender_key_id":    sender.keyID,
		"name_tag":         tag,
		"sealed":           sealed,
	}
}

func (h *tnHarness) put(org string, sender *tnPerson, entries ...map[string]any) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.do(http.MethodPut, "/api/v1/organizations/"+org+"/team-names", sender, map[string]any{"entries": entries})
}

func (h *tnHarness) mustPut(org string, sender *tnPerson, entries ...map[string]any) {
	h.t.Helper()
	if w := h.put(org, sender, entries...); w.Code != http.StatusNoContent {
		h.t.Fatalf("put as %s: %d %s", sender.id, w.Code, w.Body.String())
	}
}

// rowState is what the database holds for one (team, sender, recipient): absent, current, or kept.
func (h *tnHarness) rowState(org string, sender, recipient *tnPerson) string {
	h.t.Helper()
	var left sql.NullTime
	err := h.db.DB().QueryRow(`SELECT sender_left_at FROM team_sealed_names
		WHERE organization_id = $1 AND sender_id = $2 AND recipient_id = $3`, org, sender.id, recipient.id).Scan(&left)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "absent"
	case err != nil:
		h.t.Fatalf("row state: %v", err)
	case left.Valid:
		return "kept"
	}
	return "current"
}

func (h *tnHarness) count(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.db.DB().QueryRow(query, args...).Scan(&n); err != nil {
		h.t.Fatalf("count: %v", err)
	}
	return n
}

type tnDirectory struct {
	Keys []struct {
		UserID    string `json:"user_id"`
		PublicKey []byte `json:"public_key"`
	} `json:"keys"`
	ForMe []struct {
		SenderID       string `json:"sender_id"`
		SenderKeyID    []byte `json:"sender_key_id"`
		RecipientKeyID []byte `json:"recipient_key_id"`
		Sealed         []byte `json:"sealed"`
	} `json:"for_me"`
	Mine []struct {
		RecipientID    string `json:"recipient_id"`
		RecipientKeyID []byte `json:"recipient_key_id"`
		NameTag        []byte `json:"name_tag"`
		SealedHash     []byte `json:"sealed_hash"`
	} `json:"mine"`
}

func (h *tnHarness) directory(org string, p *tnPerson) tnDirectory {
	h.t.Helper()
	w := h.do(http.MethodGet, "/api/v1/organizations/"+org+"/team-names", p, nil)
	if w.Code != http.StatusOK {
		h.t.Fatalf("directory as %s: %d %s", p.id, w.Code, w.Body.String())
	}
	assertNoStore(h.t, w)
	var d tnDirectory
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
		h.t.Fatalf("directory: %v", err)
	}
	return d
}

func (d tnDirectory) keyOf(userID string) []byte {
	for _, k := range d.Keys {
		if k.UserID == userID {
			return k.PublicKey
		}
	}
	return nil
}

func assertNoStore(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	cc := w.Header().Get("Cache-Control")
	for _, d := range strings.Split(cc, ",") {
		if strings.TrimSpace(d) == "no-store" {
			return
		}
	}
	t.Errorf("Cache-Control = %q, want no-store", cc)
}

func errorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return body.Error
}

// The team routes take the team from the PATH, whatever team the request is otherwise acting in, and check
// membership of it as the members route does: a member is answered for the path's team, and a non-member gets
// the members route's 404 and writes nothing.
func TestTeamNamesTeamRoutesCheckMembershipOfThePathsTeam(t *testing.T) {
	h := newTNHarness(t)
	p, q, outsider := h.person(), h.person(), h.person()
	team, other := h.team(p, q), h.team(p)
	own := h.team(outsider) // the team the outsider's requests act in
	h.publish(p, q)

	if w := h.do(http.MethodGet, "/api/v1/organizations/"+other+"/team-names", p, nil, "X-Test-Active-Team", team); w.Code != http.StatusOK {
		t.Errorf("GET on the member's other team, active team the first: %d %s", w.Code, w.Body.String())
	}
	w := h.do(http.MethodPut, "/api/v1/organizations/"+team+"/team-names", p, map[string]any{"entries": []any{h.entry(team, p, q, "Ada")}},
		"X-Test-Active-Team", other)
	if w.Code != http.StatusNoContent || h.rowState(team, p, q) != "current" {
		t.Errorf("PUT on the path's team, active team another: %d %s, row %s; want 204 and the row in the path's team",
			w.Code, w.Body.String(), h.rowState(team, p, q))
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_names WHERE organization_id = $1`, other); n != 0 {
		t.Errorf("a PUT on one team wrote %d rows in the active one", n)
	}
	for _, path := range []string{team, other} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			w := h.do(method, "/api/v1/organizations/"+path+"/team-names", outsider,
				map[string]any{"entries": []any{h.entry(path, outsider, p, "Eve")}}, "X-Test-Active-Team", own)
			if w.Code != http.StatusNotFound || errorCode(t, w) != notFoundMessage {
				t.Errorf("%s by a non-member: %d %s, want the members route's 404", method, w.Code, w.Body.String())
			}
		}
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_names WHERE sender_id = $1`, outsider.id); n != 0 {
		t.Errorf("a non-member's PUT wrote %d rows", n)
	}
}

// The person routes answer any signed-in person, one in no team at all included: GET before and after a first
// key, the reset with its proof, and DELETE /me/team-names (review N7). A request with no person is refused 401
// before anything runs: it spends no token and asks ciphera-id nothing.
func TestTeamNamesPersonRoutesAnswerAnySignedInPerson(t *testing.T) {
	h := newTNHarness(t)
	p := h.person() // a member of no team

	w := h.do(http.MethodGet, "/api/v1/me/team-key", p, nil)
	if w.Code != http.StatusNotFound || errorCode(t, w) != "no_key" {
		t.Errorf("GET before a key: %d %s, want 404 no_key", w.Code, w.Body.String())
	}
	h.publish(p)
	if w := h.do(http.MethodGet, "/api/v1/me/team-key", p, nil); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"key_id"`)) {
		t.Errorf("GET after the first key: %d %s", w.Code, w.Body.String())
	}
	reads := h.idRead.callCount()
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut} {
		for _, token := range []string{h.reauth.mint(p.id), ""} {
			if w := h.do(method, "/api/v1/me/team-key", nil, h.keyBody(p, token)); w.Code != http.StatusUnauthorized {
				t.Errorf("%s with no person: %d %s, want 401", method, w.Code, w.Body.String())
			}
		}
	}
	if n := h.reauth.callCount(); n != 0 {
		t.Errorf("a request with no person spent %d tokens", n)
	}
	if n := h.idRead.callCount() - reads; n != 0 {
		t.Errorf("a request with no person asked ciphera-id's identity read %d times", n)
	}
	fresh := *p
	fresh.key, fresh.pub = newTNKey(t)
	fresh.keyID, fresh.envelope = teamnames.KeyID(fresh.pub), tnEnvelope(t, fresh.key, p.tagSecret)
	w = h.do(http.MethodPut, "/api/v1/me/team-key", &fresh, h.keyBody(&fresh, h.reauth.mint(p.id)))
	var k teamKeyResponse
	_ = json.Unmarshal(w.Body.Bytes(), &k)
	if w.Code != http.StatusOK || !bytes.Equal(k.PublicKey, fresh.pub) || h.reauth.callCount() != 1 {
		t.Errorf("reset: %d, key %x, %d consumes; want 200 with the new key after one", w.Code, k.PublicKey, h.reauth.callCount())
	}
	if w := h.do(http.MethodDelete, "/api/v1/me/team-names", p, nil); w.Code != http.StatusNoContent {
		t.Errorf("DELETE: %d %s, want 204", w.Code, w.Body.String())
	}
}

// A first key (design §17.6), against real Postgres. An account with no vault-proof key publishes without a token:
// ciphera-id's identity read is asked, its token store is not (down, it changes nothing). An account with one is
// refused 401 reauth_required without a token, or with a token ciphera-id will not spend for purpose tkp, and no
// row is written; a live tkp token stores the key. A key that stands already is answered as it is, before
// ciphera-id is asked anything.
func TestTeamNamesPublishKeyNeedsAProofOnceTheAccountHasAProofKey(t *testing.T) {
	h := newTNHarness(t)
	p, q := h.person(), h.person()
	keyRows := func(who *tnPerson) int {
		return h.count(`SELECT count(*) FROM team_identity_keys WHERE user_id = $1`, who.id)
	}

	h.reauth.set(true, false) // ciphera-id's token store down: an account without a proof key must not care
	w := h.do(http.MethodPost, "/api/v1/me/team-key", p, h.keyBody(p, ""))
	h.reauth.set(false, false)
	if w.Code != http.StatusCreated {
		t.Fatalf("first key without a token, no proof key: %d %s", w.Code, w.Body.String())
	}
	if n := h.reauth.callCount(); n != 0 {
		t.Errorf("a first key without a token spent %d tokens, want 0", n)
	}
	if n, who := h.idRead.callCount(), h.idRead.askedAbout(); n != 1 || who != p.id {
		t.Errorf("the identity read was asked %d times, last about %q; want once, about the caller", n, who)
	}
	var created teamKeyResponse
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if !bytes.Equal(created.PublicKey, p.pub) || !bytes.Equal(created.KeyID, p.keyID) || !bytes.Equal(created.SealedPrivateKey, p.envelope) {
		t.Errorf("created row = %+v, want the published key, its SHA-256 and the envelope", created)
	}
	got := h.do(http.MethodGet, "/api/v1/me/team-key", p, nil)
	assertNoStore(t, got)
	if got.Code != http.StatusOK || !bytes.Contains(got.Body.Bytes(), []byte(`"key_id"`)) {
		t.Errorf("GET own key: %d %s", got.Code, got.Body.String())
	}

	// Another device publishes its own key, with a token and without: the standing row comes back, before
	// ciphera-id is asked anything, even once the account has a proof key.
	h.idRead.register(p.id)
	second := *p
	second.key, second.pub = newTNKey(t)
	second.envelope = tnEnvelope(t, second.key, second.tagSecret)
	token := h.reauth.mintProof(p.id)
	for _, tok := range []string{token, ""} {
		w = h.do(http.MethodPost, "/api/v1/me/team-key", &second, h.keyBody(&second, tok))
		var standing teamKeyResponse
		_ = json.Unmarshal(w.Body.Bytes(), &standing)
		if w.Code != http.StatusOK || !bytes.Equal(standing.PublicKey, p.pub) {
			t.Errorf("POST over a standing key (token %t): %d, key %x; want 200 with the first key", tok != "", w.Code, standing.PublicKey)
		}
	}
	if h.reauth.callCount() != 0 || !h.reauth.live(token) || h.idRead.callCount() != 1 {
		t.Error("a POST over a standing key spent a token or asked the identity read")
	}
	if n := keyRows(p); n != 1 {
		t.Errorf("%d key rows, want 1", n)
	}

	// q has a proof key: no token, a spent token and a reset's token are refused, and nothing is written.
	h.idRead.register(q.id)
	spent := h.reauth.mintProof(q.id)
	h.reauth.spend(spent)
	for what, tok := range map[string]string{"no token": "", "a spent token": spent, "a reset's token": h.reauth.mint(q.id)} {
		if w := h.do(http.MethodPost, "/api/v1/me/team-key", q, h.keyBody(q, tok)); w.Code != http.StatusUnauthorized || errorCode(t, w) != "reauth_required" {
			t.Errorf("%s, proof key registered: %d %s, want 401 reauth_required", what, w.Code, w.Body.String())
		}
	}
	if n := keyRows(q); n != 0 {
		t.Fatalf("%d key rows after refused first keys, want 0", n)
	}
	proof := h.reauth.mintProof(q.id)
	if w := h.do(http.MethodPost, "/api/v1/me/team-key", q, h.keyBody(q, proof)); w.Code != http.StatusCreated {
		t.Fatalf("first key with a live proof token: %d %s", w.Code, w.Body.String())
	}
	if req, ok := h.reauth.lastRequest(); !ok || req.token != proof || req.purpose != "tkp" || req.userID != q.id {
		t.Errorf("the token spent = %+v, want the proof token, for purpose tkp and the caller", req)
	}
	if n := keyRows(q); n != 1 {
		t.Errorf("%d key rows after the proof, want 1", n)
	}
}

// Two devices publishing at once: one row, and both callers are answered with it.
func TestTeamNamesConcurrentPublishesLeaveOneKeyThatBothCallersHold(t *testing.T) {
	h := newTNHarness(t)
	p := h.person()
	devices := []*tnPerson{p, {id: p.id, uid: p.uid, tagSecret: p.tagSecret}}
	devices[1].key, devices[1].pub = newTNKey(t)
	devices[1].envelope = tnEnvelope(t, devices[1].key, p.tagSecret)
	tokens := []string{"", ""} // an account with no vault-proof key: a first key carries none

	var wg sync.WaitGroup
	start := make(chan struct{})
	answers := make([]*httptest.ResponseRecorder, 2)
	for i := range devices {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			answers[i] = h.do(http.MethodPost, "/api/v1/me/team-key", devices[i], h.keyBody(devices[i], tokens[i]))
		}(i)
	}
	close(start)
	wg.Wait()

	var stored []byte
	if err := h.db.DB().QueryRow(`SELECT public_key FROM team_identity_keys WHERE user_id = $1`, p.id).Scan(&stored); err != nil {
		t.Fatalf("read the key: %v", err)
	}
	created := 0
	for i, w := range answers {
		var k teamKeyResponse
		_ = json.Unmarshal(w.Body.Bytes(), &k)
		if (w.Code != http.StatusCreated && w.Code != http.StatusOK) || !bytes.Equal(k.PublicKey, stored) {
			t.Errorf("device %d: %d with key %x; want 201 or 200 with the stored key %x", i, w.Code, k.PublicKey, stored)
		}
		if w.Code == http.StatusCreated {
			created++
		}
	}
	if created != 1 {
		t.Errorf("%d devices were told their key became the person's, want exactly 1", created)
	}
	if n := h.count(`SELECT count(*) FROM team_identity_keys WHERE user_id = $1`, p.id); n != 1 {
		t.Errorf("%d key rows, want 1", n)
	}
}

// A public key someone else published is refused, a token sent with it is left unspent, and without a token the
// identity read is not asked (UNIQUE (public_key), N3).
func TestTeamNamesAPublicKeyBelongsToOnePerson(t *testing.T) {
	h := newTNHarness(t)
	p, q := h.person(), h.person()
	h.publish(p)
	h.idRead.register(q.id)
	reads := h.idRead.callCount()
	copycat := *q
	copycat.pub, copycat.envelope = p.pub, q.envelope
	token := h.reauth.mintProof(q.id)
	for _, tok := range []string{token, ""} {
		w := h.do(http.MethodPost, "/api/v1/me/team-key", &copycat, h.keyBody(&copycat, tok))
		if w.Code != http.StatusConflict || errorCode(t, w) != "key_in_use" {
			t.Errorf("someone else's public key (token %t): %d %s, want 409 key_in_use", tok != "", w.Code, w.Body.String())
		}
	}
	if !h.reauth.live(token) || h.reauth.callCount() != 0 {
		t.Error("the token was spent on a key that could not be stored")
	}
	if n := h.idRead.callCount() - reads; n != 0 {
		t.Errorf("a key that could not be stored asked the identity read %d times", n)
	}
	if _, err := h.db.DB().Exec(`INSERT INTO team_identity_keys (user_id, public_key, key_id, sealed_private_key) VALUES ($1, $2, $3, $4)`,
		q.id, p.pub, p.keyID, q.envelope); err == nil || !strings.Contains(err.Error(), "team_identity_keys_public_key_key") {
		t.Errorf("the database stored a second copy of a public key: %v", err)
	}
	if _, err := h.db.DB().Exec(`INSERT INTO team_identity_keys (user_id, public_key, key_id, sealed_private_key) VALUES ($1, $2, $3, $4)`,
		q.id, q.pub, p.keyID, q.envelope); err == nil {
		t.Error("the database stored a key id that is not SHA-256 of its key")
	}
}

// Every shape check, at the route: a refused body writes nothing and spends no token.
func TestTeamNamesRoutesRefuseBadShapes(t *testing.T) {
	h := newTNHarness(t)
	p, q := h.person(), h.person()
	team := h.team(p, q)

	offCurve := make([]byte, teamnames.PublicKeyLen)
	offCurve[0], offCurve[32], offCurve[64] = 0x04, 1, 1
	envV2 := bytes.Clone(p.envelope)
	envV2[0] = 0x02
	for what, body := range map[string]any{
		"not JSON":                       "{",
		"a 64-byte public key":           map[string]any{"reauth_token": "x", "public_key": p.pub[:64], "sealed_private_key": p.envelope},
		"a public key off the curve":     map[string]any{"reauth_token": "x", "public_key": offCurve, "sealed_private_key": p.envelope},
		"a compressed public key":        map[string]any{"reauth_token": "x", "public_key": append([]byte{0x02}, p.pub[1:33]...), "sealed_private_key": p.envelope},
		"a 218-byte envelope":            map[string]any{"reauth_token": "x", "public_key": p.pub, "sealed_private_key": p.envelope[:218]},
		"an envelope of another version": map[string]any{"reauth_token": "x", "public_key": p.pub, "sealed_private_key": envV2},
	} {
		for _, method := range []string{http.MethodPost, http.MethodPut} {
			if w := h.do(method, "/api/v1/me/team-key", p, body); w.Code != http.StatusBadRequest || errorCode(t, w) != "invalid" {
				t.Errorf("%s %s: %d %s, want 400 invalid", method, what, w.Code, w.Body.String())
			}
		}
	}
	if h.reauth.callCount() != 0 || h.idRead.callCount() != 0 {
		t.Errorf("refused bodies spent %d tokens and asked the identity read %d times", h.reauth.callCount(), h.idRead.callCount())
	}

	h.publish(p, q)
	good := h.entry(team, p, q, "Ada")
	with := func(field string, value any) map[string]any {
		e := map[string]any{}
		for k, v := range good {
			e[k] = v
		}
		e[field] = value
		return e
	}
	sealed := good["sealed"].([]byte)
	sealedV2, badEnc := bytes.Clone(sealed), bytes.Clone(sealed)
	sealedV2[0] = 0x02
	copy(badEnc[1:66], offCurve)
	many := make([]map[string]any, 501)
	for i := range many {
		many[i] = good
	}
	for what, c := range map[string]struct {
		entries []map[string]any
		status  int
		code    string
	}{
		"no entries":                     {nil, http.StatusBadRequest, "invalid"},
		"501 entries":                    {many, http.StatusRequestEntityTooLarge, "too_large"},
		"a row to oneself":               {[]map[string]any{with("recipient_id", p.id)}, http.StatusBadRequest, "invalid"},
		"the same recipient twice":       {[]map[string]any{good, good}, http.StatusBadRequest, "invalid"},
		"a recipient that is not an id":  {[]map[string]any{with("recipient_id", "someone")}, http.StatusBadRequest, "invalid"},
		"a 31-byte recipient key id":     {[]map[string]any{with("recipient_key_id", q.keyID[:31])}, http.StatusBadRequest, "invalid"},
		"a 33-byte sender key id":        {[]map[string]any{with("sender_key_id", append(bytes.Clone(p.keyID), 0))}, http.StatusBadRequest, "invalid"},
		"a 15-byte tag":                  {[]map[string]any{with("name_tag", make([]byte, 15))}, http.StatusBadRequest, "invalid"},
		"a 593-byte row":                 {[]map[string]any{with("sealed", sealed[:593])}, http.StatusBadRequest, "invalid"},
		"a row of another version":       {[]map[string]any{with("sealed", sealedV2)}, http.StatusBadRequest, "invalid"},
		"an ephemeral key off the curve": {[]map[string]any{with("sealed", badEnc)}, http.StatusBadRequest, "invalid"},
	} {
		if w := h.put(team, p, c.entries...); w.Code != c.status || errorCode(t, w) != c.code {
			t.Errorf("%s: %d %s, want %d %s", what, w.Code, w.Body.String(), c.status, c.code)
		}
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_names WHERE organization_id = $1`, team); n != 0 {
		t.Errorf("refused bodies wrote %d rows", n)
	}
}

// A PUT writes the caller's rows and only theirs, whatever sender a body names; the directory then serves
// each side what it needs, and the rows open in a browser's hands.
func TestTeamNamesPutWritesOnlyTheCallersRowsAndTheDirectoryServesThem(t *testing.T) {
	h := newTNHarness(t)
	p, q, s := h.person(), h.person(), h.person()
	team := h.team(p, q, s)
	h.publish(p, q, s)

	forQ, forS := h.entry(team, p, q, "Ada"), h.entry(team, p, s, "Ada")
	forQ["sender_id"], forS["sender_id"] = q.id, q.id
	w := h.do(http.MethodPut, "/api/v1/organizations/"+team+"/team-names", p, map[string]any{"sender_id": q.id, "entries": []any{forQ, forS}})
	if w.Code != http.StatusNoContent {
		t.Fatalf("put: %d %s", w.Code, w.Body.String())
	}
	if h.rowState(team, p, q) != "current" || h.rowState(team, p, s) != "current" || h.rowState(team, q, s) != "absent" {
		t.Fatalf("rows: p->q %s, p->s %s, q->s %s; want the caller's two rows only",
			h.rowState(team, p, q), h.rowState(team, p, s), h.rowState(team, q, s))
	}

	dq := h.directory(team, q)
	if len(dq.Keys) != 3 || !bytes.Equal(dq.keyOf(p.id), p.pub) || len(dq.ForMe) != 1 || len(dq.Mine) != 0 {
		t.Fatalf("q's directory: %d keys, %d for me, %d mine", len(dq.Keys), len(dq.ForMe), len(dq.Mine))
	}
	row := dq.ForMe[0]
	if row.SenderID != p.id || !bytes.Equal(row.SenderKeyID, p.keyID) || !bytes.Equal(row.RecipientKeyID, q.keyID) {
		t.Errorf("q's row = %+v", row)
	}
	senderPub, _ := ecdh.P256().NewPublicKey(dq.keyOf(p.id))
	if name, err := teamnames.OpenName(uuid.MustParse(team), p.uid, q.uid, q.key, senderPub, row.Sealed); err != nil || name != "Ada" {
		t.Errorf("q opens %q, %v", name, err)
	}

	dp := h.directory(team, p)
	if len(dp.Mine) != 2 || len(dp.ForMe) != 0 {
		t.Fatalf("p's directory: %d mine, %d for me", len(dp.Mine), len(dp.ForMe))
	}
	for _, m := range dp.Mine {
		want := forQ
		if m.RecipientID == s.id {
			want = forS
		}
		if !bytes.Equal(m.SealedHash, teamnames.SealedHash(want["sealed"].([]byte))) || !bytes.Equal(m.NameTag, want["name_tag"].([]byte)) {
			t.Errorf("p's metadata for %s does not carry the stored row's hash and tag", m.RecipientID)
		}
	}
	// The wire shape of mine: metadata and the row's hash, never enc and never the row.
	var raw struct {
		Mine []map[string]json.RawMessage `json:"mine"`
	}
	if err := json.Unmarshal(h.do(http.MethodGet, "/api/v1/organizations/"+team+"/team-names", p, nil).Body.Bytes(), &raw); err != nil || len(raw.Mine) != 2 {
		t.Fatalf("p's raw directory: %d rows of mine (%v), want 2", len(raw.Mine), err)
	}
	for _, m := range raw.Mine {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if strings.Join(keys, ",") != "name_tag,recipient_id,recipient_key_id,sealed_hash" {
			t.Errorf("a row of mine carries %v, want name_tag, recipient_id, recipient_key_id and sealed_hash only", keys)
		}
	}

	// The reconcile rewrites a row in place: same pair, new name.
	h.mustPut(team, p, h.entry(team, p, q, "Ada L."))
	if n := h.count(`SELECT count(*) FROM team_sealed_names WHERE organization_id = $1 AND sender_id = $2`, team, p.id); n != 2 {
		t.Errorf("%d rows of p after a rewrite, want 2", n)
	}
}

// The replay a stolen session can write (review M1), against the routes: the server stores a row with a
// genuine row's metadata and tag over another ciphertext, and a genuine row copied into another team the
// two people share, because both are well formed; neither opens for the recipient; and because mine serves
// the SHA-256 of the row as stored and the tag binds it and the team, neither passes the check the
// sender's browser makes (lib/team-names/reconcile.ts planSeals), so both are re-sealed.
func TestTeamNamesMineServesTheStoredRowsHashSoAReplayedRowFailsTheTag(t *testing.T) {
	h := newTNHarness(t)
	p, q := h.person(), h.person()
	team, other := h.team(p, q), h.team(p, q)
	h.publish(p, q)
	genuine := h.entry(team, p, q, "Ada")
	h.mustPut(team, p, genuine)

	// planSeals' decision, from what p's directory serves: current only when the recipient key is q's and the
	// tag recomputed in this team over the served sealed_hash is the stored tag.
	current := func(org string) bool {
		t.Helper()
		d := h.directory(org, p)
		if len(d.Mine) != 1 || d.Mine[0].RecipientID != q.id {
			t.Fatalf("p's directory in %s: %d rows of mine, want the one for q", org, len(d.Mine))
		}
		m := d.Mine[0]
		tag, err := teamnames.NameTag(p.tagSecret, "Ada", uuid.MustParse(org), m.RecipientKeyID, m.SealedHash)
		if err != nil {
			t.Fatalf("name tag over the served row: %v", err)
		}
		return bytes.Equal(m.RecipientKeyID, q.keyID) && bytes.Equal(tag, m.NameTag)
	}
	opensFor := func(org string) error {
		t.Helper()
		d := h.directory(org, q)
		if len(d.ForMe) != 1 {
			t.Fatalf("q's directory in %s: %d rows for q, want 1", org, len(d.ForMe))
		}
		sender, err := ecdh.P256().NewPublicKey(p.pub)
		if err != nil {
			t.Fatalf("p's key: %v", err)
		}
		_, err = teamnames.OpenName(uuid.MustParse(org), p.uid, q.uid, q.key, sender, d.ForMe[0].Sealed)
		return err
	}
	if !current(team) || opensFor(team) != nil {
		t.Fatal("the genuine row fails its own tag, or does not open for q")
	}

	// 1. Every field of the genuine row kept but the 528 bytes behind its enc.
	replaced := bytes.Clone(genuine["sealed"].([]byte))
	copy(replaced[1+teamnames.PublicKeyLen:], randomBytes(t, teamnames.SealedLen-1-teamnames.PublicKeyLen))
	h.mustPut(team, p, map[string]any{
		"recipient_id": q.id, "recipient_key_id": q.keyID, "sender_key_id": p.keyID, "name_tag": genuine["name_tag"], "sealed": replaced,
	})
	if err := opensFor(team); !errors.Is(err, teamnames.ErrOpen) {
		t.Errorf("the replaced row opens for q (%v)", err)
	}
	if current(team) {
		t.Error("a genuine row's tag and enc over another ciphertext passes the sender's check: it would never be re-sealed")
	}

	// 2. The genuine row, byte for byte and with its tag, in the other team.
	h.mustPut(other, p, genuine)
	if err := opensFor(other); !errors.Is(err, teamnames.ErrOpen) {
		t.Errorf("the copied row opens for q in the other team (%v)", err)
	}
	if current(other) {
		t.Error("a genuine row copied into another team passes the sender's check there: it would never be re-sealed")
	}

	// And what p's browser writes in their place is current again.
	h.mustPut(team, p, h.entry(team, p, q, "Ada"))
	if !current(team) || opensFor(team) != nil {
		t.Error("the re-sealed row is not current, or does not open for q")
	}
}

// A key id that is not the current one, a recipient with no key, and a recipient removed between the
// browser's GET and its PUT are each refused per entry, and the batch writes nothing.
func TestTeamNamesPutRefusesStaleKeysAndRemovedRecipientsPerEntry(t *testing.T) {
	h := newTNHarness(t)
	p, q, s, keyless := h.person(), h.person(), h.person(), h.person()
	team := h.team(p, q, s, keyless)
	h.publish(p, q, s)

	staleRecipient := h.entry(team, p, q, "Ada")
	staleRecipient["recipient_key_id"] = randomBytes(t, 32)
	staleSender := h.entry(team, p, s, "Ada")
	staleSender["sender_key_id"] = randomBytes(t, 32)
	for what, c := range map[string]struct {
		entries []map[string]any
		reason  string
	}{
		"a stale recipient key id": {[]map[string]any{staleRecipient, h.entry(team, p, s, "Ada")}, "stale_key"},
		"a stale sender key id":    {[]map[string]any{staleSender}, "stale_key"},
		"a recipient with no key":  {[]map[string]any{{"recipient_id": keyless.id, "recipient_key_id": randomBytes(t, 32), "sender_key_id": p.keyID, "name_tag": make([]byte, 16), "sealed": h.entry(team, p, q, "Ada")["sealed"]}}, "stale_key"},
	} {
		w := h.put(team, p, c.entries...)
		var body struct {
			Error   string                     `json:"error"`
			Refused []database.TeamNameRefusal `json:"refused"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusConflict || body.Error != "entries_refused" || len(body.Refused) != 1 || body.Refused[0].Reason != c.reason {
			t.Errorf("%s: %d %s, want 409 with one %s", what, w.Code, w.Body.String(), c.reason)
		}
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_names WHERE organization_id = $1`, team); n != 0 {
		t.Fatalf("refused batches wrote %d rows (all or nothing)", n)
	}

	// s is removed after p's browser read the directory: that entry is not_member, and nothing is written.
	if err := h.db.DeleteOrgMember(context.Background(), team, s.id); err != nil {
		t.Fatal(err)
	}
	w := h.put(team, p, h.entry(team, p, q, "Ada"), h.entry(team, p, s, "Ada"))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"recipient_id":"`+s.id+`","reason":"not_member"`) {
		t.Errorf("a removed recipient: %d %s, want 409 not_member for that entry", w.Code, w.Body.String())
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_names WHERE organization_id = $1`, team); n != 0 {
		t.Errorf("a batch with a removed recipient wrote %d rows", n)
	}
}

// Leaving (or being removed: both are DeleteOrgMember) deletes what was sealed FOR the person, keeps
// and stamps what they sealed for the others (R54); the directory serves the former member's key to the
// members who hold their rows and to nobody else; a rejoin clears the stamp without any write.
func TestTeamNamesDepartureDeletesRowsForTheLeaverKeepsTheirsAndARejoinClearsTheStamp(t *testing.T) {
	h := newTNHarness(t)
	p, q, s := h.person(), h.person(), h.person()
	team := h.team(p, q, s)
	h.publish(p, q, s)
	h.mustPut(team, p, h.entry(team, p, q, "P"), h.entry(team, p, s, "P"))
	h.mustPut(team, q, h.entry(team, q, p, "Q"), h.entry(team, q, s, "Q"))
	h.mustPut(team, s, h.entry(team, s, p, "S"), h.entry(team, s, q, "S"))

	if err := h.db.DeleteOrgMember(context.Background(), team, q.id); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		sender, recipient *tnPerson
		want              string
	}{
		{p, q, "absent"}, {s, q, "absent"}, // sealed for the leaver: gone with the membership
		{q, p, "kept"}, {q, s, "kept"}, // sealed by the leaver: kept and stamped
		{p, s, "current"}, {s, p, "current"},
	} {
		if got := h.rowState(team, c.sender, c.recipient); got != c.want {
			t.Errorf("%s -> %s: %s, want %s", c.sender.id[:8], c.recipient.id[:8], got, c.want)
		}
	}
	if w := h.do(http.MethodGet, "/api/v1/organizations/"+team+"/team-names", q, nil); w.Code != http.StatusNotFound {
		t.Errorf("the former member reads the directory: %d", w.Code)
	}
	dp := h.directory(team, p)
	if !bytes.Equal(dp.keyOf(q.id), q.pub) {
		t.Error("p, who holds q's kept row, is not served q's key")
	}
	senderPub, _ := ecdh.P256().NewPublicKey(q.pub)
	opened := false
	for _, r := range dp.ForMe {
		if r.SenderID == q.id {
			name, err := teamnames.OpenName(uuid.MustParse(team), q.uid, p.uid, p.key, senderPub, r.Sealed)
			opened = err == nil && name == "Q"
		}
	}
	if !opened {
		t.Error("p cannot open the former member's kept row")
	}
	newcomer := h.person()
	dbtesting.SeedOrgMemberAs(t, h.db, team, newcomer.id, "member")
	h.publish(newcomer)
	if dn := h.directory(team, newcomer); dn.keyOf(q.id) != nil {
		t.Error("a member who joined after the departure, and holds no row of q's, is served q's key")
	}

	// q comes back: a fresh membership row (as an invite accept writes) clears the stamp at once, though
	// q's browser, whose tags all still match, writes nothing.
	if _, err := h.db.DB().Exec(`INSERT INTO organization_members (user_id, organization_id, role_id, joined_at)
		SELECT $1, $2, role_id, now() FROM organization_members WHERE organization_id = $2 AND user_id = $3`, q.id, team, s.id); err != nil {
		t.Fatalf("rejoin: %v", err)
	}
	if h.rowState(team, q, p) != "current" || h.rowState(team, q, s) != "current" {
		t.Errorf("after the rejoin: q -> p %s, q -> s %s; want both current", h.rowState(team, q, p), h.rowState(team, q, s))
	}
}

// A reset spends the token and, in one transaction, deletes every row to or from the person in every
// team (kept rows in a team they left included) and inserts the new key.
func TestTeamNamesResetDeletesEveryRowInBothDirectionsInEveryTeam(t *testing.T) {
	h := newTNHarness(t)
	p, q, s := h.person(), h.person(), h.person()
	teamA, teamB, left := h.team(p, q), h.team(q, p, s), h.team(s, p)
	h.publish(p, q, s)
	h.mustPut(teamA, p, h.entry(teamA, p, q, "P"))
	h.mustPut(teamA, q, h.entry(teamA, q, p, "Q"))
	h.mustPut(teamB, p, h.entry(teamB, p, q, "P"), h.entry(teamB, p, s, "P"))
	h.mustPut(teamB, s, h.entry(teamB, s, p, "S"), h.entry(teamB, s, q, "S"))
	h.mustPut(left, p, h.entry(left, p, s, "P"))
	if err := h.db.DeleteOrgMember(context.Background(), left, p.id); err != nil {
		t.Fatal(err)
	}
	if h.rowState(left, p, s) != "kept" {
		t.Fatal("setup: p's row in the team p left is not kept")
	}

	if w := h.do(http.MethodPut, "/api/v1/me/team-key", p, h.keyBody(p, "")); w.Code != http.StatusUnauthorized {
		t.Fatalf("reset without a token: %d", w.Code)
	}
	fresh := *p
	fresh.key, fresh.pub = newTNKey(t)
	fresh.keyID, fresh.envelope = teamnames.KeyID(fresh.pub), tnEnvelope(t, fresh.key, p.tagSecret)
	calls := h.reauth.callCount()
	w := h.do(http.MethodPut, "/api/v1/me/team-key", &fresh, h.keyBody(&fresh, h.reauth.mint(p.id)))
	var k teamKeyResponse
	_ = json.Unmarshal(w.Body.Bytes(), &k)
	if w.Code != http.StatusOK || !bytes.Equal(k.PublicKey, fresh.pub) || h.reauth.callCount() != calls+1 {
		t.Fatalf("reset: %d, key %x, %d calls; want 200 with the new key after one consume", w.Code, k.PublicKey, h.reauth.callCount()-calls)
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_names WHERE sender_id = $1 OR recipient_id = $1`, p.id); n != 0 {
		t.Errorf("%d rows to or from p survive the reset", n)
	}
	if h.rowState(teamB, s, q) != "current" {
		t.Error("the reset touched a row between two other people")
	}
	if n := h.count(`SELECT count(*) FROM team_identity_keys WHERE user_id = $1 AND public_key = $2`, p.id, fresh.pub); n != 1 {
		t.Error("the new key is not stored")
	}
}

// DELETE /me/team-names withdraws every row the caller sealed, in every team, kept rows in teams they
// left included; rows sealed FOR the caller are not theirs to delete.
func TestTeamNamesClearWithdrawsEverySentRowInEveryTeam(t *testing.T) {
	h := newTNHarness(t)
	p, q := h.person(), h.person()
	team, left := h.team(p, q), h.team(q, p)
	h.publish(p, q)
	h.mustPut(team, p, h.entry(team, p, q, "P"))
	h.mustPut(team, q, h.entry(team, q, p, "Q"))
	h.mustPut(left, p, h.entry(left, p, q, "P"))
	if err := h.db.DeleteOrgMember(context.Background(), left, p.id); err != nil {
		t.Fatal(err)
	}

	if w := h.do(http.MethodDelete, "/api/v1/me/team-names", p, nil); w.Code != http.StatusNoContent {
		t.Fatalf("clear: %d %s", w.Code, w.Body.String())
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_names WHERE sender_id = $1`, p.id); n != 0 {
		t.Errorf("%d of p's rows survive the clear", n)
	}
	if h.rowState(team, q, p) != "current" {
		t.Error("the clear deleted a row sealed for p")
	}
}

// Deleting a team removes its rows, current and kept alike.
func TestTeamNamesTeamDeletionRemovesCurrentAndKeptRows(t *testing.T) {
	h := newTNHarness(t)
	p, q, s := h.person(), h.person(), h.person()
	team := h.team(p, q, s)
	h.publish(p, q, s)
	h.mustPut(team, p, h.entry(team, p, q, "P"))
	h.mustPut(team, s, h.entry(team, s, p, "S"))
	if err := h.db.DeleteOrgMember(context.Background(), team, s.id); err != nil {
		t.Fatal(err)
	}
	if h.rowState(team, s, p) != "kept" {
		t.Fatal("setup: no kept row")
	}
	if _, err := DeleteTeamCascade(context.Background(), TeamDeleteDeps{DB: h.db}, team, TeamDeleteOpts{AuditReason: "test"}); err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	t.Cleanup(func() { _, _ = h.db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, team) })
	if n := h.count(`SELECT count(*) FROM team_sealed_names WHERE organization_id = $1`, team); n != 0 {
		t.Errorf("%d rows of a deleted team survive", n)
	}
}

// The erase step removes the key and every row to or from the person, in every team, kept rows
// included, and reports the counts; a failure of that step fails the call so ciphera-id retries.
func TestTeamNamesEraseRemovesBothDirectionsAndAFailureFailsTheCall(t *testing.T) {
	h := newTNHarness(t)
	p, q, s := h.person(), h.person(), h.person()
	teamA, left := h.team(p, q, s), h.team(s, p)
	h.publish(p, q, s)
	h.mustPut(teamA, p, h.entry(teamA, p, q, "P"), h.entry(teamA, p, s, "P"))
	h.mustPut(teamA, q, h.entry(teamA, q, p, "Q"), h.entry(teamA, q, s, "Q"))
	h.mustPut(left, p, h.entry(left, p, s, "P"))
	if err := h.db.DeleteOrgMember(context.Background(), left, p.id); err != nil {
		t.Fatal(err)
	}

	code, body := callErase(t, h.db, p.id)
	if code != http.StatusOK {
		t.Fatalf("erase: %d %v", code, body)
	}
	erased, _ := body["erased"].(map[string]any)
	if erased["team_identity_keys"] != 1.0 || erased["team_sealed_names_sent"] != 3.0 || erased["team_sealed_names_received"] != 1.0 {
		t.Errorf("erase counts = %v, want 1 key, 3 sent (one kept), 1 received", erased)
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_names WHERE sender_id = $1 OR recipient_id = $1`, p.id); n != 0 {
		t.Errorf("%d rows to or from the erased person survive", n)
	}
	if n := h.count(`SELECT count(*) FROM team_identity_keys WHERE user_id = $1`, p.id); n != 0 {
		t.Error("the erased person's key survives")
	}
	if h.rowState(teamA, q, s) != "current" {
		t.Error("the erase touched a row between two other people")
	}

	// A step that cannot finish (a writer holds q's key row past the step's lock timeout) fails the call,
	// so ciphera-id writes its intent and retries; the retry finishes the job.
	tx, err := h.db.DB().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`SELECT 1 FROM team_identity_keys WHERE user_id = $1 FOR UPDATE`, q.id); err != nil {
		t.Fatal(err)
	}
	code, body = callErase(t, h.db, q.id)
	_ = tx.Rollback()
	if code != http.StatusInternalServerError || body["ok"] != false || !strings.Contains(body["error"].(string), "team names") {
		t.Fatalf("erase with the team names step failing: %d %v, want 500 naming the step", code, body)
	}
	if n := h.count(`SELECT count(*) FROM team_identity_keys WHERE user_id = $1`, q.id); n != 1 {
		t.Fatalf("setup: q's key row is gone already (%d)", n)
	}
	if code, body = callErase(t, h.db, q.id); code != http.StatusOK {
		t.Fatalf("retried erase: %d %v", code, body)
	}
	if n := h.count(`SELECT count(*) FROM team_identity_keys k WHERE k.user_id = $1`, q.id) +
		h.count(`SELECT count(*) FROM team_sealed_names WHERE sender_id = $1 OR recipient_id = $1`, q.id); n != 0 {
		t.Errorf("%d rows of q survive the retried erase", n)
	}
}

// pulse_team_names_writes_total counts each write by its outcome.
func TestTeamNamesWritesAreCountedByOutcome(t *testing.T) {
	h := newTNHarness(t)
	p, q, r, s := h.person(), h.person(), h.person(), h.person()
	team := h.team(p, q)
	before := map[string]float64{}
	for _, o := range metrics.TeamNamesWriteOutcomes {
		before[o] = testutil.ToFloat64(metrics.TeamNamesWritesTotal.WithLabelValues(o))
	}
	h.publish(p, q)                                                  // ok, ok
	h.do(http.MethodPost, "/api/v1/me/team-key", p, "{")             // invalid
	h.do(http.MethodPut, "/api/v1/me/team-key", p, h.keyBody(p, "")) // reauth_required
	h.idRead.register(r.id)
	h.do(http.MethodPost, "/api/v1/me/team-key", r, h.keyBody(r, "")) // reauth_required: r has a proof key
	h.idRead.answer(http.StatusServiceUnavailable, false, false)
	h.do(http.MethodPost, "/api/v1/me/team-key", s, h.keyBody(s, "")) // error: the identity read failed
	h.idRead.answer(0, false, false)
	h.mustPut(team, p, h.entry(team, p, q, "P")) // ok
	stale := h.entry(team, p, q, "P")
	stale["recipient_key_id"] = randomBytes(t, 32)
	h.put(team, p, stale)                                    // stale_key
	h.do(http.MethodDelete, "/api/v1/me/team-names", p, nil) // ok
	want := map[string]float64{"ok": 4, "invalid": 1, "reauth_required": 2, "stale_key": 1, "error": 1}
	for _, o := range metrics.TeamNamesWriteOutcomes {
		if got := testutil.ToFloat64(metrics.TeamNamesWritesTotal.WithLabelValues(o)) - before[o]; got != want[o] {
			t.Errorf("writes{outcome=%q} rose by %v, want %v", o, got, want[o])
		}
	}
}
