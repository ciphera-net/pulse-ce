//go:build !community

package api

// Team members' email addresses for owners and admins, the routes against a real Postgres: migration 264's
// foreign keys and triggers ARE the behaviour under test (the role trigger above all), so none of this is
// reproducible against a mock. DB-backed; self-skips without TEST_DATABASE_URL. Selected in CI by
// ci/selectors/test/integration/internal/api/team-emails.txt.
//
// The keys are real (crypto/ecdh, published through the team-names routes, as a browser publishes them). An
// email row is shaped exactly as the server checks it (594 bytes, version 1, an ephemeral key on P-256) with
// random ciphertext and a random tag: the server opens nothing and cannot tell an email row from a name row
// (one size for both, design §16.2), so what a row opens to is the browsers' and their shared vectors'.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/teamnames"
)

// teHarness is the team-names harness with the team-emails routes mounted beside the team-names routes, on the
// same router, as cmd/server mounts them.
type teHarness struct {
	*tnHarness
}

func newTEHarness(t *testing.T) *teHarness {
	h := &teHarness{tnHarness: newTNHarness(t)}
	who := func(c *gin.Context) {
		if u := c.GetHeader("X-Test-User"); u != "" {
			c.Set("userID", u)
		}
		if team := c.GetHeader("X-Test-Active-Team"); team != "" {
			c.Set("organizationID", team)
		}
		c.Next()
	}
	MountTeamEmails(h.r.Group("/api/v1/me", who), h.r.Group("/api/v1/organizations", who), nil, &TeamEmailsRoutes{DB: h.db})
	return h
}

// teRole is a person and the role they hold in a team the harness seeds.
type teRole struct {
	p    *tnPerson
	role string
}

func asAdmin(p *tnPerson) teRole  { return teRole{p, "admin"} }
func asMember(p *tnPerson) teRole { return teRole{p, "member"} }

// seedTeam seeds a team with the three built-in roles (so the role route and the transfers can resolve them), its
// owner and the others in their roles.
func (h *teHarness) seedTeam(owner *tnPerson, others ...teRole) string {
	h.t.Helper()
	org := dbtesting.SeedOrg(h.t, h.db)
	dbtesting.SeedBuiltinRoles(h.t, h.db, org)
	dbtesting.SeedOrgMemberAs(h.t, h.db, org, owner.id, "owner")
	for _, o := range others {
		dbtesting.SeedOrgMemberAs(h.t, h.db, org, o.p.id, o.role)
	}
	return org
}

// roleID is the team's own role id for slug.
func (h *teHarness) roleID(org, slug string) string {
	h.t.Helper()
	var id string
	if err := h.db.DB().QueryRow(`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = $2`, org, slug).Scan(&id); err != nil {
		h.t.Fatalf("role %s of %s: %v", slug, org, err)
	}
	return id
}

// emailEntry is a row sender's browser would write for recipient, as the server checks it.
func (h *teHarness) emailEntry(sender, recipient *tnPerson) map[string]any {
	h.t.Helper()
	_, enc := newTNKey(h.t)
	sealed := append([]byte{teamnames.Version}, enc...)
	sealed = append(sealed, randomBytes(h.t, teamnames.SealedLen-len(sealed))...)
	return map[string]any{
		"recipient_id":     recipient.id,
		"recipient_key_id": recipient.keyID,
		"sender_key_id":    sender.keyID,
		"email_tag":        randomBytes(h.t, teamnames.NameTagLen),
		"sealed":           sealed,
	}
}

func (h *teHarness) putEmails(org string, sender *tnPerson, entries ...map[string]any) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.do(http.MethodPut, "/api/v1/organizations/"+org+"/team-emails", sender, map[string]any{"entries": entries})
}

func (h *teHarness) mustPutEmails(org string, sender *tnPerson, entries ...map[string]any) {
	h.t.Helper()
	if w := h.putEmails(org, sender, entries...); w.Code != http.StatusNoContent {
		h.t.Fatalf("put emails as %s: %d %s", sender.id, w.Code, w.Body.String())
	}
}

// emailState is what the database holds for one (team, sender, recipient): absent, current, or kept.
func (h *teHarness) emailState(org string, sender, recipient *tnPerson) string {
	h.t.Helper()
	var left sql.NullTime
	err := h.db.DB().QueryRow(`SELECT sender_left_at FROM team_sealed_emails
		WHERE organization_id = $1 AND sender_id = $2 AND recipient_id = $3`, org, sender.id, recipient.id).Scan(&left)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "absent"
	case err != nil:
		h.t.Fatalf("email state: %v", err)
	case left.Valid:
		return "kept"
	}
	return "current"
}

type teDirectory struct {
	Keys []struct {
		UserID    string `json:"user_id"`
		PublicKey []byte `json:"public_key"`
	} `json:"keys"`
	Recipients []struct {
		UserID string `json:"user_id"`
	} `json:"recipients"`
	ForMe []struct {
		SenderID       string `json:"sender_id"`
		SenderKeyID    []byte `json:"sender_key_id"`
		RecipientKeyID []byte `json:"recipient_key_id"`
		Sealed         []byte `json:"sealed"`
	} `json:"for_me"`
	Mine []struct {
		RecipientID    string `json:"recipient_id"`
		RecipientKeyID []byte `json:"recipient_key_id"`
		EmailTag       []byte `json:"email_tag"`
		SealedHash     []byte `json:"sealed_hash"`
	} `json:"mine"`
}

func (h *teHarness) emailDirectory(org string, p *tnPerson) teDirectory {
	h.t.Helper()
	w := h.do(http.MethodGet, "/api/v1/organizations/"+org+"/team-emails", p, nil)
	if w.Code != http.StatusOK {
		h.t.Fatalf("email directory as %s: %d %s", p.id, w.Code, w.Body.String())
	}
	assertNoStore(h.t, w)
	var d teDirectory
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
		h.t.Fatalf("email directory: %v", err)
	}
	return d
}

// keyMap is the directory's keys by person.
func (d teDirectory) keyMap() map[string][]byte {
	out := map[string][]byte{}
	for _, k := range d.Keys {
		out[k.UserID] = k.PublicKey
	}
	return out
}

// assertKeysOf checks that the directory serves exactly the keys of these people, each byte for byte.
func assertKeysOf(t *testing.T, what string, d teDirectory, want ...*tnPerson) {
	t.Helper()
	got := d.keyMap()
	if len(got) != len(d.Keys) {
		t.Errorf("%s: a person's key is served twice (%d keys for %d people)", what, len(d.Keys), len(got))
	}
	ids := make([]string, 0, len(got))
	for id := range got {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, sortedIDs(want...)) {
		t.Errorf("%s: keys of %v, want exactly %v", what, ids, sortedIDs(want...))
	}
	for _, p := range want {
		if pub, ok := got[p.id]; ok && !bytes.Equal(pub, p.pub) {
			t.Errorf("%s: %s's key is not their published key", what, p.id[:8])
		}
	}
}

