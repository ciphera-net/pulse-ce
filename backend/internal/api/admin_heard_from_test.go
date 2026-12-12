//go:build !community

package api

// GET /internal/admin/heard-from/weekly (Warden's weekly page, rulings R166 to R169). The counting and the route run
// anywhere; TestAdminHeardFromWeekly_AgainstPostgres needs a test database (CI's integration step,
// ci/selectors/test/integration/internal/api/heard-from.txt).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func hfAt(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func hfAnswer(s string) *string { return &s }

// cellOf is one week's count for one answer.
func cellOf(t *testing.T, w heardFromWeek, answer string) heardFromCell {
	t.Helper()
	for _, c := range w.Answers {
		if c.Answer == answer {
			return c
		}
	}
	t.Fatalf("week %s has no column %q", w.Week, answer)
	return heardFromCell{}
}

// TestIsoWeekStart_IsMondayMidnightUTC: a week starts on Monday 00:00 UTC whatever the day, the hour or the location of
// the instant, and an ISO year ends where ISO says (2026 has 53 weeks: 2 January 2027 is in 2026-W53).
//
// MUST FAIL ON: a week starting on Sunday; a local midnight instead of UTC's; the calendar year used for the label.
func TestIsoWeekStart_IsMondayMidnightUTC(t *testing.T) {
	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		in        time.Time
		want      string
		wantLabel string
	}{
		{time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC), "2026-12-07T00:00:00Z", "2026-W50"},
		{time.Date(2026, 12, 8, 13, 49, 0, 0, time.UTC), "2026-12-07T00:00:00Z", "2026-W50"},
		{time.Date(2026, 12, 13, 23, 59, 59, 0, time.UTC), "2026-12-07T00:00:00Z", "2026-W50"},
		{time.Date(2026, 12, 14, 0, 30, 0, 0, brussels), "2026-12-07T00:00:00Z", "2026-W50"}, // Sunday 23:30 UTC
		{time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC), "2026-12-28T00:00:00Z", "2026-W53"},
		{time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC), "2027-01-04T00:00:00Z", "2027-W01"},
	} {
		got := isoWeekStart(tc.in)
		if got.Format(time.RFC3339) != tc.want {
			t.Errorf("isoWeekStart(%s) = %s, want %s", tc.in, got.Format(time.RFC3339), tc.want)
		}
		if out, err := countHeardFrom(tc.in, 1, nil); err != nil || out.Weeks[0].Week != tc.wantLabel {
			t.Errorf("the week of %s is labelled %+v (%v), want %s", tc.in, out, err, tc.wantLabel)
		}
	}
}

