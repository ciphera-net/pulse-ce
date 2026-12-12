//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The daily summary's tests follow the weekly's (weekly_summary_job_test.go, whose helpers they share: the two
// workspace ids, weeklySite, mustLoc), with one day in place of the week and the members who switched it on in place
// of the fan-out.

// ── fakes ──

type dailyProduce struct {
	org     string
	typ     notifications.NotificationType
	payload notifications.SummaryDailyPayload
	link    string
	opts    iris.ProduceOpts
}

type fakeDailyStore struct {
	mu         sync.Mutex
	sites      []*database.Site
	siteLists  int // how many times the site list was read
	rows       map[string]database.DailySummaryRow
	finished   map[string]string // org|day → status
	sitesSent  map[string]int
	recipients map[string]int
	members    map[string][]string
	produced   []dailyProduce
	produceErr error
}

func newFakeDailyStore(sites ...*database.Site) *fakeDailyStore {
	return &fakeDailyStore{sites: sites, rows: map[string]database.DailySummaryRow{}, finished: map[string]string{},
		sitesSent: map[string]int{}, recipients: map[string]int{}, members: map[string][]string{}}
}

func (f *fakeDailyStore) ListWeeklySummarySites(context.Context) ([]*database.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.siteLists++
	out := append([]*database.Site(nil), f.sites...)
	sort.SliceStable(out, func(a, b int) bool {
		if *out[a].OrganizationID != *out[b].OrganizationID {
			return *out[a].OrganizationID < *out[b].OrganizationID
		}
		return out[a].CreatedAt.Before(out[b].CreatedAt)
	})
	return out, nil
}

func (f *fakeDailyStore) ListDailySummaries(_ context.Context, from time.Time) ([]database.DailySummaryRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []database.DailySummaryRow
	for _, r := range f.rows {
		if !r.Day.Before(time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)) {
			out = append(out, r)
		}
	}
	return out, nil
}

// ClaimDailySummary mirrors the SQL: insert, or take over a claimed row whose claim is older than staleBefore.
func (f *fakeDailyStore) ClaimDailySummary(_ context.Context, orgID string, day, now, staleBefore time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := dailyKey(orgID, day)
	if r, ok := f.rows[k]; ok {
		if r.Status != database.DailySummaryClaimed || !r.ClaimedAt.Before(staleBefore) {
			return false, nil
		}
	}
	f.rows[k] = database.DailySummaryRow{OrganizationID: orgID, Day: day, Status: database.DailySummaryClaimed, ClaimedAt: now}
	return true, nil
}

func (f *fakeDailyStore) FinishDailySummary(_ context.Context, orgID string, day time.Time, status string, sites, recipients int, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := dailyKey(orgID, day)
	r, ok := f.rows[k]
	if !ok || r.Status != database.DailySummaryClaimed {
		return nil
	}
	r.Status = status
	f.rows[k] = r
	f.finished[k] = status
	f.sitesSent[k] = sites
	f.recipients[k] = recipients
	return nil
}

func (f *fakeDailyStore) CurrentOrgMembers(_ context.Context, orgID string, userIDs []string) ([]string, error) {
	var out []string
	for _, u := range userIDs {
		for _, m := range f.members[orgID] {
			if m == u {
				out = append(out, u)
			}
		}
	}
	return out, nil
}

func (f *fakeDailyStore) CreateAndFanoutEvent(_ context.Context, org string, typ notifications.NotificationType, payload json.RawMessage, link, _ *string, opts iris.ProduceOpts) (string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.produceErr != nil {
		return "", 0, f.produceErr
	}
	var p notifications.SummaryDailyPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", 0, err
	}
	f.produced = append(f.produced, dailyProduce{org: org, typ: typ, payload: p, link: *link, opts: opts})
	return "evt", len(opts.Recipients), nil
}

type fakeDailyReader struct {
	numbers map[string]WeeklySiteNumbers
	days    []time.Time
}