func (d teDirectory) recipientIDs() []string {
	out := []string{}
	for _, r := range d.Recipients {
		out = append(out, r.UserID)
	}
	return out
}

// forMeFrom is the row the directory serves the caller from sender, or nil.
func (d teDirectory) forMeFrom(sender *tnPerson) []byte {
	for _, r := range d.ForMe {
		if r.SenderID == sender.id {
			return r.Sealed
		}
	}
	return nil
}

func sortedIDs(ps ...*tnPerson) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.id)
	}
	slices.Sort(out)
	return out
}

// refusedReasons is a 409 body's refusals by recipient; nil when the answer is not a 409 entries_refused.
func refusedReasons(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	var body struct {
		Error   string                      `json:"error"`
		Refused []database.TeamEmailRefusal `json:"refused"`
	}
	if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error != "entries_refused" {
		return nil
	}
	out := map[string]string{}
	for _, r := range body.Refused {
		out[r.RecipientID] = r.Reason
	}
	return out
}

func (h *teHarness) emailRows(org string) int {
	h.t.Helper()
	return h.count(`SELECT count(*) FROM team_sealed_emails WHERE organization_id = $1`, org)
}

// The routes take the team from the PATH, whatever team the request is otherwise acting in, and check membership
// of it as the members route does: a member is answered for the path's team, and a non-member gets the members
// route's 404 and writes nothing.
func TestTeamEmailsRoutesCheckMembershipOfThePathsTeam(t *testing.T) {
	h := newTEHarness(t)
	o, a, outsider := h.person(), h.person(), h.person()
	team, other := h.seedTeam(o, asAdmin(a)), h.seedTeam(o, asAdmin(a))
	own := h.seedTeam(outsider) // the team the outsider's requests act in
	h.publish(o, a)

	if w := h.do(http.MethodGet, "/api/v1/organizations/"+other+"/team-emails", o, nil, "X-Test-Active-Team", team); w.Code != http.StatusOK {
		t.Errorf("GET on the member's other team, active team the first: %d %s", w.Code, w.Body.String())
	}
	w := h.do(http.MethodPut, "/api/v1/organizations/"+team+"/team-emails", o, map[string]any{"entries": []any{h.emailEntry(o, a)}},
		"X-Test-Active-Team", other)
	if w.Code != http.StatusNoContent || h.emailState(team, o, a) != "current" {
		t.Errorf("PUT on the path's team, active team another: %d %s, row %s; want 204 and the row in the path's team",
			w.Code, w.Body.String(), h.emailState(team, o, a))
	}
	if n := h.emailRows(other); n != 0 {
		t.Errorf("a PUT on one team wrote %d rows in the active one", n)
	}
	for _, path := range []string{team, other} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			w := h.do(method, "/api/v1/organizations/"+path+"/team-emails", outsider,
				map[string]any{"entries": []any{h.emailEntry(outsider, o)}}, "X-Test-Active-Team", own)
			if w.Code != http.StatusNotFound || errorCode(t, w) != notFoundMessage {
				t.Errorf("%s by a non-member: %d %s, want the members route's 404", method, w.Code, w.Body.String())
			}
		}
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_emails WHERE sender_id = $1`, outsider.id); n != 0 {
		t.Errorf("a non-member's PUT wrote %d rows", n)
	}
}

// recipients lists the owners and admins with a key, never the caller and never a member; for_me is served to an
// owner and to an admin and to nobody else, even when a row for a member exists; mine is every sender's own
// metadata, with the SHA-256 of the row as stored.
func TestTeamEmailsDirectoryServesForMeOnlyToOwnersAndAdmins(t *testing.T) {
	h := newTEHarness(t)
	o, a, m, keyless := h.person(), h.person(), h.person(), h.person()
	team := h.seedTeam(o, asAdmin(a), asMember(m), asAdmin(keyless))
	h.publish(o, a, m) // the keyless admin never publishes one

	mToO, mToA, aToO, oToA := h.emailEntry(m, o), h.emailEntry(m, a), h.emailEntry(a, o), h.emailEntry(o, a)
	h.mustPutEmails(team, m, mToO, mToA)
	h.mustPutEmails(team, a, aToO)
	h.mustPutEmails(team, o, oToA)

	for _, c := range []struct {
		caller *tnPerson
		want   []string
	}{
		{m, sortedIDs(o, a)}, {a, sortedIDs(o)}, {o, sortedIDs(a)},
	} {
		if got := h.emailDirectory(team, c.caller).recipientIDs(); !slices.Equal(got, c.want) {
			t.Errorf("recipients for %s = %v, want %v (owners and admins with a key, not the caller)", c.caller.id[:8], got, c.want)
		}
	}

	dm := h.emailDirectory(team, m)
	if len(dm.ForMe) != 0 || len(dm.Mine) != 2 {
		t.Fatalf("the member's directory: %d for me, %d mine; want 0 and 2", len(dm.ForMe), len(dm.Mine))
	}
	for _, mine := range dm.Mine {
		want := mToO
		if mine.RecipientID == a.id {
			want = mToA
		}
		sum := sha256.Sum256(want["sealed"].([]byte))
		if !bytes.Equal(mine.SealedHash, sum[:]) || !bytes.Equal(mine.EmailTag, want["email_tag"].([]byte)) ||
			!bytes.Equal(mine.RecipientKeyID, want["recipient_key_id"].([]byte)) {
			t.Errorf("the member's metadata for %s does not carry the stored row's hash, tag and recipient key", mine.RecipientID[:8])
		}
	}

	for _, c := range []struct {
		reader *tnPerson
		rows   map[*tnPerson]map[string]any
	}{
		{a, map[*tnPerson]map[string]any{m: mToA, o: oToA}},
		{o, map[*tnPerson]map[string]any{m: mToO, a: aToO}},
	} {
		d := h.emailDirectory(team, c.reader)
		if len(d.ForMe) != len(c.rows) {
			t.Errorf("%s reads %d rows, want %d", c.reader.id[:8], len(d.ForMe), len(c.rows))
		}
		for sender, entry := range c.rows {
			if got := d.forMeFrom(sender); !bytes.Equal(got, entry["sealed"].([]byte)) {
				t.Errorf("%s is not served %s's row byte for byte", c.reader.id[:8], sender.id[:8])
			}
		}
		for _, r := range d.ForMe {
			if !bytes.Equal(r.RecipientKeyID, c.reader.keyID) {
				t.Errorf("a row served to %s names another recipient key", c.reader.id[:8])
			}
		}
	}

	// A row sealed for a member, written straight to the table (no route writes one, and the role trigger removes
	// those a demotion leaves): the member is still served none.
	if _, err := h.db.DB().Exec(`INSERT INTO team_sealed_emails
		(organization_id, sender_id, recipient_id, sender_key_id, recipient_key_id, email_tag, sealed)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, team, o.id, m.id, o.keyID, m.keyID, randomBytes(t, 16), h.emailEntry(o, m)["sealed"]); err != nil {
		t.Fatalf("a row for the member, by hand: %v", err)
	}
	if d := h.emailDirectory(team, m); len(d.ForMe) != 0 {
		t.Errorf("a member is served %d rows sealed for them, want none", len(d.ForMe))
	}

	// The wire shape: a recipient is an id and nothing else; a row of mine is metadata and the row's hash.
	var raw struct {
		Keys       []map[string]json.RawMessage `json:"keys"`
		Recipients []map[string]json.RawMessage `json:"recipients"`
		Mine       []map[string]json.RawMessage `json:"mine"`
	}
	if err := json.Unmarshal(h.do(http.MethodGet, "/api/v1/organizations/"+team+"/team-emails", m, nil).Body.Bytes(), &raw); err != nil {
		t.Fatalf("the member's raw directory: %v", err)
	}
	keysOf := func(m map[string]json.RawMessage) string {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		return strings.Join(keys, ",")
	}
	for _, r := range raw.Recipients {
		if keysOf(r) != "user_id" {
			t.Errorf("a recipient carries %s, want user_id only", keysOf(r))
		}
	}
	if len(raw.Keys) == 0 {
		t.Error("the member's directory serves no keys")
	}
	for _, k := range raw.Keys {
		if keysOf(k) != "public_key,user_id" {
			t.Errorf("a key carries %s, want public_key and user_id only", keysOf(k))
		}
	}
	for _, r := range raw.Mine {
		if keysOf(r) != "email_tag,recipient_id,recipient_key_id,sealed_hash" {
			t.Errorf("a row of mine carries %s, want email_tag, recipient_id, recipient_key_id and sealed_hash only", keysOf(r))
		}
	}

	// Clearing a name withdraws the name rows only: there is no person-level delete of an address.
	if w := h.do(http.MethodDelete, "/api/v1/me/team-names", m, nil); w.Code != http.StatusNoContent {
		t.Fatalf("clear the member's name: %d", w.Code)
	}
	if h.emailState(team, m, o) != "current" {
		t.Error("clearing a name deleted an email row")
	}
}

