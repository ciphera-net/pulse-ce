//go:build !community

package api

// The broadcast send path had NO test. That is how a handler that reached
// nobody, answered 201, and reported {"sent":0} survived to production.
//
// Phase 5 repointed the path: pulse no longer produces one event per org, it
// posts ONE broadcast to iris and maps the answer. The tests keep their names
// and their questions — the stub simply moved to the new surface, and now
// ASSERTS the frozen wire rather than accepting whatever arrives.
//
// Integration; self-skips without TEST_DATABASE_URL.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// wireBroadcastRequest is the frozen POST /internal/v1/admin/broadcasts body,
// HAND-TYPED here on purpose.
//
// 🔴 Do not "simplify" this by decoding into iris.AdminBroadcastRequest. The
// stub decodes with DisallowUnknownFields exactly as iris does, and that check
// is only worth anything if the two shapes are written down independently:
// decoding the request into the very struct that produced it can never
// disagree with it. The ErrorBody lesson in internal/iris/client.go is the same
// lesson — a hand-typed guess at somebody else's wire is a bug, a hand-typed
// COPY of a frozen contract is a test.
type wireBroadcastRequest struct {
	Kind               string     `json:"kind"`
	Title              string     `json:"title"`
	Body               string     `json:"body"`
	Audience           string     `json:"audience"`
	OrgIDs             []string   `json:"org_ids"`
	OperatorRecipients []string   `json:"operator_recipients"`
	UserIDs            []string   `json:"user_ids"`
	OperatorID         string     `json:"operator_id"`
	StartsAt           *time.Time `json:"starts_at"`
	EndsAt             *time.Time `json:"ends_at"`
}

// broadcastIrisStub answers the admin broadcast the way iris-api does: 201
// with per-org receipt counts taken from perOrg. It captures the ONE request
// body, so content assertions read what IRIS received — post-repoint, neither
// pulse's own tables nor a per-org produce is the record.
type broadcastIrisStub struct {
	mu     sync.Mutex
	perOrg map[string]int
	// usersLegFail makes iris answer 201 with the direct leg failed — the
	// partial outcome the status code deliberately cannot express, mirroring
	// failed_org_ids on the other leg.
	usersLegFail bool
	// wantUsers is the EXACT user_ids the handler must forward, in order.
	// It stays nil for every org-only test, which is what makes "an unknown
	// person never reaches iris" an assertion rather than an inspection: a
	// forwarded ghost fails inside the stub, on the request, not afterwards
	// on a number that could be explained away.
	wantUsers []string
	calls     int
	got       wireBroadcastRequest
	secret    string
	srv       *httptest.Server
	client    *iris.Client
}

func newBroadcastIrisStub(t *testing.T) *broadcastIrisStub {
	t.Helper()
	st := &broadcastIrisStub{perOrg: map[string]int{}}
	st.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/v1/admin/broadcasts" {
			t.Errorf("iris received %s %s, want POST /internal/v1/admin/broadcasts", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}

		var req wireBroadcastRequest
		dec := json.NewDecoder(r.Body)
		// Iris decodes with DisallowUnknownFields and 422s an unknown key. A
		// field this client invents unilaterally must fail HERE, in pulse's own
		// suite, not in production against the real service.
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			t.Errorf("broadcast body does not match the frozen contract: %v", err)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}

		st.mu.Lock()
		st.calls++
		st.got = req
		st.secret = r.Header.Get("X-Internal-Secret")
		want := make([]string, 0, len(st.perOrg))
		for org := range st.perOrg {
			want = append(want, org)
		}
		wantUsers := append([]string(nil), st.wantUsers...)
		usersLegFail := st.usersLegFail
		orgs := make([]map[string]any, 0, len(req.OrgIDs))
		total := 0
		for _, org := range req.OrgIDs { // request order, as the contract says
			n := st.perOrg[org]
			total += n
			orgs = append(orgs, map[string]any{
				"org_id": org, "recipients_resolved": n, "receipts_created": n,
			})
		}
		st.mu.Unlock()

		if st.secret == "" {
			t.Error("broadcast arrived with no X-Internal-Secret — the internal surface would 401 it")
		}
		if req.Audience != "customer" {
			t.Errorf("audience = %q, want \"customer\" — pulse only ever broadcasts the customer leg", req.Audience)
		}
		if req.OperatorID != testBroadcastOperator {
			t.Errorf("operator_id = %q, want the relayed operator %q — an unattributable broadcast is the §10a #4 defect", req.OperatorID, testBroadcastOperator)
		}
		if len(req.OperatorRecipients) != 0 {
			t.Errorf("operator_recipients = %v, want empty on a customer broadcast", req.OperatorRecipients)
		}
		got := append([]string(nil), req.OrgIDs...)
		sort.Strings(got)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("org_ids = %v, want exactly %v", got, want)
		}
		// NOT sorted, unlike org_ids: request order is part of this contract.
		// Pulse dedups the operator's list first-occurrence-wins and forwards
		// what survived, so an id appearing twice — or in the wrong place —
		// means the dedup or the ordering broke.
		if strings.Join(req.UserIDs, ",") != strings.Join(wantUsers, ",") {
			t.Errorf("user_ids = %v, want exactly %v — pulse forwards the ids it validated against organization_members, in request order, and nothing else",
				req.UserIDs, wantUsers)
		}

		// One direct receipt per addressed person, so receipts_created is the
		// SUM of both legs and a test that reads only the org half fails.
		direct := len(req.UserIDs)
		if usersLegFail {
			direct = 0
		}

		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"announcement_id":            "3f2a1c90-5b6d-4e7f-8a90-1b2c3d4e5f60",
			"orgs":                       orgs,
			"failed_org_ids":             []string{},
			"operator_receipts_created":  0,
			"direct_recipients_resolved": direct,
			"direct_receipts_created":    direct,
			"users_leg_failed":           usersLegFail,
			"receipts_created":           total + direct,
			"total_orgs":                 len(req.OrgIDs),
		})
	}))
	t.Cleanup(st.srv.Close)
	st.client = iris.New(st.srv.URL, "s")
	return st
}

