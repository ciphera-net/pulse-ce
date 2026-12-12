package api

// R34: ChangeOrganizationMemberRoleHandler's rules against a fake store, so
// they run in `unit` with no database. The guarded transaction itself
// (database.ChangeMemberRoleGuarded) and the whole route over real SQL are
// DB-backed: internal/database/member_role_test.go and
// organization_member_role_db_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

type fakeAuditRow struct {
	orgID        string
	actorID      *string
	action       string
	resourceType string
	payload      interface{}
}

// fakeMemberRoleStore answers the handler from memory. roles maps a user id to
// the role slug GetOrgMemberRoleSlug reports for it (absent = not a member).
type fakeMemberRoleStore struct {
	roles map[string]string

	change    database.MemberRoleChange
	changeErr error
	changes   [][4]string // org, caller, target, role of every ChangeMemberRoleGuarded call

	revokable   []*database.MCPGrant
	revokeCalls [][3]string // org, user, reason

	audits []fakeAuditRow
	events []fakeProducedEvent
}

// fakeProducedEvent is one CreateAndFanoutEvent call.
type fakeProducedEvent struct {
	orgID, link, label string
	typ                notifications.NotificationType
	payload            map[string]any
	opts               messaging.ProduceOpts
}

func (f *fakeMemberRoleStore) CreateAndFanoutEvent(_ context.Context, orgID string, typ notifications.NotificationType, payload json.RawMessage,
	linkURL *string, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error) {
	if err := notifications.ValidatePayload(typ, payload); err != nil {
		return "", 0, err
	}
	var p map[string]any
	_ = json.Unmarshal(payload, &p)
	e := fakeProducedEvent{orgID: orgID, typ: typ, payload: p, opts: opts}
	if linkURL != nil {
		e.link = *linkURL
	}
	if linkLabelKey != nil {
		e.label = *linkLabelKey
	}
	f.events = append(f.events, e)
	return "event", 1, nil
}

func (f *fakeMemberRoleStore) GetOrgMemberRoleSlug(_ context.Context, _, userID string) (string, bool, error) {
	slug, ok := f.roles[userID]
	return slug, ok, nil
}

func (f *fakeMemberRoleStore) ChangeMemberRoleGuarded(_ context.Context, orgID, callerID, targetUserID, roleID string) (database.MemberRoleChange, error) {
	f.changes = append(f.changes, [4]string{orgID, callerID, targetUserID, roleID})
	if f.changeErr != nil {
		return database.MemberRoleChange{}, f.changeErr
	}
	return f.change, nil
}

func (f *fakeMemberRoleStore) RevokeMCPGrantsForMember(_ context.Context, orgID, userID, reason string) ([]*database.MCPGrant, error) {
	f.revokeCalls = append(f.revokeCalls, [3]string{orgID, userID, reason})
	return f.revokable, nil
}

func (f *fakeMemberRoleStore) InsertAuditLog(_ context.Context, orgID string, actorID *string, _ *string, action, resourceType string, payload interface{}) error {
	f.audits = append(f.audits, fakeAuditRow{orgID: orgID, actorID: actorID, action: action, resourceType: resourceType, payload: payload})
	return nil
}

func (f *fakeMemberRoleStore) auditActions() []string {
	out := make([]string, 0, len(f.audits))
	for _, a := range f.audits {
		out = append(out, a.action)
	}
	return out
}