func (r *fakeDailyReader) DailySiteNumbers(_ context.Context, site *database.Site, day time.Time) (WeeklySiteNumbers, error) {
	r.days = append(r.days, day)
	return r.numbers[site.ID], nil
}

type fakeOptedIn struct {
	orgs  []iris.OptedInOrg
	err   error
	asked []string // product/category of every call
}

func (o *fakeOptedIn) OptedInMembers(_ context.Context, product, category string) ([]iris.OptedInOrg, error) {
	o.asked = append(o.asked, product+"/"+category)
	if o.err != nil {
		return nil, o.err
	}
	return o.orgs, nil
}

// dailyFloor is the floor of every test below that does not name its own.
var dailyFloor = time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)

// Thursday 26 November 2026, 08:30 in Brussels (CET, 07:30 UTC): the slot of 08:00 has passed; the day summarised is
// Wednesday 25 November.
var (
	dailyMorning = time.Date(2026, 11, 26, 7, 30, 0, 0, time.UTC)
	dailyDay     = time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
)

const (
	dailyUser1 = "aaaaaaaa-0000-4000-8000-000000000001"
	dailyUser2 = "aaaaaaaa-0000-4000-8000-000000000002"
	dailyUser3 = "aaaaaaaa-0000-4000-8000-000000000003"
	dailyGhost = "aaaaaaaa-0000-4000-8000-0000000000ff" // switched it on in Iris, no longer a member here
)

// newDailyJob returns a job with fake feature flags whose beta is on for both test workspaces, as a Ciphera team's is.
func newDailyJob(store *fakeDailyStore, reader *fakeDailyReader, opted *fakeOptedIn, now time.Time) (*DailySummaryJob, *featurestest.Fake) {
	j := NewDailySummaryJob(store, reader, opted, nil, DailySummaryConfig{NotBefore: dailyFloor, FrontendURL: "https://pulse.example/"}, func() time.Time { return now })
	flags := featurestest.New()
	flags.SetFor(features.DailySummary, orgA, orgB)
	j.SetFlags(flags)
	return j, flags
}

// oneSiteDaily is workspace A with one Brussels site that had visits on the day, three members, and two of them (plus
// somebody who left) switched on in Iris.
func oneSiteDaily() (*fakeDailyStore, *fakeDailyReader, *fakeOptedIn) {
	site := weeklySite("s1", orgA, "example.com", "Europe/Brussels", time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC))
	store := newFakeDailyStore(site)
	store.members[orgA] = []string{dailyUser1, dailyUser2, dailyUser3}
	reader := &fakeDailyReader{numbers: map[string]WeeklySiteNumbers{"s1": {
		Visitors: 124, VisitorsPrevious: 110, Pageviews: 387, PageviewsPrevious: 387,
		TopPages:   []string{"/", "/pricing"},
		TopSources: []WeeklySource{{Referrer: "google.com", Visitors: 54}},
	}}}
	opted := &fakeOptedIn{orgs: []iris.OptedInOrg{{OrgID: orgA, UserIDs: []string{dailyUser2, dailyGhost, dailyUser1}}}}
	return store, reader, opted
}

// ── the schedule ──