func (st *broadcastIrisStub) captured() (int, wireBroadcastRequest) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.calls, st.got
}

type broadcastResp struct {
	Sent         int      `json:"sent"`
	Total        int      `json:"total"`
	Recipients   int      `json:"recipients"`
	Failed       []string `json:"failed"`
	DirectPeople int      `json:"direct_people"`
	FailedUsers  []string `json:"failed_users"`
	// UsersLegFailed is iris's own verdict on the direct leg, passed straight
	// through. It is NOT a count and NOT a third bucket of refused ids.
	UsersLegFailed bool `json:"users_leg_failed"`
}

// testBroadcastOperator is the operator every attributed test call carries —
// the internal admin surface requires X-Operator-Id on writes since §10a #4.
const testBroadcastOperator = "9b1c5a44-7d10-4b6e-9d3a-2f8e6c0a1b2d"

// postBroadcast sends the EXACT byte sequence Warden emits — built by
// marshalling a map, as Warden marshals a gin.H, rather than a hand-typed
// literal. Key order is not cosmetic here: it is why the original failure
// reported `unknown field "body"` and not `"title"`.
func postBroadcast(t *testing.T, db *database.Client, stub *broadcastIrisStub, typ string, orgIDs []string) (int, broadcastResp) {
	t.Helper()
	return postBroadcastAs(t, db, stub, typ, orgIDs, testBroadcastOperator)
}

func postBroadcastAs(t *testing.T, db *database.Client, stub *broadcastIrisStub, typ string, orgIDs []string, operatorID string) (int, broadcastResp) {
	t.Helper()
	code, out, _ := postBroadcastRaw(t, db, stub, typ, orgIDs, nil, operatorID)
	return code, out
}

// postBroadcastWithUsers is the same call with people addressed directly.
//
// 🔑 `user_ids` is added to the body ONLY when the test supplies one, so every
// org-only test above still emits the exact byte sequence Warden emits today —
// the direct leg must be invisible to a request that does not use it.
func postBroadcastWithUsers(t *testing.T, db *database.Client, stub *broadcastIrisStub, typ string, orgIDs, userIDs []string) (int, broadcastResp) {
	t.Helper()
	code, out, _ := postBroadcastRaw(t, db, stub, typ, orgIDs, userIDs, testBroadcastOperator)
	return code, out
}

