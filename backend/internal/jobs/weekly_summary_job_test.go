package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// ── fakes ──

type weeklyProduce struct {
	org     string
	typ     notifications.NotificationType
	payload notifications.SummaryWeeklyPayload
	raw     json.RawMessage
	link    string
	opts    messaging.ProduceOpts
}

type fakeWeeklyStore struct {
	mu         sync.Mutex
	sites      []*database.Site
	rows       map[string]database.WeeklySummaryRow
	finished   map[string]string // org|week → status
	sitesSent  map[string]int
	members    map[string][]string
	produced   []weeklyProduce
	produceErr error
}

func newFakeWeeklyStore(sites ...*database.Site) *fakeWeeklyStore {
	return &fakeWeeklyStore{sites: sites, rows: map[string]database.WeeklySummaryRow{}, finished: map[string]string{},
		sitesSent: map[string]int{}, members: map[string][]string{}}
}

func (f *fakeWeeklyStore) ListWeeklySummarySites(context.Context) ([]*database.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]*database.Site(nil), f.sites...)
	sort.SliceStable(out, func(a, b int) bool {
		if *out[a].OrganizationID != *out[b].OrganizationID {
			return *out[a].OrganizationID < *out[b].OrganizationID
		}
		return out[a].CreatedAt.Before(out[b].CreatedAt)
	})
	return out, nil
}

func (f *fakeWeeklyStore) ListWeeklySummaries(_ context.Context, from time.Time) ([]database.WeeklySummaryRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []database.WeeklySummaryRow
	for _, r := range f.rows {
		if !r.WeekStart.Before(time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)) {
			out = append(out, r)
		}
	}
	return out, nil
}

// ClaimWeeklySummary mirrors the SQL: insert, or take over a claimed row whose claim is older than staleBefore.
func (f *fakeWeeklyStore) ClaimWeeklySummary(_ context.Context, orgID string, week, now, staleBefore time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := weeklyKey(orgID, week)
	if r, ok := f.rows[k]; ok {
		if r.Status != database.WeeklySummaryClaimed || !r.ClaimedAt.Before(staleBefore) {
			return false, nil
		}
	}
	f.rows[k] = database.WeeklySummaryRow{OrganizationID: orgID, WeekStart: week, Status: database.WeeklySummaryClaimed, ClaimedAt: now}
	return true, nil
}

func (f *fakeWeeklyStore) FinishWeeklySummary(_ context.Context, orgID string, week time.Time, status string, sites int, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := weeklyKey(orgID, week)
	r, ok := f.rows[k]
	if !ok || r.Status != database.WeeklySummaryClaimed {
		return nil
	}
	r.Status = status
	f.rows[k] = r
	f.finished[k] = status
	f.sitesSent[k] = sites
	return nil
}

func (f *fakeWeeklyStore) CurrentOrgMembers(_ context.Context, orgID string, userIDs []string) ([]string, error) {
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

func (f *fakeWeeklyStore) CreateAndFanoutEvent(_ context.Context, org string, typ notifications.NotificationType, payload json.RawMessage, link, _ *string, opts messaging.ProduceOpts) (string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.produceErr != nil {
		return "", 0, f.produceErr
	}
	var p notifications.SummaryWeeklyPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", 0, err
	}
	f.produced = append(f.produced, weeklyProduce{org: org, typ: typ, payload: p, raw: payload, link: *link, opts: opts})
	return "evt", 1, nil
}

type fakeWeeklyReader struct {
	numbers map[string]WeeklySiteNumbers
	err     error
	weeks   []time.Time
}

func (r *fakeWeeklyReader) WeeklySiteNumbers(_ context.Context, site *database.Site, week time.Time) (WeeklySiteNumbers, error) {
	r.weeks = append(r.weeks, week)
	if r.err != nil {
		return WeeklySiteNumbers{}, r.err
	}
	return r.numbers[site.ID], nil
}

const (
	orgA = "11111111-1111-4111-8111-111111111111"
	orgB = "22222222-2222-4222-8222-222222222222"
)