// A recipient who is a member and not an owner or admin is refused not_admin, and the batch writes nothing; so
// is a key id that is not the current one (stale_key) and a recipient removed after the browser's read
// (not_member); an owner and an admin are written, and a rewrite replaces the row in place.
func TestTeamEmailsPutRefusesAMemberRecipientAndStaleKeysPerEntry(t *testing.T) {
	h := newTEHarness(t)
	o, a, m, s, keyless := h.person(), h.person(), h.person(), h.person(), h.person()
	team := h.seedTeam(o, asAdmin(a), asMember(m), asAdmin(s), asAdmin(keyless))
	h.publish(o, a, m, s)

	staleRecipient := h.emailEntry(o, a)
	staleRecipient["recipient_key_id"] = randomBytes(t, 32)
	staleSender := h.emailEntry(o, s)
	staleSender["sender_key_id"] = randomBytes(t, 32)
	noKey := h.emailEntry(o, a)
	noKey["recipient_id"], noKey["recipient_key_id"] = keyless.id, randomBytes(t, 32)
	for what, c := range map[string]struct {
		entries []map[string]any
		want    map[string]string
	}{
		"a member, beside an admin":     {[]map[string]any{h.emailEntry(o, a), h.emailEntry(o, m)}, map[string]string{m.id: "not_admin"}},
		"a stale recipient key id":      {[]map[string]any{staleRecipient, h.emailEntry(o, s)}, map[string]string{a.id: "stale_key"}},
		"a stale sender key id":         {[]map[string]any{staleSender}, map[string]string{s.id: "stale_key"}},
		"an admin with no key":          {[]map[string]any{noKey}, map[string]string{keyless.id: "stale_key"}},
		"a member and a stale admin":    {[]map[string]any{h.emailEntry(o, m), staleRecipient}, map[string]string{m.id: "not_admin", a.id: "stale_key"}},
		"a member with a stale key too": {[]map[string]any{func() map[string]any { e := h.emailEntry(o, m); e["recipient_key_id"] = randomBytes(t, 32); return e }()}, map[string]string{m.id: "not_admin"}},
	} {
		w := h.putEmails(team, o, c.entries...)
		if got := refusedReasons(t, w); !mapsEqual(got, c.want) {
			t.Errorf("%s: %d %s, want 409 refusing %v", what, w.Code, w.Body.String(), c.want)
		}
	}
	if n := h.emailRows(team); n != 0 {
		t.Fatalf("refused batches wrote %d rows (all or nothing)", n)
	}

	// s is removed after o's browser read the directory: that entry is not_member, and nothing is written.
	if err := h.db.DeleteOrgMember(context.Background(), team, s.id); err != nil {
		t.Fatal(err)
	}
	w := h.putEmails(team, o, h.emailEntry(o, a), h.emailEntry(o, s))
	if got := refusedReasons(t, w); !mapsEqual(got, map[string]string{s.id: "not_member"}) {
		t.Errorf("a removed recipient: %d %s, want 409 not_member for that entry", w.Code, w.Body.String())
	}
	if n := h.emailRows(team); n != 0 {
		t.Errorf("a batch with a removed recipient wrote %d rows", n)
	}

	// The owner and an admin, from a member: written.
	h.mustPutEmails(team, m, h.emailEntry(m, o), h.emailEntry(m, a))
	if h.emailState(team, m, o) != "current" || h.emailState(team, m, a) != "current" {
		t.Errorf("rows m -> o %s, m -> a %s; want both current", h.emailState(team, m, o), h.emailState(team, m, a))
	}
	rewrite := h.emailEntry(m, a)
	h.mustPutEmails(team, m, rewrite)
	var stored []byte
	if err := h.db.DB().QueryRow(`SELECT sealed FROM team_sealed_emails WHERE organization_id = $1 AND sender_id = $2 AND recipient_id = $3`,
		team, m.id, a.id).Scan(&stored); err != nil || !bytes.Equal(stored, rewrite["sealed"].([]byte)) {
		t.Errorf("a rewrite did not replace the row in place (%v)", err)
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_emails WHERE organization_id = $1 AND sender_id = $2`, team, m.id); n != 2 {
		t.Errorf("%d rows of m after a rewrite, want 2", n)
	}
}

func mapsEqual(a, b map[string]string) bool {
	if a == nil || len(a) != len(b) {
		return false
	}
	for k, v := range b {
		if a[k] != v {
			return false
		}
	}
	return true
}

// Every shape check of the names write, at the email route, with email_tag where names have name_tag: a refused
// body writes nothing.
func TestTeamEmailsRoutesRefuseBadShapes(t *testing.T) {
	h := newTEHarness(t)
	o, a := h.person(), h.person()
	team := h.seedTeam(o, asAdmin(a))
	h.publish(o, a)

	offCurve := make([]byte, teamnames.PublicKeyLen)
	offCurve[0], offCurve[32], offCurve[64] = 0x04, 1, 1
	good := h.emailEntry(o, a)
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
		body   any
		status int
		field  string
	}{
		"not JSON":                       {"{", http.StatusBadRequest, "body"},
		"no entries":                     {map[string]any{"entries": nil}, http.StatusBadRequest, "entries"},
		"501 entries":                    {map[string]any{"entries": many}, http.StatusRequestEntityTooLarge, ""},
		"a row to oneself":               {map[string]any{"entries": []any{with("recipient_id", o.id)}}, http.StatusBadRequest, "entries[0].recipient_id"},
		"the same recipient twice":       {map[string]any{"entries": []any{good, good}}, http.StatusBadRequest, "entries[1].recipient_id"},
		"a recipient that is not an id":  {map[string]any{"entries": []any{with("recipient_id", "someone")}}, http.StatusBadRequest, "entries[0].recipient_id"},
		"a 31-byte recipient key id":     {map[string]any{"entries": []any{with("recipient_key_id", a.keyID[:31])}}, http.StatusBadRequest, "entries[0].recipient_key_id"},
		"a 33-byte sender key id":        {map[string]any{"entries": []any{with("sender_key_id", append(bytes.Clone(o.keyID), 0))}}, http.StatusBadRequest, "entries[0].sender_key_id"},
		"a 15-byte email tag":            {map[string]any{"entries": []any{with("email_tag", make([]byte, 15))}}, http.StatusBadRequest, "entries[0].email_tag"},
		"a name tag instead of an email": {map[string]any{"entries": []any{func() map[string]any { e := with("name_tag", good["email_tag"]); delete(e, "email_tag"); return e }()}}, http.StatusBadRequest, "entries[0].email_tag"},
		"a 593-byte row":                 {map[string]any{"entries": []any{with("sealed", sealed[:593])}}, http.StatusBadRequest, "entries[0].sealed"},
		"a row of another version":       {map[string]any{"entries": []any{with("sealed", sealedV2)}}, http.StatusBadRequest, "entries[0].sealed"},
		"an ephemeral key off the curve": {map[string]any{"entries": []any{with("sealed", badEnc)}}, http.StatusBadRequest, "entries[0].sealed"},
	} {
		w := h.do(http.MethodPut, "/api/v1/organizations/"+team+"/team-emails", o, c.body)
		var body struct {
			Error string `json:"error"`
			Field string `json:"field"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		wantCode := "invalid"
		if c.status == http.StatusRequestEntityTooLarge {
			wantCode = "too_large"
		}
		if w.Code != c.status || body.Error != wantCode || body.Field != c.field {
			t.Errorf("%s: %d %s, want %d %s field %q", what, w.Code, w.Body.String(), c.status, wantCode, c.field)
		}
	}
	if n := h.emailRows(team); n != 0 {
		t.Errorf("refused bodies wrote %d rows", n)
	}
}