// postBroadcastRaw also returns the response BYTES, for the assertions that
// have to read a KEY rather than a value: a bool decoded from a body that never
// carried it is false, exactly like one the handler set to false.
func postBroadcastRaw(t *testing.T, db *database.Client, stub *broadcastIrisStub, typ string, orgIDs, userIDs []string, operatorID string) (int, broadcastResp, []byte) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/internal/admin/notifications/broadcast",
		AdminBroadcastNotificationHandler(db, stub.client))

	payload, err := json.Marshal(map[string]any{
		"title": "Scheduled API deprecation",
		"body":  "The v0 export endpoint retires on 1 October.",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	fields := map[string]any{
		"type": typ, "payload": json.RawMessage(payload), "org_ids": orgIDs,
	}
	if len(userIDs) > 0 {
		fields["user_ids"] = userIDs
	}
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost,
		"/internal/admin/notifications/broadcast", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if operatorID != "" {
		req.Header.Set(OperatorIDHeader, operatorID)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	var out broadcastResp
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, w.Body.Bytes()
}

// THE regression. Before this change every one of these orgs errored inside
// ValidatePayload, the errors were swallowed into slog.Warn, and the handler
// answered 201 {"sent":0,"total":N}.
func TestAdminBroadcast_ReachesEveryOrganisation(t *testing.T) {
	db := dbtesting.OpenDB(t)
	stub := newBroadcastIrisStub(t)

	var orgIDs []string
	wantRecipients := 0
	for i := 0; i < 3; i++ {
		orgID := dbtesting.SeedOrg(t, db)
		// Two members in one org, one in the others — so `recipients` and
		// `sent` are DIFFERENT numbers and a test that conflates them fails.
		members := 1
		if i == 0 {
			members = 2
		}
		for j := 0; j < members; j++ {
			dbtesting.SeedOrgMember(t, db, orgID, "owner")
		}
		stub.perOrg[orgID] = members
		wantRecipients += members
		orgIDs = append(orgIDs, orgID)
	}

	code, got := postBroadcast(t, db, stub, "system_announcement", orgIDs)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", code)
	}
	if got.Sent != len(orgIDs) || got.Total != len(orgIDs) {
		t.Errorf("sent/total = %d/%d, want %d/%d — the payload contract is broken again",
			got.Sent, got.Total, len(orgIDs), len(orgIDs))
	}
	if len(got.Failed) != 0 {
		t.Errorf("failed = %v, want empty", got.Failed)
	}
	// The number that actually means "a person will see this".
	if got.Recipients != wantRecipients {
		t.Errorf("recipients = %d, want %d", got.Recipients, wantRecipients)
	}
	if got.Recipients == got.Sent {
		t.Errorf("recipients (%d) equals sent (%d) — the fixture no longer distinguishes organisations from people, so it cannot catch a fan-out that reaches nobody",
			got.Recipients, got.Sent)
	}

	// And the content really travelled, rather than a broadcast existing with
	// an empty title: post-repoint the record is what IRIS received, so the
	// assertion reads the stub's capture — the wire, not a local row. It is
	// ONE call now, carrying the content as data.
	calls, wire := stub.captured()
	if calls != 1 {
		t.Fatalf("iris saw %d broadcast calls, want exactly 1 — the fan-out is iris's job now", calls)
	}
	if wire.Kind != "announcement" {
		t.Errorf("kind = %q, want \"announcement\"", wire.Kind)
	}
	if wire.Title != "Scheduled API deprecation" {
		t.Errorf("sent title = %v, want the operator's title", wire.Title)
	}
	if wire.Body != "The v0 export endpoint retires on 1 October." {
		t.Errorf("sent body = %v, want the operator's body", wire.Body)
	}

	// §10a #4: every REACHED org gets its own org.broadcast_sent audit row,
	// attributed to the operator the console relayed. Assert the rows, not
	// the status code — the GrantPlan rule.
	for i, orgID := range orgIDs {
		var n int
		if err := db.DB().QueryRow(
			`SELECT count(*) FROM org_audit_log WHERE org_id = $1 AND action = 'org.broadcast_sent' AND actor_id = $2`,
			orgID, testBroadcastOperator).Scan(&n); err != nil {
			t.Fatalf("audit count query: %v", err)
		}
		if n != 1 {
			t.Errorf("org %s has %d org.broadcast_sent audit rows for the operator, want 1", orgID, n)
		}
		// The row records THIS org's own reach, not the broadcast's sum —
		// iris reports per-org numbers, so an org of two and an org of one
		// must not both be recorded as four.
		var recorded int
		if err := db.DB().QueryRow(
			`SELECT (payload->>'recipients')::int FROM org_audit_log
			  WHERE org_id = $1 AND action = 'org.broadcast_sent'`, orgID).Scan(&recorded); err != nil {
			t.Fatalf("audit payload query: %v", err)
		}
		if want := stub.perOrg[orgID]; recorded != want {
			t.Errorf("org %s audit row records %d recipients, want its OWN %d (i=%d)", orgID, recorded, want, i)
		}
	}
}

// The n−1 of §10a #4: an unattributable call must not broadcast and leave no
// author. No operator header → 400, NOTHING sent to iris, no audit row.
func TestAdminBroadcast_DoesNotProduceWithoutAnOperator(t *testing.T) {
	db := dbtesting.OpenDB(t)
	stub := newBroadcastIrisStub(t)
	orgID := dbtesting.SeedOrg(t, db)
	dbtesting.SeedOrgMember(t, db, orgID, "owner")
	stub.perOrg[orgID] = 1

	code, _ := postBroadcastAs(t, db, stub, "system_announcement", []string{orgID}, "")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 when %s is missing", code, OperatorIDHeader)
	}
	if calls, _ := stub.captured(); calls != 0 {
		t.Fatalf("THE BROADCAST WENT OUT ANYWAY: %d calls reached iris from a request with no resolvable operator", calls)
	}
	var n int
	if err := db.DB().QueryRow(
		`SELECT count(*) FROM org_audit_log WHERE org_id = $1 AND action = 'org.broadcast_sent'`, orgID).Scan(&n); err != nil {
		t.Fatalf("audit count query: %v", err)
	}
	if n != 0 {
		t.Errorf("audit rows = %d, want 0 — nothing happened, nothing may be recorded", n)
	}
}

// system_maintenance failed for its own reason (it required starts_at/ends_at).
// The composer collects no dates, so the shape that actually ships is
// title+body with no window, and it must pass.
func TestAdminBroadcast_MaintenanceWithoutAWindow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	stub := newBroadcastIrisStub(t)
	orgID := dbtesting.SeedOrg(t, db)
	dbtesting.SeedOrgMember(t, db, orgID, "owner")
	stub.perOrg[orgID] = 1

	code, got := postBroadcast(t, db, stub, "system_maintenance", []string{orgID})
	if code != http.StatusCreated || got.Sent != 1 {
		t.Fatalf("status/sent = %d/%d, want 201/1 (are StartsAt/EndsAt still *time.Time?)", code, got.Sent)
	}
	if got.Recipients != 1 {
		t.Errorf("recipients = %d, want 1", got.Recipients)
	}
	// The type→kind map is the one piece of translation this handler still
	// owns; an omitted window must travel as an omitted window, not as
	// year-one timestamps.
	_, wire := stub.captured()
	if wire.Kind != "maintenance" {
		t.Errorf("kind = %q, want \"maintenance\" for system_maintenance", wire.Kind)
	}
	if wire.StartsAt != nil || wire.EndsAt != nil {
		t.Errorf("window = %v/%v, want both absent when the composer collected no dates", wire.StartsAt, wire.EndsAt)
	}
}

