package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/whatsnew"
)

// What's new (migration 265). What these pin, in order of how badly each would hurt if it broke:
//
//  1. "Could not ask" never reads as "nothing new": a feed or store failure is an error status, never an empty list
//     or every post unread.
//  2. Marking seen stores the feed's slugs and answers the stored truth (nothing unread).
//  3. The seen set survives a round trip through Postgres, and NULL ("never opened") stays distinct from an empty set.

type fakeWhatsNewStore struct {
	seen    []string
	opened  bool
	readErr error
	setErr  error
	set     [][]string
}

func (f *fakeWhatsNewStore) GetWhatsNewSeen(context.Context, string) ([]string, bool, error) {
	return f.seen, f.opened, f.readErr
}

func (f *fakeWhatsNewStore) SetWhatsNewSeen(_ context.Context, _ string, slugs []string) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.set = append(f.set, slugs)
	f.seen, f.opened = slugs, true
	return nil
}

type fakeWhatsNewFeed struct {
	posts []whatsnew.Post
	err   error
}

func (f fakeWhatsNewFeed) Posts(context.Context) ([]whatsnew.Post, error) {
	return append([]whatsnew.Post(nil), f.posts...), f.err
}

var twoPosts = []whatsnew.Post{
	{Slug: "2026-11-02-pulse-week", URL: "https://docs.ciphera.net/changelog/2026-11-02-pulse-week", Title: "Pulse: week of 2 November 2026", Date: "2026-11-02",
		Lead: &whatsnew.Entry{Type: "changed", Text: "Pulse plans now count events."}},
	{Slug: "2026-10-27-pulse-visitors-one-day", URL: "https://docs.ciphera.net/changelog/2026-10-27-pulse-visitors-one-day", Title: "Pulse: one day", Date: "2026-10-27",
		Lead: &whatsnew.Entry{Text: "Pulse no longer recognises a reader from one day to the next."}},
}

func whatsNewRouter(store whatsNewStore, feed whatsNewFeed, userID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	auth := func(c *gin.Context) {
		if userID != "" {
			c.Set("userID", userID)
		}
	}
	r.GET("/whats-new", auth, GetWhatsNewHandler(store, feed))
	r.POST("/whats-new/seen", auth, MarkWhatsNewSeenHandler(store, feed))
	return r
}

func callWhatsNew(t *testing.T, r *gin.Engine, method, path string) (int, whatsNewResponse, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var out whatsNewResponse
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, w.Body.String()
}

func TestWhatsNewMarksUnreadBySeenSlugs(t *testing.T) {
	store := &fakeWhatsNewStore{seen: []string{"2026-10-27-pulse-visitors-one-day"}, opened: true}
	code, out, raw := callWhatsNew(t, whatsNewRouter(store, fakeWhatsNewFeed{posts: twoPosts}, "u1"), http.MethodGet, "/whats-new")
	if code != http.StatusOK {
		t.Fatalf("got %d (%s), want 200", code, raw)
	}
	if out.UnreadCount != 1 || len(out.Posts) != 2 || !out.Posts[0].Unread || out.Posts[1].Unread {
		t.Fatalf("got %s, want the week's post unread and the seen one read", raw)
	}
	if out.ChangelogURL != whatsnew.ChangelogURL {
		t.Errorf("changelog_url = %q, want %q", out.ChangelogURL, whatsnew.ChangelogURL)
	}
}

func TestWhatsNewFeedFailureIsABadGatewayNeverAnEmptyList(t *testing.T) {
	store := &fakeWhatsNewStore{opened: true}
	r := whatsNewRouter(store, fakeWhatsNewFeed{err: errors.New("docs down")}, "u1")
	for _, tc := range []struct{ method, path string }{{http.MethodGet, "/whats-new"}, {http.MethodPost, "/whats-new/seen"}} {
		code, _, raw := callWhatsNew(t, r, tc.method, tc.path)
		if code != http.StatusBadGateway || !strings.Contains(raw, whatsNewFeedUnavailable) {
			t.Errorf("%s %s with the feed down: got %d %s, want 502 saying it could not read the changelog", tc.method, tc.path, code, raw)
		}
	}
	if len(store.set) != 0 {
		t.Errorf("marking seen with the feed down stored %v: nothing may be stored when the posts are unknown", store.set)
	}
}

func TestWhatsNewUnreadableSeenSetIsAnErrorNotEverythingUnread(t *testing.T) {
	store := &fakeWhatsNewStore{readErr: errors.New("db down")}
	code, _, raw := callWhatsNew(t, whatsNewRouter(store, fakeWhatsNewFeed{posts: twoPosts}, "u1"), http.MethodGet, "/whats-new")
	if code != http.StatusInternalServerError {
		t.Fatalf("got %d (%s), want 500: an unreadable seen set must not light the dot for someone who has read everything", code, raw)
	}
}

