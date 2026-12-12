package api

// "How did you hear about Pulse?" (rulings R166 to R169, migration 317). POST /api/v1/organizations/:id/heard-from
// records the team's answer once, for its owner only; GET /api/v1/me publishes teams[].heard_from_asked. The tests named
// *AgainstPostgres* / *FollowsTheTeamsQuestion need a test database (CI's integration step,
// ci/selectors/test/integration/internal/api/heard-from.txt); the others run anywhere.

import (
	"context"
	"database/sql"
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
	"github.com/ciphera/pulse-backend/internal/edition"
	"github.com/ciphera/pulse-backend/internal/features"
)

// heardFromWrite is one call the handler made to the store.
type heardFromWrite struct {
	orgID, answer string
	other         *string
}

// fakeHeardFromStore stands in for the database: the caller's role in the team, the write's answer, and the writes the
// handler asked for.
type fakeHeardFromStore struct {
	role    string // the caller's role in the team; "" is no membership
	roleErr error
	found   bool
	err     error
	writes  []heardFromWrite
}

func (f *fakeHeardFromStore) GetOrgMemberRoleSlug(_ context.Context, _, _ string) (string, bool, error) {
	return f.role, f.role != "", f.roleErr
}

func (f *fakeHeardFromStore) RecordHeardFrom(_ context.Context, orgID, answer string, other *string) (bool, error) {
	f.writes = append(f.writes, heardFromWrite{orgID: orgID, answer: answer, other: other})
	return f.found, f.err
}

// heardFromRouter mounts the route behind a stand-in for AuthMiddleware and RequireAuth: the session's user is userID,
// and "" is no session.
func heardFromRouter(store heardFromStore, userID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/v1/organizations/:id/heard-from", func(c *gin.Context) {
		if userID != "" {
			c.Set("userID", userID)
		}
		c.Next()
	}, HeardFromHandler(store))
	return r
}

func postHeardFrom(r *gin.Engine, teamID, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations/"+teamID+"/heard-from", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// errorOf is a response's {"error": "..."} sentence.
func errorOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("the body is not {\"error\": ...}: %v (%s)", err, w.Body.String())
	}
	return body.Error
}