// A broadcast to an org with no members reaches nobody. `sent` cannot express
// that — only `recipients` can, and it is what Warden's toast must read.
func TestAdminBroadcast_MemberlessOrgIsSentButReachesNobody(t *testing.T) {
	db := dbtesting.OpenDB(t)
	stub := newBroadcastIrisStub(t)
	orgID := dbtesting.SeedOrg(t, db) // deliberately no members
	stub.perOrg[orgID] = 0

	code, got := postBroadcast(t, db, stub, "system_announcement", []string{orgID})
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", code)
	}
	if got.Sent != 1 {
		t.Errorf("sent = %d, want 1 — the announcement is created regardless", got.Sent)
	}
	if got.Recipients != 0 {
		t.Errorf("recipients = %d, want 0 — this is the case `sent` structurally cannot report", got.Recipients)
	}
}

// An org that cannot be broadcast to must land in `failed` rather than
// vanishing into a slog.Warn the console never sees.
//
// ⚠️ The bad id is a NON-UUID, and that distinction is load-bearing in a
// second way since the repoint. Iris rejects the WHOLE request on one
// unparseable org id, so if pulse forwarded it, one typo in the console would
// cost every other org its announcement. The non-uuid must therefore never
// reach the stub at all — it is filtered here, deterministically, and the good
// org is still delivered.
func TestAdminBroadcast_ReportsFailedOrganisations(t *testing.T) {
	db := dbtesting.OpenDB(t)
	stub := newBroadcastIrisStub(t)
	good := dbtesting.SeedOrg(t, db)
	dbtesting.SeedOrgMember(t, db, good, "owner")
	stub.perOrg[good] = 1
	bad := "not-a-uuid"
	// A NON-CANONICAL uuid form: uuid.Parse accepts it, iris's isUUID does
	// not. It must fail the pre-filter here — forwarded, it would make iris
	// reject the WHOLE request as terminal and cost the good org its copy.
	braced := "{" + good + "}"

	code, got := postBroadcast(t, db, stub, "system_announcement", []string{good, bad, braced})
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", code)
	}
	if got.Total != 3 {
		t.Errorf("total = %d, want 3", got.Total)
	}
	if got.Sent != 1 {
		t.Errorf("sent = %d, want 1 — one org is unknown, one is non-canonical", got.Sent)
	}
	if len(got.Failed) != 2 || got.Failed[0] != bad || got.Failed[1] != braced {
		t.Errorf("failed = %v, want [%s %s] — a partial broadcast must be diagnosable from the response", got.Failed, bad, braced)
	}
	if got.Sent >= got.Total {
		t.Error(fmt.Sprintf("sent (%d) >= total (%d) on a partial broadcast — Warden's toast would report success", got.Sent, got.Total))
	}
	// The stub asserts org_ids EXACTLY equals its perOrg keys, so a forwarded
	// non-uuid fails there; this pins the other half — the good org still went.
	calls, wire := stub.captured()
	if calls != 1 || len(wire.OrgIDs) != 1 || wire.OrgIDs[0] != good {
		t.Errorf("iris saw %d calls with org_ids %v, want 1 call for [%s]", calls, wire.OrgIDs, good)
	}
}

// An iris TERMINAL refusal (a contract violation — over-long title, inverted
// window) surfaces as a 502 carrying iris's own reason. Folding it into
// 201 {sent:0} would read as "reached nobody" and send the operator to check
// the estate's health when the fix is in the request.
func TestAdminBroadcast_SurfacesATerminalRefusalNotReachedNobody(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, db)
	dbtesting.SeedOrgMember(t, db, orgID, "owner")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"code": "malformed_request", "message": "title is longer than 200 characters", "terminal": true,
			},
		})
	}))
	t.Cleanup(srv.Close)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/internal/admin/notifications/broadcast",
		AdminBroadcastNotificationHandler(db, iris.New(srv.URL, "s")))

	body, _ := json.Marshal(map[string]any{
		"type":    "system_announcement",
		"payload": json.RawMessage(`{"title":"x","body":"y"}`),
		"org_ids": []string{orgID},
	})
	req := httptest.NewRequest(http.MethodPost,
		"/internal/admin/notifications/broadcast", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(OperatorIDHeader, testBroadcastOperator)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 — a terminal refusal is not an outage", w.Code)
	}
	if !strings.Contains(w.Body.String(), "title is longer than 200 characters") {
		t.Errorf("body %q does not carry iris's reason — the operator cannot act on it", w.Body.String())
	}
	var n int
	if err := db.DB().QueryRow(
		`SELECT count(*) FROM org_audit_log WHERE org_id = $1 AND action = 'org.broadcast_sent'`, orgID).Scan(&n); err != nil {
		t.Fatalf("audit count query: %v", err)
	}
	if n != 0 {
		t.Errorf("audit rows = %d, want 0 — nothing was broadcast", n)
	}
}

// ── the direct-targeting leg ────────────────────────────────────────────────
//
// Announcements can now name people by uuid beside the organizations they fan
// out to, because somebody who matters to an announcement is not always a
// member of an organization anybody would think to select.

// auditRows counts one action's rows for an organization.
func auditRows(t *testing.T, db *database.Client, orgID, action string) int {
	t.Helper()
	var n int
	if err := db.DB().QueryRow(
		`SELECT count(*) FROM org_audit_log WHERE org_id = $1 AND action = $2`, orgID, action).Scan(&n); err != nil {
		t.Fatalf("audit count query: %v", err)
	}
	return n
}