// TestCountHeardFrom_CountsTeamsAndPayingPerWeekAndAnswer: three weeks, newest first, each with every column in order and
// zero where nothing was counted; each team in the week it was created; paying is billing's "subscribed" (an active,
// trialing or past-due subscription with an id), never a grant, a canceled or free row, a row with no limit, or no row.
//
// MUST FAIL ON: weeks oldest first or one missing; a column missing or out of order; a team in the wrong week; a grant,
// a canceled subscription or a free team counted as paying; a week's totals that are not its columns added up.
func TestCountHeardFrom_CountsTeamsAndPayingPerWeekAndAnswer(t *testing.T) {
	now := hfAt(t, "2026-12-09T10:00:00Z") // a Wednesday in 2026-W50
	paid := func(status string) database.HeardFromTeam {
		return database.HeardFromTeam{HasBillingRow: true, SubscriptionStatus: status, PageviewLimit: 100000, SubscriptionID: "sub_1"}
	}
	team := func(created string, answer *string, billing database.HeardFromTeam) database.HeardFromTeam {
		billing.CreatedAt = hfAt(t, created)
		billing.HeardFrom = answer
		return billing
	}
	teams := []database.HeardFromTeam{
		// 2026-W50 (this week, partial)
		team("2026-12-07T00:00:00Z", hfAnswer("google_search"), paid("active")),
		team("2026-12-08T09:00:00Z", hfAnswer("google_search"), database.HeardFromTeam{}),
		team("2026-12-09T09:59:59Z", nil, database.HeardFromTeam{}),
		team("2026-12-08T10:00:00Z", hfAnswer("other"), paid("trialing")),
		// 2026-W49
		team("2026-12-06T23:59:59Z", hfAnswer("ai_assistant"), paid("past_due")),
		team("2026-11-30T00:00:00Z", hfAnswer("ai_assistant"), database.HeardFromTeam{HasBillingRow: true, SubscriptionStatus: "active", PageviewLimit: 100000}), // a grant
		team("2026-12-01T12:00:00Z", hfAnswer("skipped"), database.HeardFromTeam{HasBillingRow: true, SubscriptionStatus: "canceled", PageviewLimit: 100000, SubscriptionID: "sub_2"}),
		team("2026-12-02T12:00:00Z", hfAnswer("linkedin"), database.HeardFromTeam{HasBillingRow: true, SubscriptionStatus: "", PageviewLimit: 10000}),
		team("2026-12-03T12:00:00Z", hfAnswer("x"), database.HeardFromTeam{HasBillingRow: true, SubscriptionStatus: "active", PageviewLimit: 0, SubscriptionID: "sub_3"}),
		// 2026-W48: nothing. 2026-W47: a team from before the question.
		team("2026-11-17T08:00:00Z", hfAnswer("not_asked"), paid("active")),
	}
	out, err := countHeardFrom(now, 4, teams)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(out.Answers, ",") != "google_search,google_ad,x,linkedin,friend,directory,ai_assistant,other,skipped,not_answered,not_asked" {
		t.Fatalf("columns = %v", out.Answers)
	}
	if out.WeekBasis != "iso_week_utc" || out.PayingBasis != "subscribed" || out.CountedAt != "2026-12-09T10:00:00Z" {
		t.Errorf("bases (%q, %q) counted at %q", out.WeekBasis, out.PayingBasis, out.CountedAt)
	}
	var labels []string
	for i, w := range out.Weeks {
		labels = append(labels, w.Week)
		if len(w.Answers) != len(out.Answers) {
			t.Fatalf("week %s has %d columns, want %d", w.Week, len(w.Answers), len(out.Answers))
		}
		teamsSum, payingSum := 0, 0
		for j, c := range w.Answers {
			if c.Answer != out.Answers[j] {
				t.Errorf("week %s column %d is %q, want %q", w.Week, j, c.Answer, out.Answers[j])
			}
			teamsSum += c.Teams
			payingSum += c.Paying
		}
		if w.Teams != teamsSum || w.Paying != payingSum {
			t.Errorf("week %s totals (%d, %d), want its columns added up (%d, %d)", w.Week, w.Teams, w.Paying, teamsSum, payingSum)
		}
		if w.Partial != (i == 0) {
			t.Errorf("week %s partial = %v", w.Week, w.Partial)
		}
	}
	if strings.Join(labels, ",") != "2026-W50,2026-W49,2026-W48,2026-W47" {
		t.Fatalf("weeks = %v, want newest first", labels)
	}
	if w := out.Weeks[0]; w.Start != "2026-12-07T00:00:00Z" || w.End != "2026-12-14T00:00:00Z" {
		t.Errorf("this week runs %s to %s", w.Start, w.End)
	}

	for _, c := range []struct {
		week          int
		column        string
		teams, paying int
	}{
		{0, "google_search", 2, 1},
		{0, "other", 1, 1},
		{0, "not_answered", 1, 0},
		{1, "ai_assistant", 2, 1}, // past_due with an id pays; the grant does not
		{1, "skipped", 1, 0},      // canceled
		{1, "linkedin", 1, 0},     // free row
		{1, "x", 1, 0},            // no limit
		{2, "google_search", 0, 0},
		{3, "not_asked", 1, 1},
	} {
		got := cellOf(t, out.Weeks[c.week], c.column)
		if got.Teams != c.teams || got.Paying != c.paying {
			t.Errorf("%s, %s: (%d teams, %d paying), want (%d, %d)", out.Weeks[c.week].Week, c.column, got.Teams, got.Paying, c.teams, c.paying)
		}
	}
	for i, want := range []struct{ teams, paying int }{{4, 2}, {5, 1}, {0, 0}, {1, 1}} {
		if w := out.Weeks[i]; w.Teams != want.teams || w.Paying != want.paying {
			t.Errorf("%s totals (%d, %d), want (%d, %d)", w.Week, w.Teams, w.Paying, want.teams, want.paying)
		}
	}
}