func TestDailySlot(t *testing.T) {
	brussels := mustLoc(t, "Europe/Brussels")
	la := mustLoc(t, "America/Los_Angeles")
	kiritimati := mustLoc(t, "Pacific/Kiritimati") // UTC+14
	for _, tc := range []struct {
		name      string
		now       time.Time
		loc       *time.Location
		slot, day string
	}{
		{"after the slot", time.Date(2026, 11, 26, 7, 30, 0, 0, time.UTC), brussels, "2026-11-26T08:00:00+01:00", "2026-11-25"},
		{"before the slot: yesterday's", time.Date(2026, 11, 26, 6, 30, 0, 0, time.UTC), brussels, "2026-11-25T08:00:00+01:00", "2026-11-24"},
		{"on the slot", time.Date(2026, 11, 26, 7, 0, 0, 0, time.UTC), brussels, "2026-11-26T08:00:00+01:00", "2026-11-25"},
		{"the day clocks go forward", time.Date(2026, 3, 29, 6, 30, 0, 0, time.UTC), brussels, "2026-03-29T08:00:00+02:00", "2026-03-28"},
		{"the day after they go back", time.Date(2026, 10, 26, 7, 30, 0, 0, time.UTC), brussels, "2026-10-26T08:00:00+01:00", "2026-10-25"},
		{"west of UTC", time.Date(2026, 11, 26, 16, 30, 0, 0, time.UTC), la, "2026-11-26T08:00:00-08:00", "2026-11-25"},
		{"a day ahead of UTC", time.Date(2026, 11, 25, 18, 30, 0, 0, time.UTC), kiritimati, "2026-11-26T08:00:00+14:00", "2026-11-25"},
		{"the first of a month", time.Date(2026, 12, 1, 7, 30, 0, 0, time.UTC), brussels, "2026-12-01T08:00:00+01:00", "2026-11-30"},
		{"New Year's Day", time.Date(2027, 1, 1, 7, 30, 0, 0, time.UTC), brussels, "2027-01-01T08:00:00+01:00", "2026-12-31"},
	} {
		slot, day := DailySlot(tc.now, tc.loc)
		if slot.Format(time.RFC3339) != tc.slot || day.Format("2006-01-02") != tc.day {
			t.Errorf("%s: slot %s day %s, want %s and %s", tc.name, slot.Format(time.RFC3339), day.Format("2006-01-02"), tc.slot, tc.day)
		}
		if day.Location() != time.UTC || day.Hour() != 0 {
			t.Errorf("%s: the day must be a civil date at UTC midnight: %v", tc.name, day)
		}
	}
}

// ── who gets it ──

// TestDailySummarySendsToTheMembersWhoSwitchedItOn: one event for the workspace's day, ADDRESSED to the members who
// switched it on and are still members (sorted), never fanned out; the day's numbers against the same weekday a week
// before, the day's own dashboard link, and the dedup key of the workspace's day.
func TestDailySummarySendsToTheMembersWhoSwitchedItOn(t *testing.T) {
	store, reader, opted := oneSiteDaily()
	j, _ := newDailyJob(store, reader, opted, dailyMorning)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(opted.asked) != 1 || opted.asked[0] != "pulse/summary_daily" {
		t.Errorf("Iris asked %v, want once about pulse/summary_daily", opted.asked)
	}
	if len(store.produced) != 1 {
		t.Fatalf("produced %d events, want 1", len(store.produced))
	}
	e := store.produced[0]
	if e.org != orgA || e.typ != notifications.SummaryDaily {
		t.Errorf("event %s/%s", e.org, e.typ)
	}
	if e.opts.DedupKey != "summary_daily:"+orgA+":2026-11-25" {
		t.Errorf("dedup key %q", e.opts.DedupKey)
	}
	var to []string
	for _, r := range e.opts.Recipients {
		if r.SubjectType != iris.SubjectTypeUser {
			t.Errorf("recipient subject type %q", r.SubjectType)
		}
		to = append(to, r.SubjectRef)
	}
	if strings.Join(to, ",") != dailyUser1+","+dailyUser2 {
		t.Errorf("addressed to %v, want the two current members who switched it on, sorted (not the one who left, not the one who did not)", to)
	}
	p := e.payload
	if p.Day != "2026-11-25" || len(p.Sites) != 1 || p.MoreSites != 0 {
		t.Fatalf("payload day %q sites %d more %d", p.Day, len(p.Sites), p.MoreSites)
	}
	s := p.Sites[0]
	if s.Visitors != 124 || s.VisitorsPrevious != 110 || s.Pageviews != 387 || s.PageviewsPrevious != 387 {
		t.Errorf("numbers %+v", s)
	}
	u, err := url.Parse(s.URL)
	if err != nil || u.Path != "/sites/s1" || u.Query().Get("period") != "custom" || u.Query().Get("start") != "2026-11-25" || u.Query().Get("end") != "2026-11-25" {
		t.Errorf("site link %q", s.URL)
	}
	if p.DashboardURL != s.URL || e.link != s.URL {
		t.Errorf("one site: the button opens its day: %q / %q", p.DashboardURL, e.link)
	}
	if len(s.TopSources) != 1 || s.TopSources[0].Label != "google.com" && s.TopSources[0].Label != "Google" {
		t.Errorf("sources %+v", s.TopSources)
	}
	k := dailyKey(orgA, dailyDay)
	if store.finished[k] != database.DailySummarySent || store.sitesSent[k] != 1 || store.recipients[k] != 2 {
		t.Errorf("recorded %q with %d sites and %d recipients", store.finished[k], store.sitesSent[k], store.recipients[k])
	}
	if len(reader.days) != 1 || !reader.days[0].Equal(dailyDay) {
		t.Errorf("read days %v, want the day before the slot", reader.days)
	}

	// The next pass leaves the finished day alone.
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Errorf("a second pass produced again (%d) or failed: %v", len(store.produced), err)
	}
}