func TestWhatsNewMarkSeenStoresTheFeedAndAnswersNothingUnread(t *testing.T) {
	store := &fakeWhatsNewStore{}
	r := whatsNewRouter(store, fakeWhatsNewFeed{posts: twoPosts}, "u1")
	code, out, raw := callWhatsNew(t, r, http.MethodPost, "/whats-new/seen")
	if code != http.StatusOK {
		t.Fatalf("got %d (%s), want 200", code, raw)
	}
	if len(store.set) != 1 || strings.Join(store.set[0], ",") != "2026-11-02-pulse-week,2026-10-27-pulse-visitors-one-day" {
		t.Fatalf("stored %v, want the feed's two slugs", store.set)
	}
	if out.UnreadCount != 0 || out.Posts[0].Unread || out.Posts[1].Unread {
		t.Fatalf("the answer after marking seen still has unread posts: %s", raw)
	}
	if _, after, _ := callWhatsNew(t, r, http.MethodGet, "/whats-new"); after.UnreadCount != 0 {
		t.Fatalf("a read after marking seen has %d unread", after.UnreadCount)
	}
}

func TestWhatsNewStoreFailureOnMarkSeenIsAnError(t *testing.T) {
	store := &fakeWhatsNewStore{setErr: errors.New("db down")}
	code, _, raw := callWhatsNew(t, whatsNewRouter(store, fakeWhatsNewFeed{posts: twoPosts}, "u1"), http.MethodPost, "/whats-new/seen")
	if code != http.StatusInternalServerError {
		t.Fatalf("got %d (%s), want 500", code, raw)
	}
}

func TestWhatsNewNeedsAPerson(t *testing.T) {
	code, _, _ := callWhatsNew(t, whatsNewRouter(&fakeWhatsNewStore{}, fakeWhatsNewFeed{posts: twoPosts}, ""), http.MethodGet, "/whats-new")
	if code != http.StatusUnauthorized {
		t.Fatalf("got %d without a user, want 401", code)
	}
}

func TestWhatsNewEmptyFeedIsAnEmptyListNotNull(t *testing.T) {
	_, _, raw := callWhatsNew(t, whatsNewRouter(&fakeWhatsNewStore{}, fakeWhatsNewFeed{}, "u1"), http.MethodGet, "/whats-new")
	if !strings.Contains(raw, `"posts":[]`) {
		t.Fatalf("got %s, want \"posts\":[] (the panel maps over it)", raw)
	}
}

// DB-backed: named in ci/selectors/test/integration/internal/api/whats-new.txt.
func TestWhatsNewSeenRoundTripsThroughPostgres(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := uuid.NewString()
	ctx := context.Background()
	t.Cleanup(func() { _, _ = db.DeleteUserPreferencesByUserID(ctx, userID) })

	if slugs, opened, err := db.GetWhatsNewSeen(ctx, userID); err != nil || opened || slugs != nil {
		t.Fatalf("no row: slugs=%v opened=%v err=%v, want nil, false, nil", slugs, opened, err)
	}
	// A preferences row that exists but never had the panel opened is still "never opened" (NULL).
	theme := "light"
	if _, err := db.UpsertUserPreferences(ctx, userID, database.UserPreferences{Theme: &theme}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, opened, err := db.GetWhatsNewSeen(ctx, userID); err != nil || opened {
		t.Fatalf("row without the column set: opened=%v err=%v, want false", opened, err)
	}
	if err := db.SetWhatsNewSeen(ctx, userID, nil); err != nil {
		t.Fatalf("set empty: %v", err)
	}
	if slugs, opened, err := db.GetWhatsNewSeen(ctx, userID); err != nil || !opened || len(slugs) != 0 {
		t.Fatalf("empty set: slugs=%v opened=%v err=%v, want [], true: an empty set is a fact, not NULL", slugs, opened, err)
	}
	if err := db.SetWhatsNewSeen(ctx, userID, []string{"b", "a"}); err != nil {
		t.Fatalf("set: %v", err)
	}
	slugs, opened, err := db.GetWhatsNewSeen(ctx, userID)
	if err != nil || !opened || strings.Join(slugs, ",") != "b,a" {
		t.Fatalf("slugs=%v opened=%v err=%v, want [b a], true", slugs, opened, err)
	}
	// Writing the seen set leaves the other preferences alone.
	prefs, err := db.GetUserPreferences(ctx, userID)
	if err != nil || prefs.Theme == nil || *prefs.Theme != "light" {
		t.Fatalf("theme after SetWhatsNewSeen = %v (err %v), want light", prefs, err)
	}
}