// A demotion through the role route (ChangeMemberRoleGuarded) deletes every row sealed for the demoted admin in
// that team, and nothing else: their own rows stay, and so do the rows sealed for them in a team where they are
// still an admin. A browser with a stale view of the roles is then refused not_admin. A promotion writes nothing.
func TestTeamEmailsDemotionDeletesTheRowsSealedForTheDemotedAdminAndPromotionCreatesNone(t *testing.T) {
	h := newTEHarness(t)
	ctx := context.Background()
	o, a, b, m := h.person(), h.person(), h.person(), h.person()
	team := h.seedTeam(o, asAdmin(a), asAdmin(b), asMember(m))
	other := h.seedTeam(o, asAdmin(a), asMember(m))
	h.publish(o, a, b, m)
	h.mustPutEmails(team, m, h.emailEntry(m, o), h.emailEntry(m, a), h.emailEntry(m, b))
	h.mustPutEmails(team, o, h.emailEntry(o, a), h.emailEntry(o, b))
	h.mustPutEmails(team, a, h.emailEntry(a, o), h.emailEntry(a, b))
	h.mustPutEmails(other, m, h.emailEntry(m, a))

	change, err := h.db.ChangeMemberRoleGuarded(ctx, team, o.id, a.id, h.roleID(team, "member"))
	if err != nil || !change.Changed || change.ToRole != "member" {
		t.Fatalf("demote a: %+v, %v", change, err)
	}
	for _, c := range []struct {
		org               string
		sender, recipient *tnPerson
		want              string
	}{
		{team, m, a, "absent"}, {team, o, a, "absent"}, // sealed for the demoted admin: gone
		{team, a, o, "current"}, {team, a, b, "current"}, // sealed BY them: they are still a member who sends
		{team, m, o, "current"}, {team, m, b, "current"}, {team, o, b, "current"},
		{other, m, a, "current"}, // still an admin in the other team
	} {
		if got := h.emailState(c.org, c.sender, c.recipient); got != c.want {
			t.Errorf("%s -> %s: %s, want %s", c.sender.id[:8], c.recipient.id[:8], got, c.want)
		}
	}
	if d := h.emailDirectory(team, a); len(d.ForMe) != 0 {
		t.Errorf("the demoted admin is served %d rows", len(d.ForMe))
	}
	if got := h.emailDirectory(team, m).recipientIDs(); !slices.Equal(got, sortedIDs(o, b)) {
		t.Errorf("recipients after the demotion = %v, want the owner and the remaining admin", got)
	}
	w := h.putEmails(team, m, h.emailEntry(m, a))
	if got := refusedReasons(t, w); !mapsEqual(got, map[string]string{a.id: "not_admin"}) {
		t.Errorf("a write for the demoted admin: %d %s, want 409 not_admin", w.Code, w.Body.String())
	}

	// A promotion: nothing is written on the server; the members' browsers seal at their next visit.
	before := h.emailRows(team)
	if change, err := h.db.ChangeMemberRoleGuarded(ctx, team, o.id, m.id, h.roleID(team, "admin")); err != nil || !change.Changed {
		t.Fatalf("promote m: %+v, %v", change, err)
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_emails WHERE organization_id = $1 AND recipient_id = $2`, team, m.id); n != 0 || h.emailRows(team) != before {
		t.Errorf("a promotion changed the rows: %d sealed for the new admin, %d rows (was %d)", n, h.emailRows(team), before)
	}
	if got := h.emailDirectory(team, o).recipientIDs(); !slices.Contains(got, m.id) {
		t.Errorf("recipients after the promotion = %v, want the new admin listed", got)
	}
	h.mustPutEmails(team, o, h.emailEntry(o, m))
}

// An ownership transfer makes the old owner a member, so the rows sealed for them go, both on the customer's
// path (TransferOwnershipGuarded) and on Warden's (PromoteAdminToOwner); the new owner, an admin before, keeps
// the rows sealed for them.
func TestTeamEmailsOwnershipTransferDeletesTheRowsSealedForTheOldOwner(t *testing.T) {
	h := newTEHarness(t)
	ctx := context.Background()
	o, a, m := h.person(), h.person(), h.person()
	customer := h.seedTeam(o, asAdmin(a), asMember(m))
	operator := h.seedTeam(o, asAdmin(a), asMember(m))
	h.publish(o, a, m)
	for _, team := range []string{customer, operator} {
		h.mustPutEmails(team, m, h.emailEntry(m, o), h.emailEntry(m, a))
		h.mustPutEmails(team, a, h.emailEntry(a, o))
		h.mustPutEmails(team, o, h.emailEntry(o, a))
	}

	if _, err := h.db.TransferOwnershipGuarded(ctx, customer, o.id, a.id); err != nil {
		t.Fatalf("the customer's transfer: %v", err)
	}
	if _, err := h.db.PromoteAdminToOwner(ctx, operator, a.id); err != nil {
		t.Fatalf("Warden's promotion: %v", err)
	}
	for _, team := range []string{customer, operator} {
		for _, c := range []struct {
			sender, recipient *tnPerson
			want              string
		}{
			{m, o, "absent"}, {a, o, "absent"}, // sealed for the old owner, a member now
			{m, a, "current"}, {o, a, "current"}, // sealed for the new owner
		} {
			if got := h.emailState(team, c.sender, c.recipient); got != c.want {
				t.Errorf("%s: %s -> %s: %s, want %s", team[:8], c.sender.id[:8], c.recipient.id[:8], got, c.want)
			}
		}
		if d := h.emailDirectory(team, o); len(d.ForMe) != 0 {
			t.Errorf("%s: the old owner is served %d rows", team[:8], len(d.ForMe))
		}
	}
}

// Leaving (or being removed: both are DeleteOrgMember) deletes the rows sealed FOR the person; the rows they
// sealed for the owners and admins are stamped and still served to them (R75: kept twelve months, like names); a
// rejoin clears the stamp without any write.
func TestTeamEmailsDepartureDeletesRowsForTheLeaverKeepsTheirsAndARejoinClearsTheStamp(t *testing.T) {
	h := newTEHarness(t)
	ctx := context.Background()
	o, a, m := h.person(), h.person(), h.person()
	team := h.seedTeam(o, asAdmin(a), asMember(m))
	h.publish(o, a, m)
	aToO, mToO := h.emailEntry(a, o), h.emailEntry(m, o)
	h.mustPutEmails(team, m, mToO, h.emailEntry(m, a))
	h.mustPutEmails(team, a, aToO)
	h.mustPutEmails(team, o, h.emailEntry(o, a))

	if err := h.db.DeleteOrgMember(ctx, team, a.id); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		sender, recipient *tnPerson
		want              string
	}{
		{m, a, "absent"}, {o, a, "absent"}, // sealed for the leaver: gone with the membership
		{a, o, "kept"},    // sealed by the leaver: kept and stamped
		{m, o, "current"}, // between two members
	} {
		if got := h.emailState(team, c.sender, c.recipient); got != c.want {
			t.Errorf("%s -> %s: %s, want %s", c.sender.id[:8], c.recipient.id[:8], got, c.want)
		}
	}
	if w := h.do(http.MethodGet, "/api/v1/organizations/"+team+"/team-emails", a, nil); w.Code != http.StatusNotFound {
		t.Errorf("the former member reads the directory: %d", w.Code)
	}
	if err := h.db.DeleteOrgMember(ctx, team, m.id); err != nil {
		t.Fatal(err)
	}
	if h.emailState(team, m, o) != "kept" {
		t.Errorf("m -> o after m left: %s, want kept", h.emailState(team, m, o))
	}
	do := h.emailDirectory(team, o)
	if !bytes.Equal(do.forMeFrom(a), aToO["sealed"].([]byte)) || !bytes.Equal(do.forMeFrom(m), mToO["sealed"].([]byte)) {
		t.Error("the owner is not served the former members' kept rows")
	}

	// a comes back as an admin: a fresh membership row (as an invite accept writes) clears the stamp at once.
	if _, err := h.db.DB().Exec(`INSERT INTO organization_members (user_id, organization_id, role_id, joined_at) VALUES ($1, $2, $3, now())`,
		a.id, team, h.roleID(team, "admin")); err != nil {
		t.Fatalf("rejoin: %v", err)
	}
	if h.emailState(team, a, o) != "current" {
		t.Errorf("after the rejoin: a -> o %s, want current", h.emailState(team, a, o))
	}
}

// pgBlockedBy reports whether any backend waits on a lock the backend pid holds.
func (h *teHarness) pgBlockedBy(pid int) bool {
	h.t.Helper()
	var n int
	if err := h.db.DB().QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&n); err != nil {
		h.t.Fatalf("pg_blocking_pids: %v", err)
	}
	return n > 0
}

// pgBlocked reports whether the backend pid waits on someone's lock.
func (h *teHarness) pgBlocked(pid int) bool {
	h.t.Helper()
	var n int
	if err := h.db.DB().QueryRow(`SELECT cardinality(pg_blocking_pids($1))`, pid).Scan(&n); err != nil {
		h.t.Fatalf("pg_blocking_pids: %v", err)
	}
	return n > 0
}

// waitFor polls cond until it holds (true) or done closes first (false), for 10 seconds at most.
func waitFor(t *testing.T, what string, cond func() bool, done <-chan struct{}) bool {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if cond() {
			return true
		}
		select {
		case <-done:
			return false
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: neither happened within 10 s", what)
		}
	}
}

func backendPID(t *testing.T, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) int {
	t.Helper()
	var pid int
	if err := q.QueryRowContext(context.Background(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("pg_backend_pid: %v", err)
	}
	return pid
}

// A write for an admin racing that admin's demotion ends with no row sealed for them, whichever takes the
// recipient's membership first (design §16.3):
//
//   - the write first: it holds the membership FOR SHARE while it finishes, so the demotion waits, then finds the
//     row and its trigger deletes it;
//   - the demotion first: the write's FOR SHARE waits for it, then sees the new role and refuses not_admin.
//
// The demotion is a plain UPDATE of role_id, the shape FOR SHARE exists for (FOR NO KEY UPDATE, which FOR KEY
// SHARE would not block): today's three role paths lock every membership of the team FOR UPDATE first, which
// would wait for either lock, and the third case runs the role route itself to show that. The write is held
// between its role check and its insert by a lock on the sender's key row, which it takes next.
func TestTeamEmailsAWriteRacingADemotionLeavesNoRowForTheDemoted(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*teHarness, string, *tnPerson, *tnPerson, *tnPerson) {
		h := newTEHarness(t)
		o, a, m := h.person(), h.person(), h.person()
		team := h.seedTeam(o, asAdmin(a), asMember(m))
		h.publish(o, a, m)
		return h, team, o, a, m
	}
	// demote is the plain UPDATE, with the member role's id resolved beforehand (it may run off the test goroutine).
	demote := func(q interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}, team string, a *tnPerson, memberRole string) error {
		_, err := q.ExecContext(ctx, `UPDATE organization_members SET role_id = $3 WHERE organization_id = $1 AND user_id = $2`,
			team, a.id, memberRole)
		return err
	}

	t.Run("the write first, a plain UPDATE", func(t *testing.T) {
		h, team, _, a, m := setup(t)
		held := h.holdAWrite(t, team, m, a)
		demoter, err := h.db.DB().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer demoter.Close()
		demoterPID := backendPID(t, demoter)
		memberRole := h.roleID(team, "member")
		var demoteErr error
		demoted := make(chan struct{})
		go func() {
			defer close(demoted)
			demoteErr = demote(demoter, team, a, memberRole)
		}()
		waited := waitFor(t, "the demotion waits, or finishes", func() bool { return h.pgBlocked(demoterPID) }, demoted)
		held.release()
		<-held.done
		<-demoted
		if demoteErr != nil {
			t.Fatalf("the demotion: %v", demoteErr)
		}
		t.Logf("the demotion waited for the write: %v", waited)
		if held.w.Code != http.StatusNoContent {
			t.Errorf("the write, which checked the role first: %d %s, want 204", held.w.Code, held.w.Body.String())
		}
		if got := h.emailState(team, m, a); got != "absent" {
			t.Errorf("a row sealed for the demoted admin is %s, want absent", got)
		}
	})

	t.Run("the demotion first, a plain UPDATE", func(t *testing.T) {
		h, team, _, a, m := setup(t)
		tx, err := h.db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		demoterPID := backendPID(t, tx)
		if err := demote(tx, team, a, h.roleID(team, "member")); err != nil {
			t.Fatalf("the demotion: %v", err)
		}
		entry := h.emailEntry(m, a)
		putDone := make(chan struct{})
		var w *httptest.ResponseRecorder
		go func() {
			defer close(putDone)
			w = h.putEmails(team, m, entry)
		}()
		waited := waitFor(t, "the write waits for the demotion, or finishes", func() bool { return h.pgBlockedBy(demoterPID) }, putDone)
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit the demotion: %v", err)
		}
		<-putDone
		t.Logf("the write waited for the demotion: %v", waited)
		if got := refusedReasons(t, w); !mapsEqual(got, map[string]string{a.id: "not_admin"}) {
			t.Errorf("the write after the demotion: %d %s, want 409 not_admin", w.Code, w.Body.String())
		}
		if got := h.emailState(team, m, a); got != "absent" {
			t.Errorf("a row sealed for the demoted admin is %s, want absent", got)
		}
	})

	t.Run("the write first, the role route", func(t *testing.T) {
		h, team, o, a, m := setup(t)
		held := h.holdAWrite(t, team, m, a)
		memberRole := h.roleID(team, "member")
		var changeErr error
		changed := make(chan struct{})
		go func() {
			defer close(changed)
			_, changeErr = h.db.ChangeMemberRoleGuarded(ctx, team, o.id, a.id, memberRole)
		}()
		waited := waitFor(t, "the role route waits for the write, or finishes", func() bool { return h.pgBlockedBy(held.pid) }, changed)
		held.release()
		<-held.done
		<-changed
		if changeErr != nil {
			t.Fatalf("the role route: %v", changeErr)
		}
		t.Logf("the role route waited for the write: %v", waited)
		if held.w.Code != http.StatusNoContent {
			t.Errorf("the write, which checked the role first: %d %s, want 204", held.w.Code, held.w.Body.String())
		}
		if got := h.emailState(team, m, a); got != "absent" {
			t.Errorf("a row sealed for the demoted admin is %s, want absent", got)
		}
	})
}

// heldWrite is a sender's write in flight, held between its role check and its insert.
type heldWrite struct {
	pid     int           // the write's backend
	release func()        // lets it go on
	done    chan struct{} // closed when it has answered
	w       *httptest.ResponseRecorder
}

// holdAWrite starts sender's write for recipient and holds it after its role check: a lock on the sender's key
// row, which the write takes next, keeps it waiting until release.
func (h *teHarness) holdAWrite(t *testing.T, team string, sender, recipient *tnPerson) *heldWrite {
	t.Helper()
	ctx := context.Background()
	holder, err := h.db.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	holderPID := backendPID(t, holder)
	tx, err := holder.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM team_identity_keys WHERE user_id = $1 FOR UPDATE`, sender.id); err != nil {
		t.Fatal(err)
	}
	entry := h.emailEntry(sender, recipient)
	held := &heldWrite{done: make(chan struct{}), release: func() { _ = tx.Rollback(); _ = holder.Close() }}
	t.Cleanup(held.release)
	go func() {
		defer close(held.done)
		held.w = h.putEmails(team, sender, entry)
	}()
	if !waitFor(t, "the write waits on the key rows, or finishes", func() bool { return h.pgBlockedBy(holderPID) }, held.done) {
		t.Fatalf("the write finished before it reached the key rows: %d %s", held.w.Code, held.w.Body.String())
	}
	if err := h.db.DB().QueryRow(`SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, holderPID).Scan(&held.pid); err != nil {
		t.Fatalf("the held write's backend: %v", err)
	}
	return held
}

// The erase step removes the key and every email row to or from the person, in every team, kept rows included,
// and reports the counts beside the names'.
func TestTeamEmailsEraseRemovesBothDirectionsAndReportsTheCounts(t *testing.T) {
	h := newTEHarness(t)
	o, a, m := h.person(), h.person(), h.person()
	team, left := h.seedTeam(o, asAdmin(a), asMember(m)), h.seedTeam(o, asAdmin(a))
	h.publish(o, a, m)
	h.mustPutEmails(team, a, h.emailEntry(a, o))
	h.mustPutEmails(team, m, h.emailEntry(m, a), h.emailEntry(m, o))
	h.mustPutEmails(team, o, h.emailEntry(o, a))
	h.mustPutEmails(left, a, h.emailEntry(a, o))
	if err := h.db.DeleteOrgMember(context.Background(), left, a.id); err != nil {
		t.Fatal(err)
	}
	if h.emailState(left, a, o) != "kept" {
		t.Fatal("setup: a's row in the team a left is not kept")
	}

	code, body := callErase(t, h.db, a.id)
	if code != http.StatusOK {
		t.Fatalf("erase: %d %v", code, body)
	}
	erased, _ := body["erased"].(map[string]any)
	if erased["team_identity_keys"] != 1.0 || erased["team_sealed_emails_sent"] != 2.0 || erased["team_sealed_emails_received"] != 2.0 {
		t.Errorf("erase counts = %v, want 1 key, 2 emails sent (one kept), 2 received", erased)
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_emails WHERE sender_id = $1 OR recipient_id = $1`, a.id); n != 0 {
		t.Errorf("%d email rows to or from the erased person survive", n)
	}
	if h.emailState(team, m, o) != "current" {
		t.Error("the erase touched a row between two other people")
	}
}