func weeklySite(id, org, domain, tz string, created time.Time) *database.Site {
	o := org
	return &database.Site{ID: id, OrganizationID: &o, Domain: domain, Timezone: tz, CreatedAt: created}
}

var weeklyFloor = time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)

func newWeeklyJob(store *fakeWeeklyStore, reader *fakeWeeklyReader, now time.Time) (*WeeklySummaryJob, *featurestest.Fake) {
	j := NewWeeklySummaryJob(store, reader, nil, WeeklySummaryConfig{NotBefore: weeklyFloor, FrontendURL: "https://pulse.example/"}, func() time.Time { return now })
	flags := featurestest.New()
	j.SetFlags(flags)
	return j, flags
}

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// ── the schedule ──

func TestWeeklySlot(t *testing.T) {
	brussels := mustLoc(t, "Europe/Brussels")
	la := mustLoc(t, "America/Los_Angeles")
	tokyo := mustLoc(t, "Asia/Tokyo")
	for _, tc := range []struct {
		now        time.Time
		loc        *time.Location
		slot, week string
	}{
		// Monday 9 November 2026, 08:00 in Brussels is 07:00 UTC (CET).
		{time.Date(2026, 11, 9, 7, 0, 0, 0, time.UTC), brussels, "2026-11-09T08:00:00+01:00", "2026-11-02"},
		{time.Date(2026, 11, 9, 6, 59, 59, 0, time.UTC), brussels, "2026-11-02T08:00:00+01:00", "2026-10-26"},
		{time.Date(2026, 11, 12, 15, 0, 0, 0, time.UTC), brussels, "2026-11-09T08:00:00+01:00", "2026-11-02"},
		{time.Date(2026, 11, 15, 22, 59, 0, 0, time.UTC), brussels, "2026-11-09T08:00:00+01:00", "2026-11-02"}, // Sunday 23:59 local
		// Los Angeles: Monday 08:00 PST is 16:00 UTC.
		{time.Date(2026, 11, 9, 15, 59, 0, 0, time.UTC), la, "2026-11-02T08:00:00-08:00", "2026-10-26"},
		{time.Date(2026, 11, 9, 16, 0, 0, 0, time.UTC), la, "2026-11-09T08:00:00-08:00", "2026-11-02"},
		// Tokyo's Monday 08:00 is Sunday 23:00 UTC.
		{time.Date(2026, 11, 8, 23, 0, 0, 0, time.UTC), tokyo, "2026-11-09T08:00:00+09:00", "2026-11-02"},
		// The week after Brussels left summer time (25 October 2026): the slot stays at 08:00 local.
		{time.Date(2026, 10, 26, 7, 30, 0, 0, time.UTC), brussels, "2026-10-26T08:00:00+01:00", "2026-10-19"},
		{time.Date(2026, 10, 19, 6, 30, 0, 0, time.UTC), brussels, "2026-10-19T08:00:00+02:00", "2026-10-12"},
	} {
		slot, week := WeeklySlot(tc.now, tc.loc)
		if got := slot.Format(time.RFC3339); got != tc.slot {
			t.Errorf("now %s in %s: slot %s, want %s", tc.now.Format(time.RFC3339), tc.loc, got, tc.slot)
		}
		if got := week.Format("2006-01-02"); got != tc.week || week.Location() != time.UTC || week.Weekday() != time.Monday {
			t.Errorf("now %s in %s: week %s (%s), want %s", tc.now.Format(time.RFC3339), tc.loc, got, week.Location(), tc.week)
		}
	}
}

// TestWeeklyDueWaitsForEverySitesWeek: a site west of the oldest one finishes its week later, and the email waits for
// it, so no number in it covers a partial week.
func TestWeeklyDueWaitsForEverySitesWeek(t *testing.T) {
	brussels := mustLoc(t, "Europe/Brussels")
	now := time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC)
	slot, week := WeeklySlot(now, brussels)
	sites := []*database.Site{
		weeklySite("s1", orgA, "a.example", "Europe/Brussels", time.Unix(0, 0)),
		weeklySite("s2", orgA, "b.example", "America/Los_Angeles", time.Unix(1, 0)),
	}
	if got := weeklyDue(slot, week, sites).UTC(); !got.Equal(time.Date(2026, 11, 9, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("due %s, want Los Angeles' Monday 00:00 (08:00 UTC)", got)
	}
	if got := weeklyDue(slot, week, sites[:1]).UTC(); !got.Equal(time.Date(2026, 11, 9, 7, 0, 0, 0, time.UTC)) {
		t.Errorf("one Brussels site: due %s, want the slot (07:00 UTC)", got)
	}
}