// 🔴 THE REASON THIS VALIDATION LIVES IN PULSE. Iris does not check that a
// user_id belongs to a real person — it upserts whatever recipient it is handed
// — so a mistyped uuid would mint a ghost recipient: a receipt addressed to
// somebody who does not exist, in a register nobody will ever open. Pulse holds
// the membership mirror, so a stranger's id has to die here, before the wire.
//
// The org leg is unaffected: one bad person must not cost an organization its
// announcement, the same rule the org pre-filter follows.
func TestAdminBroadcast_UnknownPersonIsRefusedAndNeverForwarded(t *testing.T) {
	db := dbtesting.OpenDB(t)
	stub := newBroadcastIrisStub(t)

	org := dbtesting.SeedOrg(t, db)
	member := dbtesting.SeedOrgMember(t, db, org, "owner")
	stub.perOrg[org] = 1
	stub.wantUsers = nil // nothing may reach iris — the stub asserts it

	ghost := uuid.New().String() // well-formed, and a member of nothing
	// uuid.Parse accepts the braced form; iris's isUUID accepts only the
	// canonical 36. Forwarded, it would make iris reject the WHOLE request as
	// terminal — one typo costing every organisation AND every other person.
	braced := "{" + member + "}"

	code, got := postBroadcastWithUsers(t, db, stub, "system_announcement",
		[]string{org}, []string{ghost, "not-a-person", braced})
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", code)
	}
	if got.DirectPeople != 0 {
		t.Errorf("direct_people = %d, want 0 — none of these ids belongs to a member", got.DirectPeople)
	}
	want := []string{ghost, "not-a-person", braced}
	if strings.Join(got.FailedUsers, ",") != strings.Join(want, ",") {
		t.Errorf("failed_users = %v, want %v in request order — the console shows the operator the rows it excluded", got.FailedUsers, want)
	}
	// The org leg is untouched by any of it.
	if got.Sent != 1 || got.Recipients != 1 {
		t.Errorf("sent/recipients = %d/%d, want 1/1 — a refused person must not cost the organisation its announcement", got.Sent, got.Recipients)
	}
	calls, wire := stub.captured()
	if calls != 1 {
		t.Fatalf("iris saw %d calls, want 1", calls)
	}
	if len(wire.UserIDs) != 0 {
		t.Errorf("user_ids = %v reached iris — a ghost recipient is exactly what pulse's membership check exists to prevent", wire.UserIDs)
	}
	if n := auditRows(t, db, org, "org.user_notified"); n != 0 {
		t.Errorf("org.user_notified rows = %d, want 0 — nobody was notified directly", n)
	}
}

// The complement, and the audit rule the leg exists to satisfy: a person
// addressed by uuid is recorded in the audit log of EVERY organization they
// belong to, not merely the ones the operator selected. org_audit_log is the
// organization's own record of what was done to it, and one of its people
// being notified is something done to it.
//
// The person here is ALSO a member of the selected org — the mixed case the
// composer warns about, where one human receives two notifications — so the
// two legs must be counted separately and honestly.
func TestAdminBroadcast_TargetedPersonIsAuditedInEveryOrganisation(t *testing.T) {
	db := dbtesting.OpenDB(t)
	stub := newBroadcastIrisStub(t)

	selected := dbtesting.SeedOrg(t, db)
	unselected := dbtesting.SeedOrg(t, db)
	person := uuid.New().String()
	dbtesting.SeedOrgMemberAs(t, db, selected, person, "owner")
	dbtesting.SeedOrgMemberAs(t, db, unselected, person, "member")
	// A second member of the selected org, so the org leg (2) and the direct
	// leg (1) are different numbers and a test that conflates them fails.
	dbtesting.SeedOrgMember(t, db, selected, "member")
	stub.perOrg[selected] = 2
	stub.wantUsers = []string{person} // ONE entry: the duplicate below is collapsed

	code, got := postBroadcastWithUsers(t, db, stub, "system_announcement",
		[]string{selected}, []string{person, person})
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", code)
	}
	if got.DirectPeople != 1 {
		t.Errorf("direct_people = %d, want 1 — the same id twice is one person", got.DirectPeople)
	}
	if len(got.FailedUsers) != 0 {
		t.Errorf("failed_users = %v, want empty", got.FailedUsers)
	}
	if got.Sent != 1 || got.Total != 1 {
		t.Errorf("sent/total = %d/%d, want 1/1", got.Sent, got.Total)
	}
	// 2 from the organization + 1 direct. `recipients` carries BOTH legs, and
	// it is still the only number that says whether anybody will see this.
	if got.Recipients != 3 {
		t.Errorf("recipients = %d, want 3 (2 through the organisation, 1 addressed directly)", got.Recipients)
	}

	for _, orgID := range []string{selected, unselected} {
		if n := auditRows(t, db, orgID, "org.user_notified"); n != 1 {
			t.Errorf("org %s has %d org.user_notified rows, want exactly 1 — a person in two orgs is recorded in both, once each", orgID, n)
		}
		var userID, announcementID, typ string
		if err := db.DB().QueryRow(`
			SELECT payload->>'user_id', payload->>'announcement_id', payload->>'type'
			  FROM org_audit_log WHERE org_id = $1 AND action = 'org.user_notified'`,
			orgID).Scan(&userID, &announcementID, &typ); err != nil {
			t.Fatalf("audit payload query for %s: %v", orgID, err)
		}
		if userID != person {
			t.Errorf("org %s audit row names user %q, want %q", orgID, userID, person)
		}
		if announcementID != "3f2a1c90-5b6d-4e7f-8a90-1b2c3d4e5f60" {
			t.Errorf("org %s audit row names announcement %q, want the one iris minted", orgID, announcementID)
		}
		if typ != "system_announcement" {
			t.Errorf("org %s audit row records type %q, want \"system_announcement\"", orgID, typ)
		}
	}
	// The org leg keeps its own row, unchanged and separate: the two records
	// answer different questions and must not collapse into one.
	if n := auditRows(t, db, selected, "org.broadcast_sent"); n != 1 {
		t.Errorf("org.broadcast_sent rows on the selected org = %d, want 1", n)
	}
	if n := auditRows(t, db, unselected, "org.broadcast_sent"); n != 0 {
		t.Errorf("org.broadcast_sent rows = %d on an org that was never selected, want 0", n)
	}
}

