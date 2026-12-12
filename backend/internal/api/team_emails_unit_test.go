package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The team-emails pieces that need no database: the refusal to mount without a store, the order in which a
// refused batch is counted, and the per-person limit on the DELETE.

// Routes with no store behind them must not start.
func TestMountTeamEmailsRefusesMissingDependencies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	defer func() {
		if recover() == nil {
			t.Fatal("MountTeamEmails mounted the routes with no database")
		}
	}()
	r := gin.New()
	MountTeamEmails(r.Group("/api/v1/me"), r.Group("/api/v1/organizations"), nil, &TeamEmailsRoutes{})
}

// A refused batch is counted by its first reason in the write's own order: not_member, then not_admin, then
// stale_key.
func TestTeamEmailsRefusalOutcomeFollowsTheWritesOrder(t *testing.T) {
	r := func(reasons ...string) []database.TeamEmailRefusal {
		out := make([]database.TeamEmailRefusal, 0, len(reasons))
		for _, reason := range reasons {
			out = append(out, database.TeamEmailRefusal{RecipientID: "x", Reason: reason})
		}
		return out
	}
	for want, refused := range map[string][]database.TeamEmailRefusal{
		"stale_key":  r(database.TeamNameStaleKey),
		"not_admin":  r(database.TeamNameStaleKey, database.TeamEmailNotAdmin),
		"not_member": r(database.TeamEmailNotAdmin, database.TeamNameStaleKey, database.TeamNameNotMember),
	} {
		if got := teamEmailsRefusalOutcome(refused); got != want {
			t.Errorf("%v counted as %q, want %q", refused, got, want)
		}
	}
}

// fakeTeamEmailsStore counts the DELETEs that reach it; nothing else is asked of it here.
type fakeTeamEmailsStore struct {
	mu      sync.Mutex
	deletes map[string]int
}

func (f *fakeTeamEmailsStore) GetOrgMemberRoleSlug(context.Context, string, string) (string, bool, error) {
	return "", false, errors.New("not used")
}

func (f *fakeTeamEmailsStore) GetTeamEmailsDirectory(context.Context, string, string, bool) (*database.TeamEmailsDirectory, error) {
	return nil, errors.New("not used")
}

func (f *fakeTeamEmailsStore) PutTeamSealedEmails(context.Context, string, string, []database.TeamEmailEntry) ([]database.TeamEmailRefusal, error) {
	return nil, errors.New("not used")
}

func (f *fakeTeamEmailsStore) DeleteTeamSealedEmailsBySender(_ context.Context, senderID string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes[senderID]++
	return 0, nil
}

// The DELETE is limited per person as the names DELETE is (the names write limit, a minute's window): the call
// past the limit is answered 429 with Retry-After and never reaches the store, and another person is unaffected.
func TestTeamEmailsClearIsLimitedPerPerson(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	r := gin.New()
	who := func(c *gin.Context) { c.Set("userID", c.GetHeader("X-Test-User")); c.Next() }
	store := &fakeTeamEmailsStore{deletes: map[string]int{}}
	MountTeamEmails(r.Group("/api/v1/me", who), r.Group("/api/v1/organizations", who), rdb, &TeamEmailsRoutes{DB: store})

	call := func(user string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/me/team-emails", nil)
		req.Header.Set("X-Test-User", user)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	a, b := uuid.NewString(), uuid.NewString()
	for i := 0; i < teamNamesRateLimit; i++ {
		if w := call(a); w.Code != http.StatusNoContent {
			t.Fatalf("delete %d of %d: %d %s", i+1, teamNamesRateLimit, w.Code, w.Body.String())
		}
	}
	if w := call(a); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "60" {
		t.Errorf("delete %d: %d, Retry-After %q; want 429 after 60 s", teamNamesRateLimit+1, w.Code, w.Header().Get("Retry-After"))
	}
	if w := call(b); w.Code != http.StatusNoContent {
		t.Errorf("another person's first delete: %d, want it unaffected", w.Code)
	}
	if store.deletes[a] != teamNamesRateLimit || store.deletes[b] != 1 {
		t.Errorf("the store saw %d deletes of the limited person and %d of the other, want %d and 1",
			store.deletes[a], store.deletes[b], teamNamesRateLimit)
	}
}