// ── the pass ──

func twoSiteWorkspace() (*fakeWeeklyStore, *fakeWeeklyReader) {
	store := newFakeWeeklyStore(
		weeklySite("site-old", orgA, "old.example", "Europe/Brussels", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		weeklySite("site-new", orgA, "new.example", "Europe/Brussels", time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)),
	)
	reader := &fakeWeeklyReader{numbers: map[string]WeeklySiteNumbers{
		"site-old": {Visitors: 40, VisitorsPrevious: 50, Pageviews: 90, PageviewsPrevious: 80,
			TopPages: []string{"/", "/a", "/b", "/c"}, TopSources: []WeeklySource{{"Google", 20}, {"Direct", 10}, {"news.ycombinator.com", 5}, {"Bing", 1}}},
		"site-new": {Visitors: 300, VisitorsPrevious: 0, Pageviews: 700, PageviewsPrevious: 0,
			TopPages: []string{"/"}, TopSources: []WeeklySource{{"Shared Link", 2}}},
	}}
	return store, reader
}

func TestWeeklySummarySendsOnceAfterTheSlot(t *testing.T) {
	store, reader := twoSiteWorkspace()
	now := time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC) // 08:30 in Brussels
	j, _ := newWeeklyJob(store, reader, now)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 1 {
		t.Fatalf("produced %d events, want 1", len(store.produced))
	}
	p := store.produced[0]
	if p.org != orgA || p.typ != notifications.SummaryWeekly {
		t.Errorf("event %s %s", p.org, p.typ)
	}
	if p.opts.DedupKey != "summary_weekly:"+orgA+":2026-11-02" || len(p.opts.Recipients) != 0 {
		t.Errorf("one fan-out event keyed by workspace and week: %+v", p.opts)
	}
	if err := notifications.ValidatePayload(notifications.SummaryWeekly, p.raw); err != nil {
		t.Errorf("the payload must pass the chokepoint's schema: %v", err)
	}
	pl := p.payload
	if pl.WeekStart != "2026-11-02" || pl.WeekEnd != "2026-11-08" || pl.MoreSites != 0 || pl.DashboardURL != "https://pulse.example/sites" || p.link != pl.DashboardURL {
		t.Errorf("payload head: %+v link %q", pl, p.link)
	}
	if len(pl.Sites) != 2 || pl.Sites[0].Domain != "new.example" || pl.Sites[1].Domain != "old.example" {
		t.Fatalf("sites must be ordered by visitors: %+v", pl.Sites)
	}
	old := pl.Sites[1]
	if old.URL != "https://pulse.example/sites/site-old?end=2026-11-08&period=custom&start=2026-11-02" {
		t.Errorf("site url %q", old.URL)
	}
	if !reflect.DeepEqual(old.TopPages, []string{"/", "/a", "/b"}) {
		t.Errorf("top pages capped at three: %v", old.TopPages)
	}
	wantSources := []notifications.SummaryWeeklySource{
		{Label: "Google", Kind: "favicon", Domain: "google.com", Visitors: 20},
		{Label: "Direct", Kind: "direct", Domain: "", Visitors: 10},
		{Label: "Hacker News", Kind: "favicon", Domain: "news.ycombinator.com", Visitors: 5},
	}
	if !reflect.DeepEqual(old.TopSources, wantSources) {
		t.Errorf("sources %+v", old.TopSources)
	}
	if old.Visitors != 40 || old.VisitorsPrevious != 50 || old.Pageviews != 90 || old.PageviewsPrevious != 80 {
		t.Errorf("counts as measured: %+v", old)
	}
	for _, w := range reader.weeks {
		if w.Format("2006-01-02") != "2026-11-02" {
			t.Errorf("read week %s", w)
		}
	}
	if store.finished[weeklyKey(orgA, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC))] != database.WeeklySummarySent {
		t.Errorf("the week must be recorded sent: %v", store.finished)
	}
	// The next pass reads nothing and sends nothing.
	reads := len(reader.weeks)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 1 || len(reader.weeks) != reads {
		t.Errorf("a finished week is never read or sent again: %d events, %d reads", len(store.produced), len(reader.weeks))
	}
}