// 🔴 THE BLAST-RADIUS TEST. "Empty org_ids means every active organization" is
// the rule that made a people-only send dangerous: naming one person and no
// organizations would have expanded to the entire fleet. The expansion is now
// conditioned on the RAW request naming nobody directly.
func TestAdminBroadcast_PeopleOnlySendDoesNotReachEveryOrganisation(t *testing.T) {
	db := dbtesting.OpenDB(t)
	stub := newBroadcastIrisStub(t)

	// An organization with a member exists, so the expansion has something to
	// expand TO. If it still fired, this org would appear in the forwarded
	// org_ids and the stub — which asserts org_ids exactly equals its empty
	// perOrg set — fails on the request itself.
	bystander := dbtesting.SeedOrg(t, db)
	dbtesting.SeedOrgMember(t, db, bystander, "owner")

	targeted := dbtesting.SeedOrg(t, db)
	person := uuid.New().String()
	dbtesting.SeedOrgMemberAs(t, db, targeted, person, "member")
	stub.wantUsers = []string{person}

	code, got := postBroadcastWithUsers(t, db, stub, "system_announcement", nil, []string{person})
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", code)
	}
	if got.Total != 0 || got.Sent != 0 {
		t.Errorf("total/sent = %d/%d, want 0/0 — no organisation was addressed", got.Total, got.Sent)
	}
	if got.DirectPeople != 1 || got.Recipients != 1 {
		t.Errorf("direct_people/recipients = %d/%d, want 1/1", got.DirectPeople, got.Recipients)
	}
	calls, wire := stub.captured()
	if calls != 1 {
		t.Fatalf("iris saw %d calls, want 1", calls)
	}
	if len(wire.OrgIDs) != 0 {
		t.Errorf("org_ids = %v reached iris on a people-only send — \"send to 1 person\" became \"send to the fleet\"", wire.OrgIDs)
	}
	if n := auditRows(t, db, bystander, "org.broadcast_sent"); n != 0 {
		t.Errorf("an unaddressed organisation has %d org.broadcast_sent rows, want 0", n)
	}
	if n := auditRows(t, db, bystander, "org.user_notified"); n != 0 {
		t.Errorf("an unaddressed organisation has %d org.user_notified rows, want 0", n)
	}
	if n := auditRows(t, db, targeted, "org.user_notified"); n != 1 {
		t.Errorf("the targeted person's org has %d org.user_notified rows, want 1", n)
	}
}

// audienceResp is the preview's wire shape as the composer reads it.
type audienceResp struct {
	Organizations int      `json:"organizations"`
	Recipients    int      `json:"recipients"`
	People        int      `json:"people"`
	DirectPeople  int      `json:"direct_people"`
	UnknownUsers  []string `json:"unknown_users"`
}

// previewAudience posts one /audience preview. Each key is added only when the
// test supplies it, because "org_ids absent" is the request shape whose meaning
// changed: it is the whole fleet on a plain preview and no organizations at all
// once people are named.
func previewAudience(t *testing.T, db *database.Client, orgIDs, userIDs []string) (int, audienceResp) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := internalAdminRouter(db, &config.Config{InternalSecretWarden: testInternalSecret})

	fields := map[string]any{}
	if len(orgIDs) > 0 {
		fields["org_ids"] = orgIDs
	}
	if len(userIDs) > 0 {
		fields["user_ids"] = userIDs
	}
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/internal/admin/notifications/audience", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Secret", testInternalSecret)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	var out audienceResp
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode preview: %v", err)
		}
	}
	return w.Code, out
}