// memberRoleServe sends one PUT through the handler as userID ("" = no
// session) and returns the response.
func memberRoleServe(t *testing.T, store memberRoleStore, userID, orgID, targetPath, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/organizations")
	g.Use(func(c *gin.Context) {
		if userID != "" {
			c.Set("userID", userID)
		}
		c.Next()
	})
	g.PUT("/:id/members/:userId/role", ChangeOrganizationMemberRoleHandler(store))

	req := httptest.NewRequest(http.MethodPut, "/api/v1/organizations/"+orgID+"/members/"+targetPath+"/role", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func roleBody(roleID string) string { return `{"role_id":"` + roleID + `"}` }

type memberRoleFixture struct {
	org, owner, admin, member, roleMember, roleAdmin string
	joined                                           time.Time
}

func newMemberRoleFixture() memberRoleFixture {
	return memberRoleFixture{
		org: uuid.NewString(), owner: uuid.NewString(), admin: uuid.NewString(), member: uuid.NewString(),
		roleMember: uuid.NewString(), roleAdmin: uuid.NewString(),
		joined: time.Date(2026, 10, 1, 9, 30, 0, 0, time.UTC),
	}
}

func (fx memberRoleFixture) store() *fakeMemberRoleStore {
	return &fakeMemberRoleStore{roles: map[string]string{fx.owner: "owner", fx.admin: "admin", fx.member: "member"}}
}

// The answer to a change is one item of GET .../members, key for key.
func TestChangeMemberRole_AnswersWithTheMemberInTheMembersListShape(t *testing.T) {
	fx := newMemberRoleFixture()
	store := fx.store()
	store.change = database.MemberRoleChange{
		FromRole: "member", ToRole: "admin",
		ToPermissions: []string{"analytics.export", "integrations.manage"},
		Changed:       true,
		Member:        database.OrgMemberRoute{OrganizationID: fx.org, UserID: fx.member, Role: "admin", JoinedAt: fx.joined},
	}

	w := memberRoleServe(t, store, fx.owner, fx.org, fx.member, roleBody(fx.roleAdmin))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}

	var got, want map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	raw, _ := json.Marshal(store.change.Member)
	_ = json.Unmarshal(raw, &want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %v, want exactly the member %v", got, want)
	}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "joined_at,last_active_at,organization_id,role,user_id" {
		t.Errorf("keys = %v, want the members list's five", keys)
	}
}

// A demotion: the transaction gets canonical ids, the activity log gets ONE
// member_role_changed row naming the old and the new role, and the person's
// connected assistants end because member lacks integrations.manage.
func TestChangeMemberRole_DemotionWritesTheLogAndEndsAssistants(t *testing.T) {
	fx := newMemberRoleFixture()
	store := fx.store()
	store.change = database.MemberRoleChange{
		FromRole: "admin", ToRole: "member",
		ToPermissions: []string{"analytics.export", "billing.view"},
		Changed:       true,
		Member:        database.OrgMemberRoute{OrganizationID: fx.org, UserID: fx.admin, Role: "member", JoinedAt: fx.joined},
	}
	store.revokable = []*database.MCPGrant{
		{ID: uuid.NewString(), OrganizationID: fx.org, UserID: fx.admin},
		{ID: uuid.NewString(), OrganizationID: fx.org, UserID: fx.admin},
	}

	// Upper-case ids in the path and the body: every id below must arrive
	// canonical, or the transaction's in-Go comparisons would miss the row.
	w := memberRoleServe(t, store, fx.owner, fx.org, strings.ToUpper(fx.admin), roleBody(strings.ToUpper(fx.roleMember)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}

	if len(store.changes) != 1 || store.changes[0] != [4]string{fx.org, fx.owner, fx.admin, fx.roleMember} {
		t.Fatalf("ChangeMemberRoleGuarded calls = %v, want one with canonical ids", store.changes)
	}

	if got := store.auditActions(); !reflect.DeepEqual(got, []string{"member_role_changed", "mcp_connection_revoked", "mcp_connection_revoked"}) {
		t.Fatalf("audit actions = %v", got)
	}
	logRow := store.audits[0]
	if logRow.orgID != fx.org || logRow.resourceType != "member" || logRow.actorID == nil || *logRow.actorID != fx.owner {
		t.Errorf("member_role_changed row = %+v, want org %s, resource member, actor the owner", logRow, fx.org)
	}
	wantPayload := map[string]string{"user_id": fx.admin, "from": "admin", "to": "member"}
	if !reflect.DeepEqual(logRow.payload, wantPayload) {
		t.Errorf("member_role_changed payload = %v, want %v", logRow.payload, wantPayload)
	}
	for _, a := range store.audits[1:] {
		p, _ := a.payload.(map[string]any)
		if p["reason"] != database.MCPRevokedPermissionLost {
			t.Errorf("assistant revocation audited with reason %v, want %s", p["reason"], database.MCPRevokedPermissionLost)
		}
	}

	if !reflect.DeepEqual(store.revokeCalls, [][3]string{{fx.org, fx.admin, database.MCPRevokedPermissionLost}}) {
		t.Errorf("revocations = %v, want the demoted person's, reason permission_lost", store.revokeCalls)
	}

	// The person is told (copy round 9, N7): to them alone, with both roles as the transaction read them.
	if len(store.events) != 1 {
		t.Fatalf("events = %+v, want one team_role_changed", store.events)
	}
	e := store.events[0]
	wantEvent := map[string]any{"user_id": fx.admin, "new_role": "member", "previous_role": "admin",
		"changed_on": time.Now().UTC().Format(time.DateOnly)}
	if e.typ != notifications.TeamRoleChanged || e.orgID != fx.org || !reflect.DeepEqual(e.payload, wantEvent) {
		t.Errorf("event = %+v, want team_role_changed %v in the team", e, wantEvent)
	}
	if !reflect.DeepEqual(e.opts.Recipients, []messaging.Subject{{SubjectType: "ciphera_user", SubjectRef: fx.admin}}) {
		t.Errorf("recipients = %+v, want the changed member alone (never the team fan-out)", e.opts.Recipients)
	}
	if e.link != "/settings/organization/members" || !strings.HasPrefix(e.opts.DedupKey, "team_role_changed:"+fx.org+":"+fx.admin+":") {
		t.Errorf("link %q, key %q: want the team page and a key per change", e.link, e.opts.DedupKey)
	}
}

// A promotion keeps the person's assistants: admin holds integrations.manage.
func TestChangeMemberRole_PromotionKeepsAssistants(t *testing.T) {
	fx := newMemberRoleFixture()
	store := fx.store()
	store.change = database.MemberRoleChange{
		FromRole: "member", ToRole: "admin",
		ToPermissions: []string{"analytics.export", "integrations.manage", "billing.view"},
		Changed:       true,
		Member:        database.OrgMemberRoute{OrganizationID: fx.org, UserID: fx.member, Role: "admin", JoinedAt: fx.joined},
	}
	store.revokable = []*database.MCPGrant{{ID: uuid.NewString(), OrganizationID: fx.org, UserID: fx.member}}

	w := memberRoleServe(t, store, fx.owner, fx.org, fx.member, roleBody(fx.roleAdmin))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	if got := store.auditActions(); !reflect.DeepEqual(got, []string{"member_role_changed"}) {
		t.Errorf("audit actions = %v, want exactly one member_role_changed", got)
	}
	if len(store.revokeCalls) != 0 {
		t.Errorf("a promotion revoked assistants: %v", store.revokeCalls)
	}
	if len(store.events) != 1 || store.events[0].payload["new_role"] != "admin" || store.events[0].payload["previous_role"] != "member" {
		t.Errorf("events = %+v, want one email: member to admin", store.events)
	}
	// The same promotion again a moment later is another change: its own email, never deduplicated into the first.
	if w := memberRoleServe(t, store, fx.owner, fx.org, fx.member, roleBody(fx.roleAdmin)); w.Code != http.StatusOK {
		t.Fatalf("second change: status %d", w.Code)
	}
	if len(store.events) != 2 || store.events[0].opts.DedupKey == store.events[1].opts.DedupKey {
		t.Errorf("two changes produced %d events with keys %q, want two distinct keys", len(store.events), []string{
			store.events[0].opts.DedupKey, store.events[len(store.events)-1].opts.DedupKey})
	}
}

// The role the person already holds: a 200 with the member, and nothing
// written anywhere.
func TestChangeMemberRole_SameRoleWritesNothing(t *testing.T) {
	fx := newMemberRoleFixture()
	store := fx.store()
	store.change = database.MemberRoleChange{
		FromRole: "member", ToRole: "member", ToPermissions: []string{"analytics.export", "billing.view"},
		Changed: false,
		Member:  database.OrgMemberRoute{OrganizationID: fx.org, UserID: fx.member, Role: "member", JoinedAt: fx.joined},
	}

	w := memberRoleServe(t, store, fx.owner, fx.org, fx.member, roleBody(fx.roleMember))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"role":"member"`) {
		t.Errorf("body = %s, want the unchanged member", w.Body.String())
	}
	if len(store.audits) != 0 || len(store.revokeCalls) != 0 || len(store.events) != 0 {
		t.Errorf("a no-op change wrote audits %v, revoked %v and announced %v", store.audits, store.revokeCalls, store.events)
	}
}

// Every refusal the handler gives before the transaction: the right status,
// and the transaction never runs.
func TestChangeMemberRole_RefusalsBeforeTheTransaction(t *testing.T) {
	fx := newMemberRoleFixture()
	stranger := uuid.NewString()
	secondOwner := uuid.NewString()
	cases := []struct {
		name, caller, target, body string
		wantStatus                 int
		wantMessage                string
	}{
		{"no session", "", fx.member, roleBody(fx.roleAdmin), http.StatusUnauthorized, ""},
		{"malformed member id", fx.owner, "not-a-uuid", roleBody(fx.roleAdmin), http.StatusBadRequest, ""},
		{"no role_id", fx.owner, fx.member, `{}`, http.StatusBadRequest, "role_id is required."},
		{"null role_id", fx.owner, fx.member, `{"role_id":null}`, http.StatusBadRequest, "role_id is required."},
		{"role_id not a uuid", fx.owner, fx.member, roleBody("admin"), http.StatusBadRequest, "role_id must be a UUID."},
		{"caller not a member", stranger, fx.member, roleBody(fx.roleAdmin), http.StatusNotFound, notFoundMessage},
		{"caller is an admin", fx.admin, fx.member, roleBody(fx.roleAdmin), http.StatusForbidden, changeRoleOwnerOnlyMessage},
		{"caller is a member", fx.member, fx.admin, roleBody(fx.roleMember), http.StatusForbidden, changeRoleOwnerOnlyMessage},
		{"the owner's own row", fx.owner, fx.owner, roleBody(fx.roleAdmin), http.StatusBadRequest, ownerRoleUnchangeableMessage},
		{"another owner row", fx.owner, secondOwner, roleBody(fx.roleAdmin), http.StatusBadRequest, ownerRoleUnchangeableMessage},
		{"target not a member", fx.owner, uuid.NewString(), roleBody(fx.roleAdmin), http.StatusNotFound, memberNotFoundMessage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := fx.store()
			store.roles[secondOwner] = "owner"
			w := memberRoleServe(t, store, tc.caller, fx.org, tc.target, tc.body)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.wantStatus, w.Body.String())
			}
			if tc.wantMessage != "" {
				var body struct {
					Error string `json:"error"`
				}
				_ = json.Unmarshal(w.Body.Bytes(), &body)
				if body.Error != tc.wantMessage {
					t.Errorf("error = %q, want %q", body.Error, tc.wantMessage)
				}
			}
			if len(store.changes) != 0 || len(store.audits) != 0 || len(store.revokeCalls) != 0 || len(store.events) != 0 {
				t.Errorf("a refused request reached the store: changes %v, audits %v, revocations %v, events %v",
					store.changes, store.audits, store.revokeCalls, store.events)
			}
		})
	}
}

// What the guarded transaction refuses (a race the handler's own reads could
// not see, or a role that is not this team's admin or member) maps onto the
// same answers, and nothing is audited or revoked.
func TestChangeMemberRole_TransactionRefusalsMapToAnswers(t *testing.T) {
	fx := newMemberRoleFixture()
	cases := []struct {
		err         error
		wantStatus  int
		wantMessage string
	}{
		{database.ErrRoleNotAssignable, http.StatusBadRequest, roleNotAssignableMessage},
		{database.ErrTargetIsOwner, http.StatusBadRequest, ownerRoleUnchangeableMessage},
		{database.ErrTargetNotMember, http.StatusNotFound, memberNotFoundMessage},
		{database.ErrCallerNotOwner, http.StatusForbidden, changeRoleOwnerOnlyMessage},
		{database.ErrOrgNotFound, http.StatusNotFound, notFoundMessage},
		{errors.New("connection reset"), http.StatusInternalServerError, "Could not change this role. Try again in a moment."},
	}
	for _, tc := range cases {
		t.Run(tc.err.Error(), func(t *testing.T) {
			store := fx.store()
			store.changeErr = tc.err
			w := memberRoleServe(t, store, fx.owner, fx.org, fx.member, roleBody(fx.roleAdmin))
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.wantStatus, w.Body.String())
			}
			var body struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			if body.Error != tc.wantMessage {
				t.Errorf("error = %q, want %q", body.Error, tc.wantMessage)
			}
			if len(store.changes) != 1 {
				t.Errorf("transaction calls = %d, want 1", len(store.changes))
			}
			if len(store.audits) != 0 || len(store.revokeCalls) != 0 || len(store.events) != 0 {
				t.Errorf("a refused change wrote audits %v, revoked %v and announced %v", store.audits, store.revokeCalls, store.events)
			}
		})
	}
}