// A key reset deletes every email row to or from the person, in every team, kept rows included, as it does
// their names: each names the old key.
func TestTeamEmailsKeyResetDeletesEveryRowInBothDirections(t *testing.T) {
	h := newTEHarness(t)
	o, a, m := h.person(), h.person(), h.person()
	team, left := h.seedTeam(o, asAdmin(a), asMember(m)), h.seedTeam(o, asAdmin(a))
	h.publish(o, a, m)
	h.mustPutEmails(team, a, h.emailEntry(a, o))
	h.mustPutEmails(team, m, h.emailEntry(m, a), h.emailEntry(m, o))
	h.mustPutEmails(left, a, h.emailEntry(a, o))
	if err := h.db.DeleteOrgMember(context.Background(), left, a.id); err != nil {
		t.Fatal(err)
	}

	fresh := *a
	fresh.key, fresh.pub = newTNKey(t)
	fresh.keyID, fresh.envelope = teamnames.KeyID(fresh.pub), tnEnvelope(t, fresh.key, a.tagSecret)
	if w := h.do(http.MethodPut, "/api/v1/me/team-key", &fresh, h.keyBody(&fresh, h.reauth.mint(a.id))); w.Code != http.StatusOK {
		t.Fatalf("reset: %d %s", w.Code, w.Body.String())
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_emails WHERE sender_id = $1 OR recipient_id = $1`, a.id); n != 0 {
		t.Errorf("%d email rows to or from a survive the reset", n)
	}
	if h.emailState(team, m, o) != "current" {
		t.Error("the reset touched a row between two other people")
	}
	// The members' browsers seal again to the new key.
	h.mustPutEmails(team, m, h.emailEntry(m, &fresh))
}

// Deleting a team removes its email rows, current and kept alike.
func TestTeamEmailsTeamDeletionRemovesCurrentAndKeptRows(t *testing.T) {
	h := newTEHarness(t)
	o, a, m := h.person(), h.person(), h.person()
	team := h.seedTeam(o, asAdmin(a), asMember(m))
	h.publish(o, a, m)
	h.mustPutEmails(team, m, h.emailEntry(m, o), h.emailEntry(m, a))
	h.mustPutEmails(team, o, h.emailEntry(o, a))
	if err := h.db.DeleteOrgMember(context.Background(), team, m.id); err != nil {
		t.Fatal(err)
	}
	if h.emailState(team, m, o) != "kept" {
		t.Fatal("setup: no kept row")
	}
	if _, err := DeleteTeamCascade(context.Background(), TeamDeleteDeps{DB: h.db}, team, TeamDeleteOpts{AuditReason: "test"}); err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	t.Cleanup(func() { _, _ = h.db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, team) })
	if n := h.emailRows(team); n != 0 {
		t.Errorf("%d email rows of a deleted team survive", n)
	}
}

// pulse_team_emails_writes_total counts each write by its outcome, and the names counter does not move.
func TestTeamEmailsWritesAreCountedByOutcome(t *testing.T) {
	h := newTEHarness(t)
	o, a, m := h.person(), h.person(), h.person()
	team := h.seedTeam(o, asAdmin(a), asMember(m))
	h.publish(o, a, m)
	read := func() (map[string]float64, float64) {
		out := map[string]float64{}
		for _, o := range metrics.TeamEmailsWriteOutcomes {
			out[o] = testutil.ToFloat64(metrics.TeamEmailsWritesTotal.WithLabelValues(o))
		}
		var names float64
		for _, o := range metrics.TeamNamesWriteOutcomes {
			names += testutil.ToFloat64(metrics.TeamNamesWritesTotal.WithLabelValues(o))
		}
		return out, names
	}
	before, namesBefore := read()
	h.mustPutEmails(team, m, h.emailEntry(m, o)) // ok
	h.putEmails(team, o, h.emailEntry(o, m))     // not_admin
	stale := h.emailEntry(m, a)
	stale["recipient_key_id"] = randomBytes(t, 32)
	h.putEmails(team, m, stale)                                                // stale_key
	h.do(http.MethodPut, "/api/v1/organizations/"+team+"/team-emails", m, "{") // invalid
	h.do(http.MethodDelete, "/api/v1/me/team-emails", m, nil)                  // ok
	after, namesAfter := read()
	want := map[string]float64{"ok": 2, "not_admin": 1, "stale_key": 1, "invalid": 1}
	for _, o := range metrics.TeamEmailsWriteOutcomes {
		if got := after[o] - before[o]; got != want[o] {
			t.Errorf("writes{outcome=%q} rose by %v, want %v", o, got, want[o])
		}
	}
	if namesAfter != namesBefore {
		t.Errorf("the team-names writes counter moved by %v on email writes", namesAfter-namesBefore)
	}
}

// The directory serves the key of every person it names and of nobody else: each recipient, and each sender of a
// row for the caller, a former member's while a row of theirs is kept for the caller. That former member's key
// comes from the email rows alone: one who never set a name has no name row for the team-names directory to
// follow, and is still openable here.
func TestTeamEmailsDirectoryServesTheKeyOfEveryPersonItNamesAndNobodyElse(t *testing.T) {
	h := newTEHarness(t)
	o, a, m, bystander, former, keyless := h.person(), h.person(), h.person(), h.person(), h.person(), h.person()
	team := h.seedTeam(o, asAdmin(a), asMember(m), asMember(bystander), asMember(former), asAdmin(keyless))
	h.publish(o, a, m, bystander, former)                  // the keyless admin publishes none
	h.mustPutEmails(team, former, h.emailEntry(former, a)) // and never a name
	h.mustPutEmails(team, m, h.emailEntry(m, o))
	if err := h.db.DeleteOrgMember(context.Background(), team, former.id); err != nil {
		t.Fatal(err)
	}
	if h.emailState(team, former, a) != "kept" {
		t.Fatal("setup: the former member's row for the admin is not kept")
	}

	da := h.emailDirectory(team, a)
	if da.forMeFrom(former) == nil {
		t.Fatal("the admin is not served the former member's kept row")
	}
	assertKeysOf(t, "the admin (recipient: the owner; a kept row from the former member)", da, o, former)
	if h.directory(team, a).keyOf(former.id) != nil {
		t.Error("the team-names directory serves the former member's key with no name row of theirs kept: this test no longer shows the email directory is needed")
	}
	assertKeysOf(t, "the owner (recipient: the admin; a row from a member)", h.emailDirectory(team, o), a, m)
	dm := h.emailDirectory(team, m)
	if len(dm.ForMe) != 0 {
		t.Fatalf("a member is served %d rows", len(dm.ForMe))
	}
	assertKeysOf(t, "a member (recipients only)", dm, o, a)
	assertKeysOf(t, "another member (recipients only)", h.emailDirectory(team, bystander), o, a)

	// The former member takes their address back: their key leaves the admin's directory with their last row.
	if w := h.do(http.MethodDelete, "/api/v1/me/team-emails", former, nil); w.Code != http.StatusNoContent {
		t.Fatalf("the former member withdraws: %d %s", w.Code, w.Body.String())
	}
	assertKeysOf(t, "the admin, once the kept row is gone", h.emailDirectory(team, a), o)
}

// With no feature flag configured anywhere, no Unleash rule at all: the routes take none, mounted as cmd/server
// mounts them with only their store and the re-auth consumer. A person publishes their first key while they are
// in no team; in a team both team routes then answer them, their rows land and are served, and a reset with its
// proof takes their rows with the old key.
func TestTeamEmailsTeamRoutesAndTheKeyRoutesAnswerWithNoFlagConfigured(t *testing.T) {
	h := newTEHarness(t)
	o, p := h.person(), h.person()

	w := h.do(http.MethodGet, "/api/v1/me/team-key", p, nil)
	if w.Code != http.StatusNotFound || errorCode(t, w) != "no_key" {
		t.Fatalf("GET /me/team-key before a key, in no team: %d %s, want 404 no_key", w.Code, w.Body.String())
	}
	h.publish(o, p)
	if w := h.do(http.MethodGet, "/api/v1/me/team-key", p, nil); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"key_id"`)) {
		t.Errorf("GET /me/team-key after the key: %d %s", w.Code, w.Body.String())
	}

	team := h.seedTeam(o, asMember(p))
	h.mustPut(team, p, h.entry(team, p, o, "P"))
	if d := h.directory(team, o); len(d.ForMe) != 1 || d.ForMe[0].SenderID != p.id || !bytes.Equal(d.keyOf(p.id), p.pub) {
		t.Errorf("the owner's names directory: %d rows for them, want the member's with the member's key", len(d.ForMe))
	}
	entry := h.emailEntry(p, o)
	h.mustPutEmails(team, p, entry)
	do := h.emailDirectory(team, o)
	if !bytes.Equal(do.forMeFrom(p), entry["sealed"].([]byte)) {
		t.Error("the owner is not served the member's email row")
	}
	assertKeysOf(t, "the owner", do, p)
	assertKeysOf(t, "the member", h.emailDirectory(team, p), o)

	fresh := *p
	fresh.key, fresh.pub = newTNKey(t)
	fresh.keyID, fresh.envelope = teamnames.KeyID(fresh.pub), tnEnvelope(t, fresh.key, p.tagSecret)
	if w := h.do(http.MethodPut, "/api/v1/me/team-key", &fresh, h.keyBody(&fresh, h.reauth.mint(p.id))); w.Code != http.StatusOK {
		t.Errorf("PUT /me/team-key: %d %s", w.Code, w.Body.String())
	}
	if h.emailState(team, p, o) != "absent" || h.rowState(team, p, o) != "absent" {
		t.Errorf("after the reset: email row %s, name row %s; want both absent (sealed with the old key)",
			h.emailState(team, p, o), h.rowState(team, p, o))
	}
}