// The preview runs the send's OWN validation — same helper, same query — so
// "unknown" means here exactly what it will mean at send time. A preview that
// could disagree with the send would be believed.
//
// And it writes nothing: the counts are read, and the operator has not decided
// anything yet.
func TestAdminBroadcastAudience_CountsTargetedPeopleAndFlagsUnknownOnes(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	member := dbtesting.SeedOrgMember(t, db, org, "owner")
	ghost := uuid.New().String()

	code, out := previewAudience(t, db, []string{org}, []string{member, ghost, "not-a-person"})
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 — a malformed person is data the console shows, not a refusal of the whole preview", code)
	}
	// One organization, and its one member counted once as a human. The
	// SECOND recipient is that same member's direct notification: the send
	// creates two events and he is addressed by both.
	if out.Organizations != 1 || out.Recipients != 2 || out.People != 1 {
		t.Errorf("organizations/recipients/people = %d/%d/%d, want 1/2/1", out.Organizations, out.Recipients, out.People)
	}
	if out.DirectPeople != 1 {
		t.Errorf("direct_people = %d, want 1 — one of the three ids belongs to a member", out.DirectPeople)
	}
	want := []string{ghost, "not-a-person"}
	if strings.Join(out.UnknownUsers, ",") != strings.Join(want, ",") {
		t.Errorf("unknown_users = %v, want %v — these are the rows the composer flags", out.UnknownUsers, want)
	}
	// 🔑 An unknown id is counted NOWHERE. It is not a person, not a
	// recipient, and not one of the organizations.
	if out.People != 1 {
		t.Errorf("people = %d with two unknown ids in the request — a ghost was counted as somebody", out.People)
	}

	// A preview decides nothing, so it may leave nothing behind.
	if n := auditRows(t, db, org, "org.user_notified"); n != 0 {
		t.Errorf("the preview wrote %d org.user_notified rows — it must write nothing", n)
	}
	if n := auditRows(t, db, org, "org.broadcast_sent"); n != 0 {
		t.Errorf("the preview wrote %d org.broadcast_sent rows — it must write nothing", n)
	}
	var members int
	if err := db.DB().QueryRow(
		`SELECT count(*) FROM organization_members WHERE organization_id = $1`, org).Scan(&members); err != nil {
		t.Fatalf("member count query: %v", err)
	}
	if members != 1 {
		t.Errorf("membership count = %d, want the 1 that was seeded — the preview upserted somebody", members)
	}
}

// The arithmetic the composer's sentence rests on. Somebody who is BOTH in a
// selected organization and named directly is ONE person and TWO notifications
// — the org leg's event and the direct leg's — so `people` counts him once and
// `recipients` counts him twice.
//
// 🔴 The mutation this exists for is the obvious one: counting the legs apart
// and adding them up. That reports three people where two exist, and the
// composer promises the operator a reach that is not there.
func TestAdminBroadcastAudience_ANamedMemberIsOnePersonAndTwoRecipients(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	both := uuid.New().String()
	dbtesting.SeedOrgMemberAs(t, db, org, both, "owner")
	// A member nobody named, so `people` cannot come out right by being 1.
	dbtesting.SeedOrgMember(t, db, org, "member")

	code, out := previewAudience(t, db, []string{org}, []string{both})
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if out.Organizations != 1 {
		t.Errorf("organizations = %d, want 1 — naming a person is not an organization", out.Organizations)
	}
	if out.People != 2 {
		t.Errorf("people = %d, want 2 — the named member is already in the org half, so he is one human, not two", out.People)
	}
	if out.Recipients != 3 {
		t.Errorf("recipients = %d, want 3 (two org receipts, one direct) — the extra notification the named member receives", out.Recipients)
	}
	if out.DirectPeople != 1 {
		t.Errorf("direct_people = %d, want 1", out.DirectPeople)
	}

	// Control: the SAME organization without the direct leg is 2 recipients
	// and the same 2 people, so the numbers above measure the direct leg and
	// not the fixture.
	code, orgsOnly := previewAudience(t, db, []string{org}, nil)
	if code != http.StatusOK {
		t.Fatalf("control status = %d, want 200", code)
	}
	if orgsOnly.People != out.People {
		t.Errorf("naming an existing member moved people from %d to %d — nobody joined", orgsOnly.People, out.People)
	}
	if orgsOnly.Recipients != out.Recipients-1 {
		t.Errorf("org-only recipients = %d, want one fewer than %d — naming a member added something other than his one direct notification", orgsOnly.Recipients, out.Recipients)
	}
}

// A people-only preview counts NO organizations, and its two numbers are the
// people it named: one notification each, one human each.
//
// 🔴 The failure this pins is the send's own: "empty org_ids means everyone"
// must not fire when the request names people, or the composer shows the whole
// estate's numbers for a send addressed to two of them — and the operator sends
// on the basis of it.
func TestAdminBroadcastAudience_PeopleOnlyPreviewCountsNoOrganisations(t *testing.T) {
	db := dbtesting.OpenDB(t)

	// Two members in one org, one of whom is named, plus an org nobody
	// mentions — so an expansion to the fleet would show up as organizations
	// and recipients well above the numbers wanted here.
	org := dbtesting.SeedOrg(t, db)
	named := uuid.New().String()
	dbtesting.SeedOrgMemberAs(t, db, org, named, "owner")
	dbtesting.SeedOrgMember(t, db, org, "member")
	bystander := dbtesting.SeedOrg(t, db)
	dbtesting.SeedOrgMember(t, db, bystander, "owner")

	// The fleet-wide preview, so the assertions below compare against a real
	// number rather than against an empty table.
	code, fleet := previewAudience(t, db, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("fleet status = %d, want 200", code)
	}
	if fleet.Organizations < 2 {
		t.Fatalf("the fleet preview counted %d organizations; the fixture cannot tell 'none' from 'everyone'", fleet.Organizations)
	}

	ghost := uuid.New().String()
	code, out := previewAudience(t, db, nil, []string{named, ghost})
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if out.Organizations != 0 {
		t.Errorf("organizations = %d, want 0 — the preview expanded a people-only request to the fleet (%d organizations)", out.Organizations, fleet.Organizations)
	}
	// recipients == people == the valid direct count: one notification each,
	// nobody counted twice, and the ghost counted nowhere.
	if out.Recipients != 1 || out.People != 1 || out.DirectPeople != 1 {
		t.Errorf("recipients/people/direct_people = %d/%d/%d, want 1/1/1 — one of the two ids is a member",
			out.Recipients, out.People, out.DirectPeople)
	}
	if strings.Join(out.UnknownUsers, ",") != ghost {
		t.Errorf("unknown_users = %v, want [%s]", out.UnknownUsers, ghost)
	}
}