// TestHeardFromHandler_OnlyTheOwnerAnswersAndOnlyOnce drives the handler over a fake store: the owner's call writes the
// answer and answers 204 with no body; an admin and a member get 403 and a person outside the team 404, before the body
// is read (a broken body changes nothing for them); no session is 401; none of these reaches the write. A team whose
// question already has an outcome is 409 with its sentence; a team deleted before the write is 404; a failed read or
// write is 500.
//
// MUST FAIL ON: the owner check dropped (an admin or a member would answer for the team); the membership check dropped
// (a stranger would learn the team exists); the body read before the role check; the already-recorded error answered
// as anything but 409, or the first answer replaced; a 200 or a body on success.
func TestHeardFromHandler_OnlyTheOwnerAnswersAndOnlyOnce(t *testing.T) {
	team := uuid.New().String()
	down := errors.New("connection refused")
	const answer = `{"answer":"google_search"}`
	for _, tc := range []struct {
		name      string
		teamID    string
		user      string
		body      string
		store     fakeHeardFromStore
		wantCode  int
		wantWrite bool
		wantError string
	}{
		{"the owner", team, "owner-1", answer, fakeHeardFromStore{role: "owner", found: true}, http.StatusNoContent, true, ""},
		{"an admin", team, "admin-1", answer, fakeHeardFromStore{role: "admin", found: true}, http.StatusForbidden, false, "Only the owner can do this."},
		{"a member", team, "member-1", answer, fakeHeardFromStore{role: "member", found: true}, http.StatusForbidden, false, "Only the owner can do this."},
		{"an admin with a broken body", team, "admin-1", `{"answer":`, fakeHeardFromStore{role: "admin", found: true}, http.StatusForbidden, false, "Only the owner can do this."},
		{"a person outside the team", team, "stranger-1", answer, fakeHeardFromStore{found: true}, http.StatusNotFound, false, notFoundMessage},
		{"no session", team, "", answer, fakeHeardFromStore{role: "owner", found: true}, http.StatusUnauthorized, false, ""},
		{"a path that is no team id", "not-a-team", "owner-1", answer, fakeHeardFromStore{role: "owner", found: true}, http.StatusBadRequest, false, ""},
		{"the role read fails", team, "owner-1", answer, fakeHeardFromStore{roleErr: down}, http.StatusInternalServerError, false, ""},
		{"the team already has an outcome", team, "owner-1", answer, fakeHeardFromStore{role: "owner", found: true, err: database.ErrHeardFromAlreadyRecorded}, http.StatusConflict, true, heardFromAnsweredMessage},
		{"the team is deleted before the write", team, "owner-1", answer, fakeHeardFromStore{role: "owner"}, http.StatusNotFound, true, notFoundMessage},
		{"the write fails", team, "owner-1", answer, fakeHeardFromStore{role: "owner", found: true, err: down}, http.StatusInternalServerError, true, "Something went wrong. Try again in a moment."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store
			w := postHeardFrom(heardFromRouter(&store, tc.user), tc.teamID, tc.body)
			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.wantCode, w.Body.String())
			}
			wrote := len(store.writes) == 1 && store.writes[0].orgID == tc.teamID && store.writes[0].answer == "google_search"
			if wrote != tc.wantWrite || len(store.writes) > 1 {
				t.Errorf("the handler asked for the writes %+v, want a write for %s: %v", store.writes, tc.teamID, tc.wantWrite)
			}
			if tc.wantCode == http.StatusNoContent && w.Body.Len() != 0 {
				t.Errorf("a 204 with a body: %q", w.Body.String())
			}
			if tc.wantError != "" {
				if got := errorOf(t, w); got != tc.wantError {
					t.Errorf("error = %q, want %q", got, tc.wantError)
				}
			}
			if strings.Contains(w.Body.String(), "connection refused") {
				t.Errorf("the response carries the cause: %s", w.Body.String())
			}
		})
	}
}