// TestWeeklySummaryPayloadKeysMatchIrisSchema pins the wire keys to iris pulse.summary_weekly.v1 (migration 045), whose
// objects are closed: a renamed or added key here is a 422 there.
func TestWeeklySummaryPayloadKeysMatchIrisSchema(t *testing.T) {
	store, reader := twoSiteWorkspace()
	j, _ := newWeeklyJob(store, reader, time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	var top map[string]any
	if err := json.Unmarshal(store.produced[0].raw, &top); err != nil {
		t.Fatal(err)
	}
	keys := func(m map[string]any) []string {
		var k []string
		for key := range m {
			k = append(k, key)
		}
		sort.Strings(k)
		return k
	}
	if got := keys(top); !reflect.DeepEqual(got, []string{"dashboard_url", "more_sites", "sites", "week_end", "week_start"}) {
		t.Errorf("top-level keys %v", got)
	}
	site := top["sites"].([]any)[1].(map[string]any)
	if got := keys(site); !reflect.DeepEqual(got, []string{"domain", "pageviews", "pageviews_previous", "site_id", "top_pages", "top_sources", "url", "visitors", "visitors_previous"}) {
		t.Errorf("site keys %v", got)
	}
	src := site["top_sources"].([]any)[0].(map[string]any)
	if got := keys(src); !reflect.DeepEqual(got, []string{"domain", "kind", "label", "visitors"}) {
		t.Errorf("source keys %v", got)
	}
}

func TestWeeklySummaryGates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		now   time.Time
		setup func(*WeeklySummaryJob, *featurestest.Fake, *fakeWeeklyStore)
	}{
		{"before the slot", time.Date(2026, 11, 9, 6, 59, 0, 0, time.UTC), nil},
		{"slot before the floor", time.Date(2026, 11, 2, 7, 30, 0, 0, time.UTC), nil},
		{"past the window, never claimed", time.Date(2026, 11, 10, 7, 30, 0, 0, time.UTC), nil},
		{"finished week", time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC), func(_ *WeeklySummaryJob, _ *featurestest.Fake, s *fakeWeeklyStore) {
			w := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
			s.rows[weeklyKey(orgA, w)] = database.WeeklySummaryRow{OrganizationID: orgA, WeekStart: w, Status: database.WeeklySummaryQuiet, ClaimedAt: time.Date(2026, 11, 9, 7, 0, 0, 0, time.UTC)}
		}},
		{"claimed by the other replica 10 minutes ago", time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC), func(_ *WeeklySummaryJob, _ *featurestest.Fake, s *fakeWeeklyStore) {
			w := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
			s.rows[weeklyKey(orgA, w)] = database.WeeklySummaryRow{OrganizationID: orgA, WeekStart: w, Status: database.WeeklySummaryClaimed, ClaimedAt: time.Date(2026, 11, 9, 7, 20, 0, 0, time.UTC)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, reader := twoSiteWorkspace()
			j, flags := newWeeklyJob(store, reader, tc.now)
			if tc.setup != nil {
				tc.setup(j, flags, store)
			}
			if err := j.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(store.produced) != 0 || len(reader.weeks) != 0 {
				t.Errorf("nothing may be read or sent: %d events, %d reads", len(store.produced), len(reader.weeks))
			}
			if tc.name == "past the window, never claimed" && len(store.finished) != 0 {
				t.Errorf("a week nobody claimed is not recorded missed: %v", store.finished)
			}
		})
	}
}

