package api

// R3: a key minted without a role_id. resolveAPIKeyRole's decision against a
// fake store, and the request's binding, so both run in `unit` with no
// database. The whole route over real SQL is apikey_roleless_db_test.go.

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

type fakeAPIKeyRoles struct {
	byID      map[string]*permissions.RoleRecord // what GetOrganizationRoleForOrg finds
	bySlug    map[string]*permissions.RoleRecord // what GetOrganizationRoleBySlug finds
	slugErr   error
	idCalls   []string
	slugCalls []string
}

func (f *fakeAPIKeyRoles) GetOrganizationRoleForOrg(_ context.Context, _, roleID string) (*permissions.RoleRecord, error) {
	f.idCalls = append(f.idCalls, roleID)
	if r, ok := f.byID[roleID]; ok {
		return r, nil
	}
	return nil, errors.New("role not found: " + roleID)
}

func (f *fakeAPIKeyRoles) GetOrganizationRoleBySlug(_ context.Context, _, slug string) (*permissions.RoleRecord, error) {
	f.slugCalls = append(f.slugCalls, slug)
	if f.slugErr != nil {
		return nil, f.slugErr
	}
	if r, ok := f.bySlug[slug]; ok {
		return r, nil
	}
	return nil, database.ErrRoleNotFound
}

func builtinRole(id, slug string, perms ...permissions.Permission) *permissions.RoleRecord {
	out := make([]string, len(perms))
	for i, p := range perms {
		out[i] = string(p)
	}
	return &permissions.RoleRecord{ID: id, Slug: slug, IsBuiltin: true, Permissions: out}
}

func TestResolveAPIKeyRole_WithoutARoleIsTheTeamsMemberRole(t *testing.T) {
	member := builtinRole("role-member", "member", permissions.DefaultMemberPermissions...)
	store := &fakeAPIKeyRoles{bySlug: map[string]*permissions.RoleRecord{"member": member}}

	got, err := resolveAPIKeyRole(context.Background(), store, "org", "")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got != member {
		t.Fatalf("role = %+v, want the team's member role", got)
	}
	if len(store.idCalls) != 0 || len(store.slugCalls) != 1 || store.slugCalls[0] != "member" {
		t.Errorf("lookups: by id %v, by slug %v; want one by slug for member", store.idCalls, store.slugCalls)
	}
}

func TestResolveAPIKeyRole_ANamedRoleIsKeptAsToday(t *testing.T) {
	admin := builtinRole("role-admin", "admin", permissions.DefaultAdminPermissions...)
	store := &fakeAPIKeyRoles{byID: map[string]*permissions.RoleRecord{"role-admin": admin}}

	got, err := resolveAPIKeyRole(context.Background(), store, "org", "role-admin")
	if err != nil || got != admin {
		t.Fatalf("resolve = %+v, %v; want the named admin role", got, err)
	}
	if len(store.slugCalls) != 0 {
		t.Errorf("a named role also looked up a slug: %v", store.slugCalls)
	}
}

func TestResolveAPIKeyRole_Refusals(t *testing.T) {
	owner := builtinRole("role-owner", "owner", permissions.AllPermissions...)
	notBuiltin := &permissions.RoleRecord{ID: "role-member", Slug: "member", Permissions: []string{"analytics.export"}}
	ownerOnlyMember := builtinRole("role-member", "member", permissions.AnalyticsExport, permissions.RolesManage)

	cases := []struct {
		name      string
		store     *fakeAPIKeyRoles
		requested string
		want      error // a sentinel, or nil for "a server failure, not a 400"
	}{
		{"a role of another team", &fakeAPIKeyRoles{}, "role-elsewhere", errAPIKeyRoleNotHere},
		{"the owner role", &fakeAPIKeyRoles{byID: map[string]*permissions.RoleRecord{"role-owner": owner}}, "role-owner", errAPIKeyRoleOwnerOnly},
		{"no member role", &fakeAPIKeyRoles{}, "", nil},
		{"the member lookup fails", &fakeAPIKeyRoles{slugErr: errors.New("connection reset")}, "", nil},
		{"member is not a built-in", &fakeAPIKeyRoles{bySlug: map[string]*permissions.RoleRecord{"member": notBuiltin}}, "", nil},
		{"member carries an owner-only permission", &fakeAPIKeyRoles{bySlug: map[string]*permissions.RoleRecord{"member": ownerOnlyMember}}, "", errAPIKeyRoleOwnerOnly},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveAPIKeyRole(context.Background(), tc.store, "org", tc.requested)
			if got != nil || err == nil {
				t.Fatalf("resolve = %+v, %v; want a refusal", got, err)
			}
			isRefusal := errors.Is(err, errAPIKeyRoleNotHere) || errors.Is(err, errAPIKeyRoleOwnerOnly)
			switch {
			case tc.want != nil && !errors.Is(err, tc.want):
				t.Errorf("err = %v, want %v", err, tc.want)
			case tc.want == nil && isRefusal:
				t.Errorf("err = %v is a 400 refusal; a broken team's read role must be a server failure", err)
			}
		})
	}
}

// role_id is optional on the wire: a body without it, or with it empty or
// null, binds, so the request reaches the role decision instead of a 400.
func TestCreateAPIKeyRequest_RoleIDIsOptional(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, body := range []string{
		`{"name":"ci","expires_in_days":30,"scope_all_sites":true}`,
		`{"name":"ci","role_id":"","expires_in_days":30,"scope_all_sites":true}`,
		`{"name":"ci","role_id":null,"expires_in_days":30,"scope_all_sites":true}`,
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/api-keys", bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		var req CreateAPIKeyRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			t.Errorf("%s: bind = %v, want no error", body, err)
			continue
		}
		if req.RoleID != "" {
			t.Errorf("%s: role_id bound as %q, want empty", body, req.RoleID)
		}
	}

	// The two fields that stay required still are.
	for _, body := range []string{
		`{"expires_in_days":30,"scope_all_sites":true}`,
		`{"name":"ci","scope_all_sites":true}`,
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/api-keys", bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		var req CreateAPIKeyRequest
		if err := c.ShouldBindJSON(&req); err == nil {
			t.Errorf("%s: bound without a required field", body)
		}
	}
}