// TestHeardFromHandler_ChecksTheAnswer sends the owner's bodies to a store that would accept anything: every answer of
// the question (skipped included) is written as sent; words go only with other, are stored cleaned (line breaks and tabs
// as spaces, invisible characters removed, ends trimmed) and counted in characters, not bytes: 200 two-byte characters
// pass and 201 do not; words that clean to nothing are no words, with any answer. Anything else is a 400 with its
// sentence and writes nothing: an answer outside the list (not_asked, a wrong case, empty, a number), words with another
// answer, words too long, a body that is not JSON.
//
// MUST FAIL ON: skipped or any answer refused; not_asked or an unknown value accepted; words kept with another answer;
// bytes counted instead of characters; untrimmed or uncleaned words stored; empty words stored as "".
func TestHeardFromHandler_ChecksTheAnswer(t *testing.T) {
	team := uuid.New().String()
	str := func(s string) *string { return &s }
	twoHundred := strings.Repeat("é", database.HeardFromOtherMaxChars)
	type stored struct {
		answer string
		other  *string
	}
	for _, tc := range []struct {
		name      string
		body      string
		want      *stored // nil: refused
		wantError string
	}{
		{"Google search", `{"answer":"google_search"}`, &stored{answer: "google_search"}, ""},
		{"Google ad", `{"answer":"google_ad"}`, &stored{answer: "google_ad"}, ""},
		{"X", `{"answer":"x"}`, &stored{answer: "x"}, ""},
		{"LinkedIn", `{"answer":"linkedin"}`, &stored{answer: "linkedin"}, ""},
		{"Friend or colleague", `{"answer":"friend"}`, &stored{answer: "friend"}, ""},
		{"A directory", `{"answer":"directory"}`, &stored{answer: "directory"}, ""},
		{"An AI assistant", `{"answer":"ai_assistant"}`, &stored{answer: "ai_assistant"}, ""},
		{"Other with no words", `{"answer":"other"}`, &stored{answer: "other"}, ""},
		{"Skip", `{"answer":"skipped"}`, &stored{answer: "skipped"}, ""},
		{"Other with words", `{"answer":"other","other":"  A podcast\tabout privacy\n "}`, &stored{answer: "other", other: str("A podcast about privacy")}, ""},
		{"Other with blank words", `{"answer":"other","other":"   "}`, &stored{answer: "other"}, ""},
		{"Other with invisible words only", `{"answer":"other","other":"​⁦"}`, &stored{answer: "other"}, ""},
		{"Other with a NUL inside", `{"answer":"other","other":"news\u0000letter"}`, &stored{answer: "other", other: str("newsletter")}, ""},
		{"Other with 200 two-byte characters", `{"answer":"other","other":"` + twoHundred + `"}`, &stored{answer: "other", other: str(twoHundred)}, ""},
		{"Other with 200 characters and an invisible one", `{"answer":"other","other":"` + twoHundred + `​"}`, &stored{answer: "other", other: str(twoHundred)}, ""},
		{"Other with 201 characters", `{"answer":"other","other":"` + twoHundred + `a"}`, nil, heardFromTooLongMessage},
		{"another answer with empty words", `{"answer":"x","other":""}`, &stored{answer: "x"}, ""},
		{"another answer with null words", `{"answer":"x","other":null}`, &stored{answer: "x"}, ""},
		{"another answer with words", `{"answer":"x","other":"a friend"}`, nil, heardFromWordsMessage},
		{"a skip with words", `{"answer":"skipped","other":"later"}`, nil, heardFromWordsMessage},
		{"the migration's not_asked", `{"answer":"not_asked"}`, nil, heardFromChooseMessage},
		{"a wrong case", `{"answer":"Google_Search"}`, nil, heardFromChooseMessage},
		{"an unknown answer", `{"answer":"radio"}`, nil, heardFromChooseMessage},
		{"an empty answer", `{"answer":""}`, nil, heardFromChooseMessage},
		{"no answer", `{}`, nil, heardFromChooseMessage},
		{"a number", `{"answer":5}`, nil, heardFromChooseMessage},
		{"words that are a number", `{"answer":"other","other":5}`, nil, heardFromChooseMessage},
		{"not JSON", `answer=x`, nil, heardFromChooseMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := fakeHeardFromStore{role: "owner", found: true}
			w := postHeardFrom(heardFromRouter(&store, "owner-1"), team, tc.body)
			if tc.want == nil {
				if w.Code != http.StatusBadRequest || len(store.writes) != 0 {
					t.Fatalf("status = %d with writes %+v, want 400 and none (%s)", w.Code, store.writes, w.Body.String())
				}
				if got := errorOf(t, w); got != tc.wantError {
					t.Errorf("error = %q, want %q", got, tc.wantError)
				}
				return
			}
			if w.Code != http.StatusNoContent || len(store.writes) != 1 {
				t.Fatalf("status = %d with writes %+v, want 204 and one (%s)", w.Code, store.writes, w.Body.String())
			}
			got := store.writes[0]
			if got.answer != tc.want.answer {
				t.Errorf("answer = %q, want %q", got.answer, tc.want.answer)
			}
			switch {
			case tc.want.other == nil && got.other != nil:
				t.Errorf("words = %q, want none", *got.other)
			case tc.want.other != nil && (got.other == nil || *got.other != *tc.want.other):
				t.Errorf("words = %v, want %q", got.other, *tc.want.other)
			}
		})
	}
}