// TestDailySummaryNobodySwitchedItOn: a pass with nobody switched on reads nothing at all, not even the site list, and
// records nothing; a workspace Iris lists with no people counts as nobody.
func TestDailySummaryNobodySwitchedItOn(t *testing.T) {
	for _, orgs := range [][]iris.OptedInOrg{nil, {}, {{OrgID: orgA}}, {{OrgID: orgA, UserIDs: []string{}}}} {
		store, reader, opted := oneSiteDaily()
		opted.orgs = orgs
		j, _ := newDailyJob(store, reader, opted, dailyMorning)
		if err := j.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if store.siteLists != 0 || len(reader.days) != 0 || len(store.rows) != 0 || len(store.produced) != 0 {
			t.Errorf("%v: nobody switched on, yet the pass read %d site lists, %d days, wrote %d rows, sent %d",
				orgs, store.siteLists, len(reader.days), len(store.rows), len(store.produced))
		}
	}
}

// TestDailySummaryIrisCannotSay: when Iris cannot say who switched it on, the pass fails and nobody is sent anything,
// rather than everybody.
func TestDailySummaryIrisCannotSay(t *testing.T) {
	store, reader, opted := oneSiteDaily()
	opted.err = fmt.Errorf("%w: 404", iris.ErrUnavailable)
	j, _ := newDailyJob(store, reader, opted, dailyMorning)
	if err := j.RunOnce(context.Background()); err == nil {
		t.Error("the pass must fail when Iris cannot answer")
	}
	if len(store.produced) != 0 || len(store.rows) != 0 || store.siteLists != 0 {
		t.Errorf("nothing may be read, claimed or sent: %d events, %d rows", len(store.produced), len(store.rows))
	}

	// A job built without Iris never runs a pass either.
	j = NewDailySummaryJob(store, reader, nil, nil, DailySummaryConfig{NotBefore: dailyFloor}, func() time.Time { return dailyMorning })
	j.SetFlags(featurestest.New())
	if err := j.RunOnce(context.Background()); err == nil || len(store.produced) != 0 {
		t.Errorf("no Iris: %v, %d events", err, len(store.produced))
	}
}

// TestDailySummaryMembersOnly: Iris's membership mirror can lag a removal: only people who are members here receive it,
// and a workspace where none of them is left is skipped with no row.
func TestDailySummaryMembersOnly(t *testing.T) {
	store, reader, opted := oneSiteDaily()
	opted.orgs = []iris.OptedInOrg{{OrgID: orgA, UserIDs: []string{dailyGhost}}}
	j, _ := newDailyJob(store, reader, opted, dailyMorning)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 || len(store.rows) != 0 || len(reader.days) != 0 {
		t.Errorf("only somebody who left switched it on: nothing read, claimed or sent (%d events, %d rows)", len(store.produced), len(store.rows))
	}
}