// TestCountHeardFrom_RefusesWhatItCannotCount: a team outside the weeks counted, an outcome that is no column, and a
// stored value named like the open-question column are errors, never dropped or folded into another column.
//
// MUST FAIL ON: a team silently left out, which would make a week's totals lie.
func TestCountHeardFrom_RefusesWhatItCannotCount(t *testing.T) {
	now := hfAt(t, "2026-12-09T10:00:00Z")
	for name, team := range map[string]database.HeardFromTeam{
		"before the range":      {CreatedAt: hfAt(t, "2026-11-29T23:59:59Z"), HeardFrom: hfAnswer("x")},
		"after the range":       {CreatedAt: hfAt(t, "2026-12-14T00:00:00Z"), HeardFrom: hfAnswer("x")},
		"an unknown outcome":    {CreatedAt: hfAt(t, "2026-12-08T00:00:00Z"), HeardFrom: hfAnswer("radio")},
		"a stored not_answered": {CreatedAt: hfAt(t, "2026-12-08T00:00:00Z"), HeardFrom: hfAnswer("not_answered")},
	} {
		if out, err := countHeardFrom(now, 2, []database.HeardFromTeam{team}); err == nil {
			t.Errorf("%s: counted as %+v, want an error", name, out)
		}
	}
}

// heardFromSource is a fake read: the range it was asked for, and what it answers.
type heardFromSource struct {
	from, to time.Time
	teams    []database.HeardFromTeam
	err      error
}

func (s *heardFromSource) ListHeardFromTeams(_ context.Context, from, to time.Time) ([]database.HeardFromTeam, error) {
	s.from, s.to = from, to
	return s.teams, s.err
}

func heardFromAdminRouter(src heardFromWeeklySource) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret, InternalSecretID: "the-id-service-secret"}
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin", RequireInternalCaller("admin", InternalCallerWarden))
	ga.GET("/heard-from/weekly", AdminHeardFromWeeklyHandler(src))
	return r
}

func getHeardFromWeekly(r *gin.Engine, secret, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/internal/admin/heard-from/weekly"+query, nil)
	if secret != "" {
		req.Header.Set("X-Internal-Secret", secret)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestAdminHeardFromWeekly_TakesOneToFiftyTwoWeeks: no ?weeks= is twelve weeks, 1 and 52 are taken, and the read asks
// for exactly those whole weeks (Monday to Monday, the current one included); 0, 53, a negative, a fraction and a word
// are a 400 that reads nothing.
//
// MUST FAIL ON: a default other than twelve; a range that is not the weeks answered; a silent clamp of 53 or 0.
func TestAdminHeardFromWeekly_TakesOneToFiftyTwoWeeks(t *testing.T) {
	for _, tc := range []struct {
		query string
		weeks int
	}{{"", 12}, {"?weeks=1", 1}, {"?weeks=52", 52}, {"?weeks=12", 12}} {
		src := &heardFromSource{}
		w := getHeardFromWeekly(heardFromAdminRouter(src), testInternalSecret, tc.query)
		if w.Code != http.StatusOK {
			t.Fatalf("%q: status %d (%s)", tc.query, w.Code, w.Body.String())
		}
		var got heardFromWeeklyResponse
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Weeks) != tc.weeks {
			t.Fatalf("%q: %d weeks, want %d", tc.query, len(got.Weeks), tc.weeks)
		}
		oldest := got.Weeks[len(got.Weeks)-1].Start
		if src.from.Format(time.RFC3339) != oldest || src.to.Format(time.RFC3339) != got.Weeks[0].End ||
			src.from.Weekday() != time.Monday || src.to.Sub(src.from) != time.Duration(tc.weeks)*7*24*time.Hour {
			t.Errorf("%q: read [%s, %s), want [%s, %s): whole weeks", tc.query, src.from, src.to, oldest, got.Weeks[0].End)
		}
	}
	for _, q := range []string{"?weeks=0", "?weeks=53", "?weeks=-1", "?weeks=1.5", "?weeks=all"} {
		src := &heardFromSource{}
		if w := getHeardFromWeekly(heardFromAdminRouter(src), testInternalSecret, q); w.Code != http.StatusBadRequest || !src.from.IsZero() {
			t.Errorf("%s: status %d, read %v; want 400 and no read", q, w.Code, !src.from.IsZero())
		}
	}
}

// TestAdminHeardFromWeekly_IsWardensAlone: no key, 401; a wrong key, 401; another caller's key (ciphera-id's), 403;
// Warden's, 200.
func TestAdminHeardFromWeekly_IsWardensAlone(t *testing.T) {
	r := heardFromAdminRouter(&heardFromSource{})
	for _, c := range []struct {
		name   string
		secret string
		want   int
	}{{"no key", "", http.StatusUnauthorized}, {"a wrong key", "not-a-key", http.StatusUnauthorized},
		{"another caller's key", "the-id-service-secret", http.StatusForbidden}, {"Warden's key", testInternalSecret, http.StatusOK}} {
		if w := getHeardFromWeekly(r, c.secret, ""); w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.want)
		}
	}
}