// TestHeardFromAnswers_AreTheQuestionsInOrder pins the answers the route takes against the ruled list (R167): eight
// answers in the question's order, then skipped; and the column's values are those plus not_asked.
//
// MUST FAIL ON: an answer dropped, added or renamed without the migration and this list changing together.
func TestHeardFromAnswers_AreTheQuestionsInOrder(t *testing.T) {
	want := []string{"google_search", "google_ad", "x", "linkedin", "friend", "directory", "ai_assistant", "other", "skipped"}
	if got := database.HeardFromAnswers(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("HeardFromAnswers() = %v, want %v", got, want)
	}
	if got := database.HeardFromOutcomes(); strings.Join(got, ",") != strings.Join(append(want, "not_asked"), ",") {
		t.Errorf("HeardFromOutcomes() = %v, want the answers then not_asked", got)
	}
	// Each call is its own slice: a caller appending to one never changes the next.
	a := database.HeardFromAnswers()
	_ = append(a[:1], "changed")
	if database.HeardFromAnswers()[1] != "google_ad" {
		t.Error("HeardFromAnswers() shares its backing array between calls")
	}
}

// TestHeardFromAsked_OnlyACloudOwnerOfAnOpenQuestionIsAsked: heard_from_asked is false for exactly one case, Cloud, the
// team's owner, the question open; true for an admin, a member or an unknown role, for a question with an outcome, and
// in the Community Edition.
//
// MUST FAIL ON: an admin or a member asked; a team with an answer, a skip or not_asked asked again; the Community
// Edition asking.
func TestHeardFromAsked_OnlyACloudOwnerOfAnOpenQuestionIsAsked(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cloud bool
		role  string
		open  bool
		want  bool
	}{
		{"Cloud, the owner, the question open", true, "owner", true, false},
		{"Cloud, the owner, an outcome recorded", true, "owner", false, true},
		{"Cloud, an admin, the question open", true, "admin", true, true},
		{"Cloud, a member, the question open", true, "member", true, true},
		{"Cloud, an unknown role, the question open", true, "", true, true},
		{"the Community Edition, the owner, the question open", false, "owner", true, true},
		{"the Community Edition, the owner, an outcome recorded", false, "owner", false, true},
	} {
		if got := heardFromAsked(tc.cloud, tc.role, tc.open); got != tc.want {
			t.Errorf("%s: heardFromAsked = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestMeTeamResponse_HeardFromAskedIsAlwaysSent: /me's team carries heard_from_asked as a boolean whether it is false or
// true. A missing key would read as "asked" to a dashboard that defaults it, and as a broken server to one that does
// not, so the key may never be omitted.
//
// MUST FAIL ON: omitempty on the field (false would vanish), or a renamed key.
func TestMeTeamResponse_HeardFromAskedIsAlwaysSent(t *testing.T) {
	for _, asked := range []bool{false, true} {
		b, err := json.Marshal(meTeamResponse{ID: "t1", HeardFromAsked: asked, Features: []string{}})
		if err != nil {
			t.Fatal(err)
		}
		var keys map[string]any
		if err := json.Unmarshal(b, &keys); err != nil {
			t.Fatal(err)
		}
		if got, ok := keys["heard_from_asked"]; !ok || got != asked {
			t.Errorf("a team with heard_from_asked %v encodes as %s", asked, b)
		}
	}
}

// heardFromOf reads a team's three columns from the test database.
func heardFromOf(t *testing.T, db *database.Client, teamID string) (answer, other sql.NullString, at sql.NullTime) {
	t.Helper()
	if err := db.DB().QueryRowContext(context.Background(),
		`SELECT heard_from, heard_from_other, heard_from_at FROM organizations WHERE id = $1`, teamID,
	).Scan(&answer, &other, &at); err != nil {
		t.Fatalf("read the answer of %s: %v", teamID, err)
	}
	return answer, other, at
}

// TestHeardFromHandler_AgainstPostgres runs the route on a test database, on teams made the way sign-up makes them
// (CreateOrganizationWithOwner): a new team's question is open; no session, an admin, a member, the owner of another
// team and a team that does not exist are refused (401, 403, 403, 404, 404) and write nothing; the owner's answer with
// words is 204 and stores the answer, the cleaned words and the time; a second answer is 409 and the first stands; a
// skip on another team stores skipped with no words; a team older than the question (not_asked) refuses an answer.
//
// MUST FAIL ON: a second write replacing the first (no compare-and-set); a write by a role other than the owner; a
// statement that writes more than the path's team; a skip not stored; a new team that starts with an outcome.
func TestHeardFromHandler_AgainstPostgres(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner, stranger := uuid.New().String(), uuid.New().String()
	team, err := db.CreateOrganizationWithOwner(ctx, "Heard from", "heard-from-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed the team: %v", err)
	}
	cleanupOrgRoute(t, db, team.ID)
	other, err := db.CreateOrganizationWithOwner(ctx, "Elsewhere", "elsewhere-"+uuid.New().String()[:8], stranger)
	if err != nil {
		t.Fatalf("seed another team: %v", err)
	}
	cleanupOrgRoute(t, db, other.ID)
	admin := dbtesting.SeedOrgMemberAs(t, db, team.ID, uuid.New().String(), "admin")
	member := dbtesting.SeedOrgMemberAs(t, db, team.ID, uuid.New().String(), "member")

	if answer, _, at := heardFromOf(t, db, team.ID); answer.Valid || at.Valid {
		t.Fatalf("a new team starts with heard_from %q at %v, want an open question", answer.String, at.Time)
	}
	const body = `{"answer":"other","other":"  A newsletter  "}`
	for _, r := range []struct {
		who, user, teamID string
		want              int
	}{
		{"no session", "", team.ID, http.StatusUnauthorized},
		{"an admin", admin, team.ID, http.StatusForbidden},
		{"a member", member, team.ID, http.StatusForbidden},
		{"the owner of another team", stranger, team.ID, http.StatusNotFound},
		{"the owner, for a team that does not exist", owner, uuid.New().String(), http.StatusNotFound},
	} {
		if w := postHeardFrom(heardFromRouter(db, r.user), r.teamID, body); w.Code != r.want {
			t.Errorf("%s: status = %d, want %d (%s)", r.who, w.Code, r.want, w.Body.String())
		}
	}
	if answer, _, at := heardFromOf(t, db, team.ID); answer.Valid || at.Valid {
		t.Fatalf("heard_from = %q at %v after refused calls only, want an open question", answer.String, at.Time)
	}

	if w := postHeardFrom(heardFromRouter(db, owner), team.ID, body); w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Fatalf("the owner's answer: status = %d, body %q; want 204 and no body", w.Code, w.Body.String())
	}
	answer, words, first := heardFromOf(t, db, team.ID)
	if answer.String != "other" || words.String != "A newsletter" || !first.Valid {
		t.Fatalf("stored (%q, %q, at %v), want (other, \"A newsletter\", a time)", answer.String, words.String, first.Time)
	}
	w := postHeardFrom(heardFromRouter(db, owner), team.ID, `{"answer":"x"}`)
	if w.Code != http.StatusConflict || errorOf(t, w) != heardFromAnsweredMessage {
		t.Fatalf("the owner's second answer: status = %d (%s), want 409 with %q", w.Code, w.Body.String(), heardFromAnsweredMessage)
	}
	if again, againWords, at := heardFromOf(t, db, team.ID); again.String != "other" || againWords.String != "A newsletter" || !at.Time.Equal(first.Time) {
		t.Errorf("after the second answer: (%q, %q, at %v), want the first (other, \"A newsletter\", at %v)", again.String, againWords.String, at.Time, first.Time)
	}
	if answer, _, at := heardFromOf(t, db, other.ID); answer.Valid || at.Valid {
		t.Errorf("another team's heard_from = %q at %v, want an open question", answer.String, at.Time)
	}

	if w := postHeardFrom(heardFromRouter(db, stranger), other.ID, `{"answer":"skipped"}`); w.Code != http.StatusNoContent {
		t.Fatalf("a skip: status = %d (%s), want 204", w.Code, w.Body.String())
	}
	if answer, words, at := heardFromOf(t, db, other.ID); answer.String != "skipped" || words.Valid || !at.Valid {
		t.Errorf("after a skip: (%q, words %v, at %v), want (skipped, none, a time)", answer.String, words.Valid, at.Valid)
	}

	older, err := db.CreateOrganizationWithOwner(ctx, "Older", "older-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed a team older than the question: %v", err)
	}
	cleanupOrgRoute(t, db, older.ID)
	if _, err := db.DB().ExecContext(ctx, `UPDATE organizations SET heard_from = 'not_asked', heard_from_at = NOW() WHERE id = $1`, older.ID); err != nil {
		t.Fatalf("stamp the team not_asked: %v", err)
	}
	if w := postHeardFrom(heardFromRouter(db, owner), older.ID, `{"answer":"x"}`); w.Code != http.StatusConflict {
		t.Errorf("an answer for a team older than the question: status = %d (%s), want 409", w.Code, w.Body.String())
	}
	if answer, _, _ := heardFromOf(t, db, older.ID); answer.String != "not_asked" {
		t.Errorf("the older team's heard_from = %q after an answer was refused, want not_asked", answer.String)
	}
}