// DELETE /me/team-emails withdraws every email row the caller sealed, in every team, a kept row in a team they
// left included; rows sealed FOR the caller, other senders' rows and the caller's name rows are not its to
// delete.
func TestTeamEmailsClearWithdrawsEverySentRowInEveryTeam(t *testing.T) {
	h := newTEHarness(t)
	o, a, m := h.person(), h.person(), h.person()
	team, left := h.seedTeam(o, asAdmin(a), asMember(m)), h.seedTeam(o, asAdmin(a))
	h.publish(o, a, m)
	h.mustPutEmails(team, a, h.emailEntry(a, o))
	h.mustPutEmails(team, o, h.emailEntry(o, a))
	h.mustPutEmails(team, m, h.emailEntry(m, o), h.emailEntry(m, a))
	h.mustPutEmails(left, a, h.emailEntry(a, o))
	h.mustPut(team, a, h.entry(team, a, o, "A")) // a name row of the caller's
	if err := h.db.DeleteOrgMember(context.Background(), left, a.id); err != nil {
		t.Fatal(err)
	}
	if h.emailState(left, a, o) != "kept" {
		t.Fatal("setup: the caller's row in the team they left is not kept")
	}

	if w := h.do(http.MethodDelete, "/api/v1/me/team-emails", a, nil); w.Code != http.StatusNoContent {
		t.Fatalf("withdraw: %d %s", w.Code, w.Body.String())
	}
	if n := h.count(`SELECT count(*) FROM team_sealed_emails WHERE sender_id = $1`, a.id); n != 0 {
		t.Errorf("%d of the caller's email rows survive the withdrawal", n)
	}
	for _, c := range []struct {
		sender, recipient *tnPerson
	}{{o, a}, {m, o}, {m, a}} {
		if got := h.emailState(team, c.sender, c.recipient); got != "current" {
			t.Errorf("%s -> %s: %s, want current (not the caller's row)", c.sender.id[:8], c.recipient.id[:8], got)
		}
	}
	if h.rowState(team, a, o) != "current" {
		t.Error("withdrawing the address deleted the caller's name row")
	}
	if w := h.do(http.MethodDelete, "/api/v1/me/team-emails", a, nil); w.Code != http.StatusNoContent {
		t.Errorf("a second withdrawal: %d, want 204", w.Code)
	}
}