// TestAdminHeardFromWeekly_AFailedReadIsA500: a read that fails answers 500 with the route's sentence and not the cause,
// and so does a team the counting refuses; never a partial count.
func TestAdminHeardFromWeekly_AFailedReadIsA500(t *testing.T) {
	for name, src := range map[string]*heardFromSource{
		"the read fails":     {err: errors.New("database down")},
		"an unknown outcome": {teams: []database.HeardFromTeam{{CreatedAt: time.Now(), HeardFrom: hfAnswer("radio")}}},
	} {
		w := getHeardFromWeekly(heardFromAdminRouter(src), testInternalSecret, "")
		if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "could not be read") ||
			strings.Contains(w.Body.String(), "database down") || strings.Contains(w.Body.String(), "radio") {
			t.Errorf("%s: %d %s; want a 500 with the route's sentence and not the cause", name, w.Code, w.Body.String())
		}
	}
}

// TestAdminHeardFromWeekly_IsMountedOnlyOnTheInternalAdminSurface reads the server's wiring: one mount, on internalAdmin,
// GET; a comment naming the handler does not count as a mount.
func TestAdminHeardFromWeekly_IsMountedOnlyOnTheInternalAdminSurface(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	code := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(src), "")
	code = regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(code, "")
	var mounts []string
	for _, line := range strings.Split(code, "\n") {
		if strings.Contains(line, "AdminHeardFromWeeklyHandler") {
			mounts = append(mounts, strings.TrimSpace(line))
		}
	}
	if len(mounts) != 1 {
		t.Fatalf("AdminHeardFromWeeklyHandler must be mounted exactly once, found %d: %v", len(mounts), mounts)
	}
	if !regexp.MustCompile(`^internalAdmin\.GET\("/heard-from/weekly", api\.AdminHeardFromWeeklyHandler\(db\)\)$`).MatchString(mounts[0]) {
		t.Errorf("mounted outside internalAdmin, or with the wrong verb or path:\n  %s", mounts[0])
	}
}

// heardFromKeys is every JSON key the weekly answer may carry. Anything else is new data, to be looked at before it
// ships.
var heardFromKeys = map[string]bool{
	"answers": true, "weeks": true, "week_basis": true, "paying_basis": true, "counted_at": true,
	"week": true, "start": true, "end": true, "partial": true, "teams": true, "paying": true, "answer": true,
}

// collectKeys adds every object key in v to keys.
func collectKeys(v any, keys map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			keys[k] = true
			collectKeys(e, keys)
		}
	case []any:
		for _, e := range x {
			collectKeys(e, keys)
		}
	}
}