// The direct leg's own partial failure. Iris answers 201 with users_leg_failed
// — the request was fully processed and that ONE event could not be created —
// so the arithmetic and the audit have to tell the truth about it.
//
// 🔴 NOTHING MAY BE RECORDED AS NOTIFIED. An org.user_notified row written here
// would be an organization's permanent record of a notification that was never
// created, which is the same defect as counting a failed org as reached. The
// org leg beside it is untouched: the two legs fail independently.
func TestAdminBroadcast_AFailedUsersLegRecordsNobodyAsNotified(t *testing.T) {
	db := dbtesting.OpenDB(t)
	stub := newBroadcastIrisStub(t)
	stub.usersLegFail = true

	org := dbtesting.SeedOrg(t, db)
	person := uuid.New().String()
	dbtesting.SeedOrgMemberAs(t, db, org, person, "owner")
	stub.perOrg[org] = 1
	stub.wantUsers = []string{person}

	code, got := postBroadcastWithUsers(t, db, stub, "system_announcement", []string{org}, []string{person})
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 — a failed leg is a processed request, not an outage", code)
	}
	if n := auditRows(t, db, org, "org.user_notified"); n != 0 {
		t.Errorf("org.user_notified rows = %d, want 0 — iris created no direct event, so nobody was notified directly", n)
	}
	// The org leg is unaffected, and `recipients` is short by the person who
	// was not reached: it is the number that says whether anybody saw this.
	if n := auditRows(t, db, org, "org.broadcast_sent"); n != 1 {
		t.Errorf("org.broadcast_sent rows = %d, want 1 — the org leg succeeded", n)
	}
	if got.Recipients != 1 {
		t.Errorf("recipients = %d, want 1 (the organisation's own receipt only)", got.Recipients)
	}
	// ⚠️ direct_people still reports what the request ADDRESSED. failed_users
	// means "pulse refused this id", and a leg failure is not that — saying so
	// would tell the console these people are not members when they are.
	if got.DirectPeople != 1 || len(got.FailedUsers) != 0 {
		t.Errorf("direct_people/failed_users = %d/%v, want 1/[] — a leg failure is not a refused id", got.DirectPeople, got.FailedUsers)
	}
	// 🔑 So the one thing that reports it, beside the short `recipients` and
	// the ERROR log, is pulse's own users_leg_failed — iris's verdict passed
	// through. Without it the console has to infer a failed leg from two
	// numbers not adding up.
	if !got.UsersLegFailed {
		t.Error("users_leg_failed = false while iris reported the direct leg failed — pulse swallowed the one field that names it")
	}
}

// `users_leg_failed` is a KEY the console can rely on, not a field that appears
// when there is bad news.
//
// 🔴 An absent key and a false one decode identically, so the clean half reads
// the raw body: a handler that only set it on failure would pass every
// assertion made through the decoded struct.
func TestAdminBroadcast_UsersLegFailedIsAlwaysOnTheResponse(t *testing.T) {
	db := dbtesting.OpenDB(t)

	// An org-only send, the shape that existed before the direct leg did: the
	// key is still there, and it is false.
	clean := newBroadcastIrisStub(t)
	org := dbtesting.SeedOrg(t, db)
	dbtesting.SeedOrgMember(t, db, org, "owner")
	clean.perOrg[org] = 1

	code, got, raw := postBroadcastRaw(t, db, clean, "system_announcement", []string{org}, nil, testBroadcastOperator)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", code)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, present := keys["users_leg_failed"]; !present {
		t.Fatalf("users_leg_failed is absent from a clean broadcast's response %s — the console cannot tell a missing key from a healthy one", raw)
	}
	if got.UsersLegFailed {
		t.Error("users_leg_failed = true on a send with no direct leg at all")
	}

	// And the same request against an iris that reports the leg failed flips
	// it — so the false above is a verdict, not a constant.
	failing := newBroadcastIrisStub(t)
	failing.usersLegFail = true
	person := uuid.New().String()
	dbtesting.SeedOrgMemberAs(t, db, org, person, "member")
	failing.perOrg[org] = 1
	failing.wantUsers = []string{person}

	code, got = postBroadcastWithUsers(t, db, failing, "system_announcement", []string{org}, []string{person})
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 — a failed leg is a processed request, not an outage", code)
	}
	if !got.UsersLegFailed {
		t.Error("users_leg_failed stayed false when iris reported the leg failed — the field is hardcoded, not passed through")
	}
	// The refusal bucket keeps its own meaning: these people ARE members.
	if len(got.FailedUsers) != 0 {
		t.Errorf("failed_users = %v, want [] — a failed leg must never be reported as ids pulse refused", got.FailedUsers)
	}
}