// TestDailySummaryBeta: a workspace outside the beta gets nothing and leaves no row, whoever switched it on.
func TestDailySummaryBeta(t *testing.T) {
	store, reader, opted := oneSiteDaily()
	j, flags := newDailyJob(store, reader, opted, dailyMorning)
	flags.SetFor(features.DailySummary, orgB)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 || len(store.rows) != 0 {
		t.Errorf("outside the beta: %d events, %d rows", len(store.produced), len(store.rows))
	}
}

// ── when ──

// TestDailySummaryWaitsForTheMorningAndForEverySite: nothing before 08:00 in the oldest site's timezone, and nothing
// until every site's day has ended: a second site in Los Angeles holds Wednesday until it ends there (08:00 UTC).
func TestDailySummaryWaitsForTheMorningAndForEverySite(t *testing.T) {
	store, reader, opted := oneSiteDaily()
	j, _ := newDailyJob(store, reader, opted, time.Date(2026, 11, 26, 6, 45, 0, 0, time.UTC)) // 07:45 in Brussels
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 0 || len(store.rows) != 0 {
		t.Errorf("before 08:00 nothing is sent (yesterday's slot is past its window): %d events, %d rows, %v", len(store.produced), len(store.rows), err)
	}

	store, reader, opted = oneSiteDaily()
	store.sites = append(store.sites, weeklySite("s2", orgA, "shop.example.com", "America/Los_Angeles", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)))
	j, _ = newDailyJob(store, reader, opted, time.Date(2026, 11, 26, 7, 55, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 0 {
		t.Errorf("Los Angeles is still on Wednesday: %d events, %v", len(store.produced), err)
	}
	j, _ = newDailyJob(store, reader, opted, time.Date(2026, 11, 26, 8, 5, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Errorf("once Wednesday ends in Los Angeles the day goes: %d events, %v", len(store.produced), err)
	}
}

// TestDailySummaryFloor: no slot before DAILY_SUMMARY_NOT_BEFORE is ever sent.
func TestDailySummaryFloor(t *testing.T) {
	store, reader, opted := oneSiteDaily()
	j := NewDailySummaryJob(store, reader, opted, nil, DailySummaryConfig{NotBefore: dailyMorning.Add(time.Hour)}, func() time.Time { return dailyMorning })
	flags := featurestest.New()
	flags.SetFor(features.DailySummary, orgA)
	j.SetFlags(flags)
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 0 || len(store.rows) != 0 {
		t.Errorf("a slot before the floor: %d events, %d rows, %v", len(store.produced), len(store.rows), err)
	}
}

// TestDailySummaryMissedNeverLate: a day claimed by a pass that died is tried again once the claim is stale, and
// recorded missed (never sent) once its window has closed.
func TestDailySummaryMissedNeverLate(t *testing.T) {
	store, reader, opted := oneSiteDaily()
	k := dailyKey(orgA, dailyDay)
	store.rows[k] = database.DailySummaryRow{OrganizationID: orgA, Day: dailyDay, Status: database.DailySummaryClaimed,
		ClaimedAt: time.Date(2026, 11, 26, 7, 1, 0, 0, time.UTC)}

	// Still claimed and fresh: the other replica is reading it.
	j, _ := newDailyJob(store, reader, opted, time.Date(2026, 11, 26, 7, 20, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 0 {
		t.Errorf("a fresh claim is left alone: %d events", len(store.produced))
	}
	// Stale, inside the window: claimed again and sent.
	j, _ = newDailyJob(store, reader, opted, time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 || store.finished[k] != database.DailySummarySent {
		t.Errorf("a stale claim in the window is sent: %d events, %q", len(store.produced), store.finished[k])
	}

	// Stale, past the window (12 hours after 07:00 UTC): recorded missed, never sent.
	store, reader, opted = oneSiteDaily()
	store.rows[k] = database.DailySummaryRow{OrganizationID: orgA, Day: dailyDay, Status: database.DailySummaryClaimed,
		ClaimedAt: time.Date(2026, 11, 26, 7, 1, 0, 0, time.UTC)}
	j, _ = newDailyJob(store, reader, opted, time.Date(2026, 11, 26, 19, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 || store.finished[k] != database.DailySummaryMissed {
		t.Errorf("past the window: %d events, recorded %q, want missed", len(store.produced), store.finished[k])
	}
}

// ── what ──

// TestDailySummaryQuietDay: no site had a visit: nothing is sent and the day is recorded quiet.
func TestDailySummaryQuietDay(t *testing.T) {
	store, reader, opted := oneSiteDaily()
	reader.numbers = map[string]WeeklySiteNumbers{"s1": {VisitorsPrevious: 40}}
	j, _ := newDailyJob(store, reader, opted, dailyMorning)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 || store.finished[dailyKey(orgA, dailyDay)] != database.DailySummaryQuiet {
		t.Errorf("a quiet day: %d events, recorded %q", len(store.produced), store.finished[dailyKey(orgA, dailyDay)])
	}
}

// TestDailySummarySeveralSites: most visitors first, at most ten listed and the rest counted, the button on the sites
// list, and sites with no visit that day left out.
func TestDailySummarySeveralSites(t *testing.T) {
	store, reader, opted := oneSiteDaily()
	reader.numbers = map[string]WeeklySiteNumbers{}
	for i := 0; i < 13; i++ {
		id := fmt.Sprintf("m%02d", i)
		store.sites = append(store.sites, weeklySite(id, orgA, id+".example.com", "Europe/Brussels", time.Date(2026, 3, 1, 0, 0, 0, i, time.UTC)))
		reader.numbers[id] = WeeklySiteNumbers{Visitors: int64(i), Pageviews: int64(2 * i)} // m00 had none
	}
	j, _ := newDailyJob(store, reader, opted, dailyMorning)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 1 {
		t.Fatalf("produced %d", len(store.produced))
	}
	p := store.produced[0].payload
	if len(p.Sites) != 10 || p.MoreSites != 2 || p.Sites[0].Domain != "m12.example.com" || p.DashboardURL != "https://pulse.example/sites" {
		t.Errorf("sites %d more %d first %q button %q", len(p.Sites), p.MoreSites, p.Sites[0].Domain, p.DashboardURL)
	}
	for _, s := range p.Sites {
		if s.TopPages == nil || s.TopSources == nil {
			t.Errorf("%s: pages and sources must be lists, never null", s.Domain)
		}
	}
}

// TestDailySummaryRefusedForGood: Iris refusing the day for good records it failed and is not retried.
func TestDailySummaryRefusedForGood(t *testing.T) {
	store, reader, opted := oneSiteDaily()
	store.produceErr = &iris.APIError{Status: 422, Body: iris.ErrorBody{Error: iris.ErrorDetail{Code: "payload_invalid", Terminal: true}}}
	j, _ := newDailyJob(store, reader, opted, dailyMorning)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.finished[dailyKey(orgA, dailyDay)]; got != database.DailySummaryFailed {
		t.Errorf("recorded %q, want failed", got)
	}

	// A passing failure leaves the day claimed, to be tried again.
	store, reader, opted = oneSiteDaily()
	store.produceErr = errors.New("iris unreachable")
	j, _ = newDailyJob(store, reader, opted, dailyMorning)
	if err := j.RunOnce(context.Background()); err == nil {
		t.Error("a passing failure must fail the pass")
	}
	if r := store.rows[dailyKey(orgA, dailyDay)]; r.Status != database.DailySummaryClaimed {
		t.Errorf("row %q, want still claimed", r.Status)
	}
}

// ── the switches ──

func TestDailySummaryTickHonoursTheKillSwitches(t *testing.T) {
	for _, sw := range []string{features.DailySummaryDisabled, features.CustomerEmailDisabled} {
		store, reader, opted := oneSiteDaily()
		j, flags := newDailyJob(store, reader, opted, dailyMorning)
		flags.Set(sw, true)
		j.tick(context.Background())
		if len(store.produced) != 0 || len(opted.asked) != 0 || len(store.rows) != 0 {
			t.Errorf("%s engaged: nobody asked, nothing claimed or sent", sw)
		}
	}
	// The weekly's switch is not the daily's.
	store, reader, opted := oneSiteDaily()
	j, flags := newDailyJob(store, reader, opted, dailyMorning)
	flags.Set(features.WeeklySummaryDisabled, true)
	j.tick(context.Background())
	if len(store.produced) != 1 {
		t.Errorf("the weekly summary's kill switch must not stop the daily: %d events", len(store.produced))
	}

	store, reader, opted = oneSiteDaily()
	j, flags = newDailyJob(store, reader, opted, dailyMorning)
	flags.SetReady(false)
	j.tick(context.Background())
	if len(store.produced) != 0 {
		t.Errorf("before the rules load nothing is sent")
	}
}

func TestStartDailySummaryNeedsItsFlags(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("StartDailySummary without flags must panic: a job that sends and cannot be stopped")
		}
	}()
	store, reader, opted := oneSiteDaily()
	j, _ := newDailyJob(store, reader, opted, dailyMorning)
	StartDailySummary(context.Background(), j, nil)
}

// ── the operator's routes ──

func TestDailySummaryPreviewAndTest(t *testing.T) {
	store, reader, opted := oneSiteDaily()
	j, flags := newDailyJob(store, reader, opted, dailyMorning)

	pv, err := j.Preview(context.Background(), orgA, time.Time{})
	if err != nil || pv.Day != "2026-11-25" || pv.Payload == nil || !pv.BetaOn || pv.Slot != "2026-11-26T08:00:00+01:00" {
		t.Fatalf("preview %+v, %v", pv, err)
	}
	if len(store.rows) != 0 || len(store.produced) != 0 {
		t.Errorf("a preview claims and sends nothing")
	}
	if _, err := j.Preview(context.Background(), "33333333-3333-4333-8333-333333333333", time.Time{}); !errors.Is(err, ErrDailySummaryNoSites) {
		t.Errorf("a workspace with no site: %v", err)
	}

	// A test goes to one member, whoever switched it on, with its own key; never to somebody outside the workspace.
	if _, err := j.SendTest(context.Background(), orgA, dailyGhost, time.Time{}); !errors.Is(err, ErrDailySummaryNotMember) {
		t.Errorf("a non-member: %v", err)
	}
	if _, err := j.SendTest(context.Background(), orgA, dailyUser3, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 1 || !strings.HasPrefix(store.produced[0].opts.DedupKey, "summary_daily:test:"+orgA+":2026-11-25:"+dailyUser3+":") ||
		len(store.produced[0].opts.Recipients) != 1 || store.produced[0].opts.Recipients[0].SubjectRef != dailyUser3 {
		t.Errorf("test send %+v", store.produced)
	}
	if len(store.rows) != 0 {
		t.Errorf("a test records nothing")
	}

	reader.numbers = map[string]WeeklySiteNumbers{}
	if _, err := j.SendTest(context.Background(), orgA, dailyUser1, time.Time{}); !errors.Is(err, ErrDailySummaryQuiet) {
		t.Errorf("a quiet day: %v", err)
	}
	flags.Set(features.DailySummaryDisabled, true)
	if _, err := j.SendTest(context.Background(), orgA, dailyUser1, time.Time{}); !errors.Is(err, ErrDailySummaryHeld) {
		t.Errorf("with the kill switch engaged: %v", err)
	}
}