// TestAdminHeardFromWeekly_AgainstPostgres seeds teams on a test database in three weeks of 1999 (no other test makes a
// team then; the counts are taken against a reading before the seeds, so a team someone else left there changes
// nothing): answers with and without words, a skip, an open question, a team older than the question, paying and
// non-paying billing rows. The counts are the seeds'; the answer, encoded as the route sends it, carries only the
// known keys, and none of the teams' ids, names, slugs, nor the words under Other. Then the route itself answers on the
// real read.
//
// MUST FAIL ON: the read counting a team twice (a join that multiplies rows), a team in the wrong week, a grant counted
// as paying, or any team's id, name, slug or words in the answer.
func TestAdminHeardFromWeekly_AgainstPostgres(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	now := hfAt(t, "1999-03-24T12:00:00Z") // a Wednesday in 1999-W12
	const weeks = 3

	before, err := heardFromWeekly(ctx, db, weeks, now)
	if err != nil {
		t.Fatalf("the reading before the seeds: %v", err)
	}

	type seed struct {
		created      string
		answer       *string
		words        *string
		status, subs string // billing row; status "-" is no row
	}
	marker := "hf-" + uuid.New().String()[:8]
	seeds := []seed{
		{"1999-03-22T00:00:00Z", hfAnswer("other"), hfAnswer(marker + " podcast words"), "active", marker + "-sub-1"},
		{"1999-03-23T08:00:00Z", hfAnswer("other"), nil, "-", ""},
		{"1999-03-24T11:00:00Z", nil, nil, "trialing", marker + "-sub-2"},
		{"1999-03-21T23:59:59Z", hfAnswer("friend"), nil, "active", ""}, // 1999-W11, a grant
		{"1999-03-15T00:00:00Z", hfAnswer("skipped"), nil, "past_due", marker + "-sub-3"},
		{"1999-03-10T00:00:00Z", hfAnswer("not_asked"), nil, "canceled", marker + "-sub-4"}, // 1999-W10
	}
	var ids, names, slugs []string
	for i, s := range seeds {
		id := uuid.New().String()
		name := marker + " team " + string(rune('A'+i))
		slug := marker + "-slug-" + string(rune('a'+i))
		ids, names, slugs = append(ids, id), append(names, name), append(slugs, slug)
		var at any
		if s.answer != nil {
			at = hfAt(t, s.created)
		}
		if _, err := db.DB().ExecContext(ctx, `
			INSERT INTO organizations (id, name, slug, created_at, updated_at, heard_from, heard_from_other, heard_from_at)
			VALUES ($1, $2, $3, $4, $4, $5, $6, $7)`, id, name, slug, hfAt(t, s.created), s.answer, s.words, at); err != nil {
			t.Fatalf("seed team %d: %v", i, err)
		}
		t.Cleanup(func() {
			_, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, id)
			_, _ = db.DB().Exec(`DELETE FROM organizations WHERE id = $1`, id)
		})
		if s.status != "-" {
			if _, err := db.DB().ExecContext(ctx, `
				INSERT INTO organization_billing (organization_id, plan_id, pageview_limit, subscription_status, billing_subscription_id)
				VALUES ($1, 'business', 100000, $2, $3)`, id, s.status, s.subs); err != nil {
				t.Fatalf("seed the billing row of team %d: %v", i, err)
			}
		}
	}

	after, err := heardFromWeekly(ctx, db, weeks, now)
	if err != nil {
		t.Fatalf("the reading after the seeds: %v", err)
	}
	delta := func(week int, column string) (teams, paying int) {
		a, b := cellOf(t, after.Weeks[week], column), cellOf(t, before.Weeks[week], column)
		return a.Teams - b.Teams, a.Paying - b.Paying
	}
	for _, c := range []struct {
		week          int
		column        string
		teams, paying int
	}{
		{0, "other", 2, 1},
		{0, "not_answered", 1, 1},
		{1, "friend", 1, 0},
		{1, "skipped", 1, 1},
		{2, "not_asked", 1, 0},
	} {
		if teams, paying := delta(c.week, c.column); teams != c.teams || paying != c.paying {
			t.Errorf("%s, %s: the seeds added (%d teams, %d paying), want (%d, %d)", after.Weeks[c.week].Week, c.column, teams, paying, c.teams, c.paying)
		}
	}
	var labels []string
	for i, w := range after.Weeks {
		labels = append(labels, w.Week)
		if want := map[int]int{0: 3, 1: 2, 2: 1}[i]; w.Teams-before.Weeks[i].Teams != want {
			t.Errorf("%s: the seeds added %d teams, want %d", w.Week, w.Teams-before.Weeks[i].Teams, want)
		}
	}
	if strings.Join(labels, ",") != "1999-W12,1999-W11,1999-W10" {
		t.Errorf("weeks = %v", labels)
	}

	body, err := json.Marshal(after)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	collectKeys(decoded, keys)
	for k := range keys {
		if !heardFromKeys[k] {
			t.Errorf("the answer carries the key %q, which is not one of the counts' keys: %s", k, body)
		}
	}
	for _, secret := range append(append(append([]string{marker, "podcast", "-sub-"}, ids...), names...), slugs...) {
		if strings.Contains(string(body), secret) {
			t.Errorf("the answer carries %q: %s", secret, body)
		}
	}
	if regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`).Match(body) {
		t.Errorf("the answer carries an id: %s", body)
	}

	// The route itself, on the real read and today's weeks.
	if w := getHeardFromWeekly(heardFromAdminRouter(db), testInternalSecret, "?weeks=2"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"paying_basis":"subscribed"`) {
		t.Errorf("the route on the real read: %d %s", w.Code, w.Body.String())
	}
}