func TestWeeklySummaryWaitsForAWesternSite(t *testing.T) {
	store, reader := twoSiteWorkspace()
	store.sites[1].Timezone = "America/Los_Angeles" // the newer site: Brussels still sets the slot
	j, _ := newWeeklyJob(store, reader, time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 0 {
		t.Fatalf("Los Angeles' week has not ended at 07:30 UTC: %v, %d events", err, len(store.produced))
	}
	j.now = func() time.Time { return time.Date(2026, 11, 9, 8, 0, 0, 0, time.UTC) }
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("due at Los Angeles' Monday 00:00: %v, %d events", err, len(store.produced))
	}
}

func TestWeeklySummaryQuietWeekSendsNothing(t *testing.T) {
	store, reader := twoSiteWorkspace()
	reader.numbers = map[string]WeeklySiteNumbers{}
	j, _ := newWeeklyJob(store, reader, time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 || store.finished[weeklyKey(orgA, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC))] != database.WeeklySummaryQuiet {
		t.Errorf("a week with no visits sends nothing and is recorded quiet: %d events, %v", len(store.produced), store.finished)
	}
}

func TestWeeklySummaryStaleClaimIsRetriedAndMissedAfterTheWindow(t *testing.T) {
	week := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	stale := func(s *fakeWeeklyStore) {
		s.rows[weeklyKey(orgA, week)] = database.WeeklySummaryRow{OrganizationID: orgA, WeekStart: week, Status: database.WeeklySummaryClaimed, ClaimedAt: time.Date(2026, 11, 9, 7, 0, 0, 0, time.UTC)}
	}
	store, reader := twoSiteWorkspace()
	stale(store)
	j, _ := newWeeklyJob(store, reader, time.Date(2026, 11, 9, 7, 45, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("a claim 45 minutes old is taken over: %v, %d events", err, len(store.produced))
	}

	store, reader = twoSiteWorkspace()
	stale(store)
	j, _ = newWeeklyJob(store, reader, time.Date(2026, 11, 10, 7, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 || store.finished[weeklyKey(orgA, week)] != database.WeeklySummaryMissed {
		t.Errorf("a claimed week the window closed on is recorded missed and never sent late: %d events, %v", len(store.produced), store.finished)
	}
}

func TestWeeklySummaryIrisRefusals(t *testing.T) {
	week := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	store, reader := twoSiteWorkspace()
	store.produceErr = &messaging.APIError{Status: 422, Body: messaging.ErrorBody{Error: messaging.ErrorDetail{Code: "payload_invalid", Terminal: true}}}
	j, _ := newWeeklyJob(store, reader, time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.finished[weeklyKey(orgA, week)] != database.WeeklySummaryFailed {
		t.Errorf("a terminal refusal is recorded failed: %v", store.finished)
	}

	store, reader = twoSiteWorkspace()
	store.produceErr = errors.New("connection reset")
	j, _ = newWeeklyJob(store, reader, time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err == nil {
		t.Fatal("a failed produce must fail the pass")
	}
	if r := store.rows[weeklyKey(orgA, week)]; r.Status != database.WeeklySummaryClaimed || len(store.finished) != 0 {
		t.Errorf("the week stays claimed for the retry: %+v %v", r, store.finished)
	}

	store, reader = twoSiteWorkspace()
	reader.err = errors.New("clickhouse unavailable")
	j, _ = newWeeklyJob(store, reader, time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err == nil || len(store.produced) != 0 || len(store.finished) != 0 {
		t.Errorf("a failed read sends nothing and records nothing: %v %d %v", err, len(store.produced), store.finished)
	}
}

func TestWeeklySummaryListsTenSites(t *testing.T) {
	var sites []*database.Site
	numbers := map[string]WeeklySiteNumbers{}
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("site-%02d", i)
		sites = append(sites, weeklySite(id, orgA, id+".example", "UTC", time.Date(2026, 1, 1+i, 0, 0, 0, 0, time.UTC)))
		numbers[id] = WeeklySiteNumbers{Visitors: int64(100 + i), Pageviews: int64(200 + i)}
	}
	store := newFakeWeeklyStore(sites...)
	j, _ := newWeeklyJob(store, &fakeWeeklyReader{numbers: numbers}, time.Date(2026, 11, 9, 8, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	p := store.produced[0].payload
	if len(p.Sites) != WeeklySummaryMaxSites || p.MoreSites != 2 || p.Sites[0].Domain != "site-11.example" || p.DashboardURL != "https://pulse.example/sites" {
		t.Errorf("ten sites, most visitors first, two more counted: %d %d %s %s", len(p.Sites), p.MoreSites, p.Sites[0].Domain, p.DashboardURL)
	}
	if err := notifications.ValidatePayload(notifications.SummaryWeekly, store.produced[0].raw); err != nil {
		t.Error(err)
	}
}

func TestWeeklySummaryOneSiteLinksItsWeek(t *testing.T) {
	store := newFakeWeeklyStore(weeklySite("only", orgA, "only.example", "UTC", time.Unix(0, 0)))
	j, _ := newWeeklyJob(store, &fakeWeeklyReader{numbers: map[string]WeeklySiteNumbers{"only": {Visitors: 1, Pageviews: 1}}}, time.Date(2026, 11, 9, 8, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	p := store.produced[0].payload
	if p.DashboardURL != p.Sites[0].URL || !strings.Contains(p.DashboardURL, "/sites/only?") {
		t.Errorf("one site: the button opens its week: %q", p.DashboardURL)
	}
	if p.Sites[0].TopPages == nil || p.Sites[0].TopSources == nil {
		t.Errorf("empty lists must marshal as [], never null")
	}
}

func TestWeeklySummaryTickHonoursTheKillSwitches(t *testing.T) {
	for _, sw := range []string{features.WeeklySummaryDisabled, features.CustomerEmailDisabled} {
		store, reader := twoSiteWorkspace()
		j, flags := newWeeklyJob(store, reader, time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC))
		flags.Set(sw, true)
		j.tick(context.Background())
		if len(store.produced) != 0 || len(reader.weeks) != 0 {
			t.Errorf("%s engaged: nothing read or sent", sw)
		}
	}
	store, reader := twoSiteWorkspace()
	j, flags := newWeeklyJob(store, reader, time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC))
	flags.SetReady(false)
	j.tick(context.Background())
	if len(store.produced) != 0 {
		t.Errorf("before the rules load nothing is sent")
	}
	flags.SetReady(true)
	j.tick(context.Background())
	if len(store.produced) != 1 {
		t.Errorf("with the switches clear the tick sends: %d", len(store.produced))
	}
}

func TestWeeklySummarySendTest(t *testing.T) {
	const member, outsider = "33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444"
	store, reader := twoSiteWorkspace()
	store.members[orgA] = []string{member}
	j, flags := newWeeklyJob(store, reader, time.Date(2026, 11, 5, 15, 0, 0, 0, time.UTC)) // a test ignores the floor

	if _, err := j.SendTest(context.Background(), orgA, outsider, time.Time{}); !errors.Is(err, ErrWeeklySummaryNotMember) || len(store.produced) != 0 {
		t.Fatalf("a non-member never receives a workspace's numbers: %v", err)
	}
	pv, err := j.SendTest(context.Background(), orgA, member, time.Time{})
	if err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	p := store.produced[0]
	if pv.Week != "2026-10-26" || p.payload.WeekStart != "2026-10-26" {
		t.Errorf("the default week is the last whole week: %s", pv.Week)
	}
	if len(p.opts.Recipients) != 1 || p.opts.Recipients[0].SubjectRef != member || !strings.HasPrefix(p.opts.DedupKey, "summary_weekly:test:"+orgA+":2026-10-26:"+member+":") {
		t.Errorf("one named recipient and a test key that never stands in for the week: %+v", p.opts)
	}
	if len(store.rows) != 0 {
		t.Errorf("a test claims and records nothing: %v", store.rows)
	}

	reader.numbers = map[string]WeeklySiteNumbers{}
	if _, err := j.SendTest(context.Background(), orgA, member, time.Time{}); !errors.Is(err, ErrWeeklySummaryQuiet) {
		t.Errorf("a quiet week has nothing to send: %v", err)
	}
	flags.Set(features.WeeklySummaryDisabled, true)
	if _, err := j.SendTest(context.Background(), orgA, member, time.Time{}); !errors.Is(err, ErrWeeklySummaryHeld) {
		t.Errorf("the kill switch holds a test too: %v", err)
	}
	if _, err := j.SendTest(context.Background(), orgB, member, time.Time{}); err == nil {
		t.Errorf("a workspace with no site has nothing to send")
	}
}

func TestWeeklySourceFor(t *testing.T) {
	for _, tc := range []struct {
		referrer, label, kind, domain string
	}{
		{"Direct", "Direct", "direct", ""},
		{"Shared Link", "Shared Link", "shared_link", ""},
		{"Google", "Google", "favicon", "google.com"},
		// The dashboard names a platform the same way whichever spelling stored it.
		{"duckduckgo.com", "DuckDuckGo", "favicon", "duckduckgo.com"},
		{"www.DuckDuckGo.com", "DuckDuckGo", "favicon", "duckduckgo.com"},
		{"news.ycombinator.com", "Hacker News", "favicon", "news.ycombinator.com"},
		{"openai.com", "ChatGPT", "favicon", "chatgpt.com"},
		{"google", "Google", "favicon", "google.com"},
		{"Twitter", "X", "favicon", "x.com"},
		{"twitter.com", "X", "favicon", "x.com"},
		{"X", "X", "favicon", "x.com"},
		{"Meta AI", "Meta AI", "favicon", "meta.ai"},
		{"You.com", "You.com", "favicon", "you.com"},
		// Any other host reads as itself, lowercased, with its own favicon.
		{"Blog.Example.COM", "blog.example.com", "favicon", "blog.example.com"},
		{"www.example.com", "example.com", "favicon", "www.example.com"},
		// Anything else keeps its words and the neutral glyph.
		{"Newsletter", "Newsletter", "other", ""},
		{"spring sale", "spring sale", "other", ""},
		{"evil.example/path", "evil.example/path", "other", ""},
		{"a b.example", "a b.example", "other", ""},
	} {
		got := WeeklySourceFor(WeeklySource{Referrer: tc.referrer, Visitors: 7})
		if got.Label != tc.label || got.Kind != tc.kind || got.Domain != tc.domain || got.Visitors != 7 {
			t.Errorf("%q: %+v, want label %q kind %s domain %q", tc.referrer, got, tc.label, tc.kind, tc.domain)
		}
	}
}

// TestWeeklySourcesFor: the email's sources are the dashboard card's, which merges rows that read the same before
// ranking them. Without the merge a platform stored under two spellings shows twice, or drops out of the top three.
func TestWeeklySourcesFor(t *testing.T) {
	got := WeeklySourcesFor([]WeeklySource{
		{"Google", 30},
		{"Direct", 12},
		{"a.example", 11},
		{"DuckDuckGo", 9},
		{"duckduckgo.com", 8},
		{"Unknown", 50},
		{"", 40},
		{"Twitter", 2},
		{"x.com", 1},
	})
	want := []notifications.SummaryWeeklySource{
		{Label: "Google", Kind: "favicon", Domain: "google.com", Visitors: 30},
		{Label: "DuckDuckGo", Kind: "favicon", Domain: "duckduckgo.com", Visitors: 17},
		{Label: "Direct", Kind: "direct", Visitors: 12},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merged by name, then the top three:\n got %+v\nwant %+v", got, want)
	}

	// Equal totals keep the order the rows were read in (most visitors first).
	got = WeeklySourcesFor([]WeeklySource{{"b.example", 5}, {"www.b.example", 1}, {"a.example", 6}, {"c.example", 6}})
	if len(got) != 3 || got[0].Label != "b.example" || got[0].Visitors != 6 || got[0].Domain != "b.example" || got[1].Label != "a.example" || got[2].Label != "c.example" {
		t.Errorf("stable on ties, the first row's favicon kept: %+v", got)
	}

	if got := WeeklySourcesFor(nil); got == nil || len(got) != 0 {
		t.Errorf("no rows is an empty list, never nil (Iris wants an array): %#v", got)
	}
}