// TestMeHandler_HeardFromAskedFollowsTheTeamsQuestion: on a test database, one person in four teams. The team they own
// and that has no outcome reads heard_from_asked false (in Cloud; the Community Edition never asks), and true once they
// answered; a team they own that is older than the question (not_asked) reads true; a team where they are an admin and
// one where they are a member read true, though both questions are open.
//
// MUST FAIL ON: ListUserTeams not reading heard_from_at; MeHandler not passing it on; the role or the outcome ignored.
func TestMeHandler_HeardFromAskedFollowsTheTeamsQuestion(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	user := uuid.New().String()
	seed := func(role string) string {
		t.Helper()
		team := dbtesting.SeedOrg(t, db)
		cleanupTombstoneOrg(t, db, team)
		dbtesting.SeedBuiltinRoles(t, db, team)
		dbtesting.SeedOrgMemberAs(t, db, team, user, role)
		return team
	}
	owned, older, administered, joined := seed("owner"), seed("owner"), seed("admin"), seed("member")
	if _, err := db.DB().ExecContext(ctx, `UPDATE organizations SET heard_from = 'not_asked', heard_from_at = NOW() WHERE id = $1`, older); err != nil {
		t.Fatalf("stamp the older team not_asked: %v", err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", user) })
	r.GET("/me", MeHandler(db, features.Off()))
	askedOnMe := func() map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/me", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
		}
		var body meBody
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v (%s)", err, w.Body.String())
		}
		asked := map[string]any{}
		for _, team := range body.Teams {
			v, ok := team["heard_from_asked"]
			if !ok {
				t.Fatalf("a team has no heard_from_asked key: %s", w.Body.String())
			}
			asked[team["id"].(string)] = v
		}
		return asked
	}

	got := askedOnMe()
	for team, want := range map[string]bool{owned: !edition.IsCloud(), older: true, administered: true, joined: true} {
		if got[team] != want {
			t.Errorf("before an answer, team %s reads heard_from_asked = %v, want %v (all: %v)", team, got[team], want, got)
		}
	}
	if found, err := db.RecordHeardFrom(ctx, owned, database.HeardFromFriend, nil); err != nil || !found {
		t.Fatalf("RecordHeardFrom = (%v, %v), want (true, nil)", found, err)
	}
	if got := askedOnMe(); got[owned] != true {
		t.Errorf("after the answer, the owned team reads heard_from_asked = %v, want true", got[owned])
	}
}
