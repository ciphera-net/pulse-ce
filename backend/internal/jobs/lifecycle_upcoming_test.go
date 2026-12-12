//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/gsc"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// ── fakes and fixtures ──

const (
	upOrg1 = "10000000-0000-4000-8000-000000000001"
	upOrg2 = "20000000-0000-4000-8000-000000000002"
	upOrg3 = "30000000-0000-4000-8000-000000000003"
	upOrg4 = "40000000-0000-4000-8000-000000000004"
	upOrg5 = "50000000-0000-4000-8000-000000000005"
)

// upNow is a Monday evening, so the fixtures read in calendar days.
var upNow = mustTime("2026-11-09T22:00:00Z")

var errUpcomingRead = errors.New("the database refused")

// upcomingFakeStore is lifecycleUpcomingStore over tables the test edits. failing names the method that errors.
type upcomingFakeStore struct {
	workspaces []database.LifecycleFeedWorkspace
	facts      map[string]*database.SegmentFacts
	state      []database.LifecycleFeedState
	downs      []database.OpenDownEpisode
	schedules  []*database.ReportSchedule
	names      map[string]database.OrganizationDirectoryRow
	sites      []*database.Site

	failing string

	retriesAsked  int
	scheduleTo    time.Time
	scheduleLimit int
	nameCalls     [][]string
}

func (s *upcomingFakeStore) fail(method string) error {
	if s.failing == method {
		return errUpcomingRead
	}
	return nil
}

func (s *upcomingFakeStore) ListLifecycleFeedWorkspaces(context.Context) ([]database.LifecycleFeedWorkspace, error) {
	return s.workspaces, s.fail("ListLifecycleFeedWorkspaces")
}

func (s *upcomingFakeStore) ListLifecycleTimerFacts(_ context.Context, gscMaxRetries int) (map[string]*database.SegmentFacts, error) {
	s.retriesAsked = gscMaxRetries
	return s.facts, s.fail("ListLifecycleTimerFacts")
}

// ListWeeklySummarySites mirrors the SQL's order: by workspace, then oldest site first (ORDER BY organization_id,
// created_at, id), which is what makes a workspace's first site its oldest.
func (s *upcomingFakeStore) ListWeeklySummarySites(context.Context) ([]*database.Site, error) {
	if err := s.fail("ListWeeklySummarySites"); err != nil {
		return nil, err
	}
	out := append([]*database.Site(nil), s.sites...)
	sort.SliceStable(out, func(a, b int) bool {
		switch {
		case *out[a].OrganizationID != *out[b].OrganizationID:
			return *out[a].OrganizationID < *out[b].OrganizationID
		case !out[a].CreatedAt.Equal(out[b].CreatedAt):
			return out[a].CreatedAt.Before(out[b].CreatedAt)
		}
		return out[a].ID < out[b].ID
	})
	return out, nil
}

func (s *upcomingFakeStore) ListLifecycleFeedState(context.Context) ([]database.LifecycleFeedState, error) {
	return s.state, s.fail("ListLifecycleFeedState")
}

func (s *upcomingFakeStore) ListOpenDownEpisodes(context.Context) ([]database.OpenDownEpisode, error) {
	return s.downs, s.fail("ListOpenDownEpisodes")
}

// ListDueReportSchedules mirrors the SQL: live schedules at or before now, oldest first, at most limit.
func (s *upcomingFakeStore) ListDueReportSchedules(_ context.Context, now time.Time, limit int) ([]*database.ReportSchedule, error) {
	s.scheduleTo, s.scheduleLimit = now, limit
	if err := s.fail("ListDueReportSchedules"); err != nil {
		return nil, err
	}
	var out []*database.ReportSchedule
	for _, r := range s.schedules {
		if !r.NextRunAt.After(now) {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].NextRunAt.Before(out[j].NextRunAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *upcomingFakeStore) GetOrganizationsByIDs(_ context.Context, ids []string) (map[string]database.OrganizationDirectoryRow, error) {
	s.nameCalls = append(s.nameCalls, append([]string(nil), ids...))
	if err := s.fail("GetOrganizationsByIDs"); err != nil {
		return nil, err
	}
	out := map[string]database.OrganizationDirectoryRow{}
	for _, id := range ids {
		if row, ok := s.names[id]; ok {
			out[id] = row
		}
	}
	return out, nil
}

type upcomingFakeMonthly struct {
	rows   []MonthlyUpcoming
	err    error
	gotNow time.Time
}

func (m *upcomingFakeMonthly) UpcomingSlots(_ context.Context, now time.Time) ([]MonthlyUpcoming, error) {
	m.gotNow = now
	return m.rows, m.err
}

type upcomingFakeWeekly struct {
	rows   []WeeklyUpcoming
	err    error
	gotNow time.Time
}

func (w *upcomingFakeWeekly) UpcomingSlots(_ context.Context, now time.Time) ([]WeeklyUpcoming, error) {
	w.gotNow = now
	return w.rows, w.err
}

// fullUpcomingRules is every lifecycle type configured, with floors long before the fixtures and production's timing
// (since 12-11-2026: no site day 1 and day 4, install 24 hours and day 4).
func fullUpcomingRules() LifecycleMessageRules {
	floor := mustTime("2026-09-20T00:00:00Z")
	return LifecycleMessageRules{
		Nudge:     &LifecycleNudgeConfig{AfterDays: 1, WindowDays: 2, Step2AfterDays: 4, NotBefore: floor},
		FirstData: &LifecycleFirstDataConfig{WindowDays: 2, NotBefore: floor},
		InstallStalled: &LifecycleInstallStalledConfig{AfterHours: 24, NotBefore: floor, NoteAfterDays: 4, FinalAfterDays: 14,
			LiveAfterDays: 30, LastAfterDays: 60},
		Dormant:               &LifecycleDormantConfig{AfterDays: 60, NotBefore: floor},
		InstallStillSilent:    &LifecycleStillSilentConfig{AfterDays: 30, NotBefore: floor},
		IntegrationsNotBefore: IntegrationEmailsNotBefore,
		WelcomeNotBefore:      WelcomeNoteNotBefore,
		DunningDays:           14,
	}
}

func newUpcoming(store *upcomingFakeStore, weekly *upcomingFakeWeekly, flags features.Flags, rules LifecycleMessageRules) *LifecycleUpcoming {
	if weekly == nil {
		weekly = &upcomingFakeWeekly{}
	}
	return NewLifecycleUpcoming(store, weekly, &upcomingFakeMonthly{}, flags, rules, func() time.Time { return upNow })
}

// clearFlags is a Flags with nothing engaged and the still-down reminder's routing released, so a row shows no blocker.
func clearFlags() *featurestest.Fake {
	f := featurestest.New()
	f.Set(features.DittofeedRouteWave4, true)
	return f
}

// upRow is the part of a row a table compares.
type upRow struct {
	Email, Journey, Due, Precision, Basis string
}

func summarize(rows []UpcomingEmail) []upRow {
	out := make([]upRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, upRow{r.EmailType, r.Journey, r.DueAt.Format(time.RFC3339), r.Precision, r.Basis})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Due != out[j].Due {
			return out[i].Due < out[j].Due
		}
		return out[i].Email+out[i].Basis < out[j].Email+out[j].Basis
	})
	return out
}

func upWorkspace(org, joined string, sites int) database.LifecycleFeedWorkspace {
	w := database.LifecycleFeedWorkspace{OrganizationID: org, Sites: sites}
	if joined != "" {
		w.OwnerJoinedAt = tptr(joined)
	}
	return w
}

// ── the mirror, journey by journey ──

// TestUpcomingFiveNovemberForecastPair: the facts of the two workspaces of the 05-11-2026 end-to-end test give the
// instants Temporal held for their timers (read on 05-11-2026 with `temporal workflow show`: the install email 07-11
// 11:29:50.344, the first nudge 08-11 11:29:37.352), to the whole second. The feed's copy of a time has whole seconds
// (time.RFC3339), so the owner who joined at 11:19:37.670 is dated 11:19:37, and the wake followed it by exactly the
// wait and the margin. The journeys waited 3 days and 48 hours that day (1 day and 24 hours since 12-11-2026), so the
// measurement is checked with that day's waits, and the rows the same facts give now follow the table.
func TestUpcomingFiveNovemberForecastPair(t *testing.T) {
	noSite := database.LifecycleFeedWorkspace{OrganizationID: upOrg1, OwnerJoinedAt: tptr("2026-11-05T11:19:37.670Z")}
	install := database.LifecycleFeedWorkspace{
		OrganizationID: upOrg2, Sites: 1, SitesWithoutData: 1,
		OwnerJoinedAt: tptr("2026-11-05T11:19:48.000Z"),
		Pending:       &database.StalledInstall{SiteID: "s1", OrganizationID: upOrg2, CreatedAt: mustTime("2026-11-05T11:19:50.427Z")},
	}
	now := mustTime("2026-11-05T12:00:00Z")

	// The measurement: the view's own copy of each trait, that day's wait and the margin, against Temporal's timer.
	for _, c := range []struct {
		name     string
		ws       database.LifecycleFeedWorkspace
		trait    string
		waitThen time.Duration
		temporal string
	}{
		{"first nudge", noSite, "owner_joined_at", 3 * upcomingDay, "2026-11-08T11:29:37.352Z"},
		{"install email", install, "pending_site_created_at", 2 * upcomingDay, "2026-11-07T11:29:50.344Z"},
	} {
		at, ok := upcomingTraitsOf(c.ws, nil, now).instant(c.trait)
		if !ok {
			t.Fatalf("%s: the view holds no %s", c.name, c.trait)
		}
		wake := at.Add(c.waitThen + upcomingMargin)
		if diff := mustTime(c.temporal).Sub(wake); diff < 0 || diff >= time.Second {
			t.Errorf("%s: %s against Temporal's %s: off by %s", c.name, wake.Format(time.RFC3339Nano), c.temporal, diff)
		}
	}

	// The same facts on today's waits: each journey's two steps, a day and four days on.
	store := &upcomingFakeStore{workspaces: []database.LifecycleFeedWorkspace{noSite, install}}
	u := NewLifecycleUpcoming(store, &upcomingFakeWeekly{}, &upcomingFakeMonthly{}, clearFlags(), fullUpcomingRules(), func() time.Time { return now })
	res, err := u.Upcoming(context.Background(), 14, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]upRow{}
	for _, r := range res.Rows {
		if r.Journey == "Lifecycle: no site" || r.Journey == "Lifecycle: install" {
			got[r.OrganizationID] = append(got[r.OrganizationID], upRow{r.EmailType, r.Journey, r.DueAt.Format(time.RFC3339), r.Precision, r.Basis})
		}
	}
	want := map[string][]upRow{
		upOrg1: {
			{"lifecycle_no_site", "Lifecycle: no site", "2026-11-06T11:29:37Z", "exact", "owner joined + 1 day"},
			{"lifecycle_no_site", "Lifecycle: no site", "2026-11-09T11:29:37Z", "exact", "owner joined + 4 days"},
		},
		upOrg2: {
			{"lifecycle_install_stalled", "Lifecycle: install", "2026-11-06T11:29:50Z", "exact", "site added + 24 hours"},
			{"lifecycle_install_note", "Lifecycle: install", "2026-11-09T11:29:50Z", "exact", "site added + 4 days"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("forecast\n got %+v\nwant %+v", got, want)
	}
}

// TestUpcomingTimedJourneys: every timed node of the journeys, from fixed facts: the instant is the trait plus the
// script's offset plus the margin, a missing trait is a missing row, and a workspace the journey's segment excludes has
// none. journeyRows returns every instant, past ones included: the window is the caller's.
func TestUpcomingTimedJourneys(t *testing.T) {
	rules := fullUpcomingRules()
	for _, c := range []struct {
		name  string
		ws    database.LifecycleFeedWorkspace
		facts *database.SegmentFacts
		want  []upRow
	}{
		{
			name: "no site: both nudges and the welcome note count from the owner's joining",
			ws:   upWorkspace(upOrg1, "2026-11-08T10:00:00Z", 0),
			want: []upRow{
				{"lifecycle_welcome_note", "Lifecycle: welcome note", "2026-11-08T12:10:00Z", "exact", "owner joined + 2 hours"},
				{"lifecycle_no_site", "Lifecycle: no site", "2026-11-09T10:10:00Z", "exact", "owner joined + 1 day"},
				{"lifecycle_no_site", "Lifecycle: no site", "2026-11-12T10:10:00Z", "exact", "owner joined + 4 days"},
			},
		},
		{
			name: "a workspace with a live site gets no nudge, only the welcome note",
			ws:   upWorkspace(upOrg1, "2026-11-08T10:00:00Z", 1),
			want: []upRow{{"lifecycle_welcome_note", "Lifecycle: welcome note", "2026-11-08T12:10:00Z", "exact", "owner joined + 2 hours"}},
		},
		{
			name: "a workspace with no owner row has no nudge and no welcome note: the trait is missing",
			ws:   upWorkspace(upOrg1, "", 0),
			want: []upRow{},
		},
		{
			name: "install: the newest site without data, dated from the feed's whole-second copy of its creation",
			ws: database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 1, SitesWithoutData: 1,
				Pending: &database.StalledInstall{SiteID: "s", OrganizationID: upOrg1, CreatedAt: mustTime("2026-11-09T20:00:00.927Z")}},
			want: []upRow{
				{"lifecycle_install_stalled", "Lifecycle: install", "2026-11-10T20:10:00Z", "exact", "site added + 24 hours"},
				{"lifecycle_install_note", "Lifecycle: install", "2026-11-13T20:10:00Z", "exact", "site added + 4 days"},
				// The day-14 reminder's journey sends on entry (pending_site_days reaches 14), from the same whole-second copy.
				{"lifecycle_install_final", "Lifecycle: install, day 14", "2026-11-23T20:00:00Z", "within_17m", "site added + 14 days"},
				// Day 30 and day 60 (copy round 22) send on entry too, at 30 and 60 whole days.
				{"lifecycle_install_live", "Lifecycle: install, day 30", "2026-12-09T20:00:00Z", "within_17m", "site added + 30 days"},
				{"lifecycle_install_last", "Lifecycle: install, day 60", "2027-01-08T20:00:00Z", "within_17m", "site added + 60 days"},
			},
		},
		{
			name: "install: every site has data, no pending site, no rows",
			ws:   database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 2},
			want: []upRow{},
		},
		{
			name:  "payment reminder: seven days after the failed payment while past due",
			ws:    database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 1},
			facts: &database.SegmentFacts{SubscriptionStatus: "past_due", PaymentFailedAt: tptr("2026-11-05T08:00:00Z")},
			want:  []upRow{{"billing_payment_reminder", "Lifecycle: payment reminder", "2026-11-12T08:10:00Z", "exact", "payment failed + 7 days"}},
		},
		{
			name:  "payment reminder: none once the subscription is not past due, whatever date is left on it",
			ws:    database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 1},
			facts: &database.SegmentFacts{SubscriptionStatus: "active", PaymentFailedAt: tptr("2026-11-05T08:00:00Z")},
			want:  []upRow{},
		},
		{
			name:  "payment reminder: past due with no failure date is a missing trait",
			ws:    database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 1},
			facts: &database.SegmentFacts{SubscriptionStatus: "past_due"},
			want:  []upRow{},
		},
		{
			name:  "card expiring: step 1 thirty days and step 2 seven days before the card's last day",
			ws:    database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 1},
			facts: &database.SegmentFacts{CardExpiresBeforeRenewal: tptr("2026-12-31T00:00:00Z")},
			want: []upRow{
				{"billing_card_expiring", "Lifecycle: card expiring", "2026-12-01T00:10:00Z", "exact", "card's last day - 30 days"},
				{"billing_card_expiring", "Lifecycle: card expiring", "2026-12-24T00:10:00Z", "exact", "card's last day - 7 days"},
			},
		},
		{
			name:  "card expiring: a card first seen inside step 2's window still has step 1's instant, in the past",
			ws:    database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 1},
			facts: &database.SegmentFacts{CardExpiresBeforeRenewal: tptr("2026-11-30T00:00:00Z")},
			want: []upRow{
				{"billing_card_expiring", "Lifecycle: card expiring", "2026-10-31T00:10:00Z", "exact", "card's last day - 30 days"},
				{"billing_card_expiring", "Lifecycle: card expiring", "2026-11-23T00:10:00Z", "exact", "card's last day - 7 days"},
			},
		},
		{
			name:  "tracking quiet: fourteen days after the oldest open quiet episode began",
			ws:    database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 1},
			facts: &database.SegmentFacts{InstallQuietOpen: true, InstallQuietSince: tptr("2026-10-20T00:00:00Z")},
			want:  []upRow{{"site_install_still_silent", "Lifecycle: tracking quiet", "2026-11-03T00:10:00Z", "exact", "tracking went quiet + 14 days"}},
		},
		{
			name:  "tracking quiet: no open episode, no row",
			ws:    database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 1},
			facts: &database.SegmentFacts{InstallQuietOpen: false, InstallQuietSince: tptr("2026-10-20T00:00:00Z")},
			want:  []upRow{},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			rows := journeyRows(upcomingInput{ws: c.ws, facts: c.facts, now: upNow}, rules)
			if got := summarize(rows); !reflect.DeepEqual(got, c.want) {
				t.Errorf("rows\n got %+v\nwant %+v", got, c.want)
			}
			for _, r := range rows {
				if r.Source != UpcomingSourceJourney || r.OrganizationID != c.ws.OrganizationID {
					t.Errorf("a journey row names its source and its workspace: %+v", r)
				}
			}
		})
	}
}

// TestUpcomingEntryJourneys: the journeys with no timer, forecast only where the clock alone says when a fact becomes
// true. Each is within_17m: the feed's pass and Dittofeed's compute follow the instant.
func TestUpcomingEntryJourneys(t *testing.T) {
	rules := fullUpcomingRules()
	ws := func() database.LifecycleFeedWorkspace {
		return database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 1}
	}
	dormant := func(last string) database.LifecycleFeedWorkspace {
		w := ws()
		w.LastDataAt = tptr(last)
		return w
	}
	for _, c := range []struct {
		name  string
		ws    database.LifecycleFeedWorkspace
		facts *database.SegmentFacts
		want  []upRow
	}{
		{
			name: "dormant: sixty days after the last data, from 45 days quiet",
			ws:   dormant("2026-09-25T22:00:00Z"),
			want: []upRow{{"lifecycle_dormant", "Lifecycle: dormant", "2026-11-24T22:00:00Z", "within_17m", "last data + 60 days"}},
		},
		{name: "dormant: already past 60 days, the segment was entered", ws: dormant("2026-09-09T22:00:00Z"), want: []upRow{}},
		{name: "dormant: never had data, no trait", ws: ws(), want: []upRow{}},
		{
			name:  "plan ending: the day count reaches 7 at 00:00 UTC, from 11 days out",
			ws:    ws(),
			facts: &database.SegmentFacts{PlanEndsAt: tptr("2026-11-20T00:00:00Z")},
			want:  []upRow{{"billing_plan_ending", "Lifecycle: plan ending", "2026-11-13T00:00:00Z", "within_17m", "plan ends - 7 days"}},
		},
		{name: "plan ending: 6 days out, already in the segment", ws: ws(), facts: &database.SegmentFacts{PlanEndsAt: tptr("2026-11-15T00:00:00Z")}, want: []upRow{}},
		{name: "plan ending: ended yesterday, past it", ws: ws(), facts: &database.SegmentFacts{PlanEndsAt: tptr("2026-11-08T00:00:00Z")}, want: []upRow{}},
		{
			name:  "yearly renewal: the count reaches 14 at 00:00 UTC, from 22 days out",
			ws:    ws(),
			facts: &database.SegmentFacts{BillingInterval: "year", RenewsOn: tptr("2026-12-01T00:00:00Z")},
			want:  []upRow{{"billing_renewal_upcoming", "Lifecycle: yearly renewal", "2026-11-17T00:00:00Z", "within_17m", "yearly renewal - 14 days"}},
		},
		{name: "yearly renewal: a monthly plan has no renewal count", ws: ws(), facts: &database.SegmentFacts{BillingInterval: "month", RenewsOn: tptr("2026-12-01T00:00:00Z")}, want: []upRow{}},
		{name: "yearly renewal: 14 days out, already in the segment", ws: ws(), facts: &database.SegmentFacts{BillingInterval: "year", RenewsOn: tptr("2026-11-23T00:00:00Z")}, want: []upRow{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := summarize(journeyRows(upcomingInput{ws: c.ws, facts: c.facts, now: upNow}, rules))
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("rows\n got %+v\nwant %+v", got, c.want)
			}
		})
	}
}

// TestUpcomingInstallFinalEntry: the day-14 reminder's journey sends on entry, when pending_site_days reaches 14, so the
// view forecasts it at the site's creation plus 14 days while the count is below 14, and not once the workspace is in
// the segment. Only that journey's rows are compared: the install journey's own waits are pinned above.
//
// MUST FAIL ON: a forecast from another instant or offset, a forecast for a site already past day 14 (entered), a
// forecast with no pending site.
func TestUpcomingInstallFinalEntry(t *testing.T) {
	rules := fullUpcomingRules()
	pending := func(created string) database.LifecycleFeedWorkspace {
		return database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 1, SitesWithoutData: 1,
			Pending: &database.StalledInstall{SiteID: "s", OrganizationID: upOrg1, CreatedAt: mustTime(created)}}
	}
	finalRows := func(ws database.LifecycleFeedWorkspace) []upRow {
		out := []upRow{}
		for _, r := range summarize(journeyRows(upcomingInput{ws: ws, now: upNow}, rules)) {
			if r.Email == string(notifications.LifecycleInstallFinal) {
				out = append(out, r)
			}
		}
		return out
	}
	for _, c := range []struct {
		name string
		ws   database.LifecycleFeedWorkspace
		want []upRow
	}{
		{"fourteen days after the site was added, from 10 days", pending("2026-10-30T22:00:00Z"),
			[]upRow{{"lifecycle_install_final", "Lifecycle: install, day 14", "2026-11-13T22:00:00Z", "within_17m", "site added + 14 days"}}},
		{"already past 14 days, the segment was entered", pending("2026-10-20T22:00:00Z"), []upRow{}},
		{"no site without data", database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 1}, []upRow{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := finalRows(c.ws); !reflect.DeepEqual(got, c.want) {
				t.Errorf("rows\n got %+v\nwant %+v", got, c.want)
			}
		})
	}
	// * Day 30 and day 60 (copy round 22): each forecast until its own count is reached, then gone (the segment was
	// * entered); a site past day 30 still shows day 60.
	laterRows := func(ws database.LifecycleFeedWorkspace) []upRow {
		out := []upRow{}
		for _, r := range summarize(journeyRows(upcomingInput{ws: ws, now: upNow}, rules)) {
			if r.Email == string(notifications.LifecycleInstallLive) || r.Email == string(notifications.LifecycleInstallLast) {
				out = append(out, r)
			}
		}
		return out
	}
	for _, c := range []struct {
		name string
		ws   database.LifecycleFeedWorkspace
		want []upRow
	}{
		{"both ahead at 10 days", pending("2026-10-30T22:00:00Z"), []upRow{
			{"lifecycle_install_live", "Lifecycle: install, day 30", "2026-11-29T22:00:00Z", "within_17m", "site added + 30 days"},
			{"lifecycle_install_last", "Lifecycle: install, day 60", "2026-12-29T22:00:00Z", "within_17m", "site added + 60 days"}}},
		{"past day 30, day 60 ahead", pending("2026-10-01T22:00:00Z"), []upRow{
			{"lifecycle_install_last", "Lifecycle: install, day 60", "2026-11-30T22:00:00Z", "within_17m", "site added + 60 days"}}},
		{"past day 60, nothing ahead", pending("2026-09-01T22:00:00Z"), []upRow{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := laterRows(c.ws); !reflect.DeepEqual(got, c.want) {
				t.Errorf("rows\n got %+v\nwant %+v", got, c.want)
			}
		})
	}
}

// TestUpcomingFixedWaits: the two waits of a fixed length are approximate and are counted from the moment the view
// knows: the earliest known stop, each open outage's start.
func TestUpcomingFixedWaits(t *testing.T) {
	rules := fullUpcomingRules()
	ws := database.LifecycleFeedWorkspace{OrganizationID: upOrg1, Sites: 1}
	for _, c := range []struct {
		name  string
		facts *database.SegmentFacts
		downs []time.Time
		want  []upRow
	}{
		{
			name: "integration stopped: three days after the earliest of the stops the feed dates",
			facts: &database.SegmentFacts{
				GSCStopped: 1, GSCStoppedSince: tptr("2026-11-09T18:00:00Z"),
				BingStopped: 1, BingStoppedSince: tptr("2026-11-09T12:00:00Z"),
			},
			want: []upRow{{"site_integration_stopped", "Lifecycle: integration stopped", "2026-11-12T12:10:00Z", "approximate", "integration stopped + 3 days"}},
		},
		{name: "integration stopped: bunny.net records no stop time, so no row", facts: &database.SegmentFacts{BunnyStopped: 1}, want: []upRow{}},
		{
			name:  "integration stopped: a date with no stopped connection is no stop",
			facts: &database.SegmentFacts{GSCStopped: 0, GSCStoppedSince: tptr("2026-11-09T18:00:00Z")},
			want:  []upRow{},
		},
		{
			name:  "monitor still down: a day and the margin after each open outage began",
			downs: []time.Time{mustTime("2026-11-09T10:00:00Z"), mustTime("2026-11-09T15:00:00Z")},
			want: []upRow{
				{"uptime_monitor_still_down", "Lifecycle: monitor still down", "2026-11-10T10:10:00Z", "approximate", "monitor down + 24 hours"},
				{"uptime_monitor_still_down", "Lifecycle: monitor still down", "2026-11-10T15:10:00Z", "approximate", "monitor down + 24 hours"},
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := summarize(journeyRows(upcomingInput{ws: ws, facts: c.facts, downs: c.downs, now: upNow}, rules))
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("rows\n got %+v\nwant %+v", got, c.want)
			}
		})
	}
}

// TestUpcomingTraitKeysAreTheFeedsKeys: the view reads traits by name, so a trait the feed renames or drops would
// silently empty the schedule. Every key it holds, and every trait a mirrored node waits on, is a key the feed sends.
func TestUpcomingTraitKeysAreTheFeedsKeys(t *testing.T) {
	feed := lifecycleFeedTraits(database.LifecycleFeedWorkspace{OrganizationID: upOrg1}, upNow)
	for k, v := range segmentFactTraits(nil, nil, false, upNow) {
		feed[k] = v
	}
	held := map[string]bool{}
	for _, k := range upcomingTraitKeys {
		held[k] = true
		if _, ok := feed[k]; !ok {
			t.Errorf("upcomingTraitKeys names %q, which the lifecycle feed does not send", k)
		}
	}
	for _, n := range timedNodes {
		if !held[n.trait] {
			t.Errorf("%s / %s waits on %q, which the view does not hold", n.journey, n.node, n.trait)
		}
	}
	// The keys the segments, entries and fixed waits read by name in this file's code.
	for _, k := range []string{"sites", "subscription_status", "card_expiring", "install_quiet_open", "days_until_plan_end", "pending_site_days",
		"days_until_renewal", "days_since_data", "last_data_at", "gsc_stopped", "gsc_stopped_since", "bing_stopped", "bing_stopped_since"} {
		if !held[k] {
			t.Errorf("the schedule reads %q, which the view does not hold", k)
		}
	}
	// Only those: any other trait would be a zero standing for "not loaded".
	got := upcomingTraitsOf(database.LifecycleFeedWorkspace{OrganizationID: upOrg1}, nil, upNow)
	if len(got) != len(upcomingTraitKeys) {
		t.Errorf("the view holds %d traits, want the %d it names", len(got), len(upcomingTraitKeys))
	}
	if _, ok := got["goals"]; ok {
		t.Error("a trait of a group the view does not load must be absent, not zero")
	}
}

// TestUpcomingMirrorHasEveryTimedNodeOnce pins the table's size and the margin against the script (09-11-2026): nine
// trait waits and two fixed waits, ten minutes past each; the offer journey's two waits (copy round 28, 03-12-2026)
// make eleven once df_lifecycle_journeys.py carries them.
func TestUpcomingMirrorHasEveryTimedNodeOnce(t *testing.T) {
	if len(timedNodes) != 11 {
		t.Errorf("the script has eleven delay_until nodes (nine, and the offer journey's two), the table %d", len(timedNodes))
	}
	if upcomingMargin != 600*time.Second {
		t.Errorf("MARGIN is 600 seconds in the script, the table's margin is %s", upcomingMargin)
	}
	seen := map[string]bool{}
	for _, n := range timedNodes {
		key := n.journey + "/" + n.node
		if seen[key] {
			t.Errorf("%s is in the table twice", key)
		}
		seen[key] = true
		if _, ok := lifecycleSwitchFor(n.email); !ok {
			t.Errorf("%s asks for %s, which the message path does not deliver", key, n.email)
		}
	}
	for _, w := range []fixedWait{integrationStoppedReminder, monitorStillDownReminder} {
		if _, ok := lifecycleSwitchFor(w.email); !ok {
			t.Errorf("%s asks for %s, which the message path does not deliver", w.journey, w.email)
		}
	}
	for _, e := range entryJourneys {
		if _, ok := lifecycleSwitchFor(e.email); !ok {
			t.Errorf("%s asks for %s, which the message path does not deliver", e.journey, e.email)
		}
	}
}

// ── the answer: window, order, names, shape ──

// upcomingWindowStore is five workspaces whose rows fall around the window's edges at upNow.
func upcomingWindowStore() *upcomingFakeStore {
	return &upcomingFakeStore{
		workspaces: []database.LifecycleFeedWorkspace{
			upWorkspace(upOrg1, "2026-11-09T10:00:00Z", 0), // nudge 1 in twelve hours, nudge 2 in three and a half days
			upWorkspace(upOrg2, "2026-11-09T20:50:00Z", 1), // welcome note in an hour
			upWorkspace(upOrg3, "2026-11-09T19:40:00Z", 1), // welcome note ten minutes ago: inside the grace
			upWorkspace(upOrg4, "2026-11-09T19:30:00Z", 1), // welcome note twenty minutes ago: outside it
			upWorkspace(upOrg5, "2026-11-08T22:00:00Z", 0), // nudge 1 in ten minutes, nudge 2 in three days
		},
		// The payment reminder of upOrg5 comes seven days and ten minutes after the failed payment: just past a week.
		facts: map[string]*database.SegmentFacts{upOrg5: {SubscriptionStatus: "past_due", PaymentFailedAt: tptr("2026-11-09T22:00:00Z")}},
		names: map[string]database.OrganizationDirectoryRow{upOrg1: {Name: "Northwind Studio"}, upOrg2: {Name: "Second"}},
	}
}

func TestUpcomingWindowAndOrder(t *testing.T) {
	store := upcomingWindowStore()
	u := newUpcoming(store, nil, clearFlags(), fullUpcomingRules())

	res, err := u.Upcoming(context.Background(), 7, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []upRow{
		{"lifecycle_welcome_note", "Lifecycle: welcome note", "2026-11-09T21:50:00Z", "exact", "owner joined + 2 hours"},
		{"lifecycle_no_site", "Lifecycle: no site", "2026-11-09T22:10:00Z", "exact", "owner joined + 1 day"},
		{"lifecycle_welcome_note", "Lifecycle: welcome note", "2026-11-09T23:00:00Z", "exact", "owner joined + 2 hours"},
		{"lifecycle_no_site", "Lifecycle: no site", "2026-11-10T10:10:00Z", "exact", "owner joined + 1 day"},
		{"lifecycle_no_site", "Lifecycle: no site", "2026-11-12T22:10:00Z", "exact", "owner joined + 4 days"},
		{"lifecycle_no_site", "Lifecycle: no site", "2026-11-13T10:10:00Z", "exact", "owner joined + 4 days"},
	}
	var got []upRow
	for _, r := range res.Rows {
		got = append(got, upRow{r.EmailType, r.Journey, r.DueAt.Format(time.RFC3339), r.Precision, r.Basis})
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("seven days, soonest first, from 15 minutes ago\n got %+v\nwant %+v", got, want)
	}
	if res.WindowDays != 7 || !res.GeneratedAt.Equal(upNow) {
		t.Errorf("window %d, generated %s", res.WindowDays, res.GeneratedAt)
	}
	if !store.scheduleTo.Equal(upNow.Add(7*24*time.Hour)) || store.scheduleLimit != upcomingScheduleLimit {
		t.Errorf("the schedules are read up to the window's end (%s), bounded: asked %s, %d", upNow.Add(7*24*time.Hour), store.scheduleTo, store.scheduleLimit)
	}
	if store.retriesAsked != gsc.MaxRetries {
		t.Errorf("a stopped connection has one definition: Search Console's own retry limit %d, asked %d", gsc.MaxRetries, store.retriesAsked)
	}

	// A wider window takes in the payment reminder due a week and ten minutes from now.
	res, err = u.Upcoming(context.Background(), 8, "")
	if err != nil {
		t.Fatal(err)
	}
	if last := res.Rows[len(res.Rows)-1]; len(res.Rows) != 7 || last.OrganizationID != upOrg5 ||
		last.EmailType != "billing_payment_reminder" || last.DueAt.Format(time.RFC3339) != "2026-11-16T22:10:00Z" {
		t.Errorf("eight days: %d rows, last %+v", len(res.Rows), last)
	}

	// One workspace.
	res, err = u.Upcoming(context.Background(), 31, upOrg1)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 2 {
		t.Fatalf("one workspace's nudges: %+v", res.Rows)
	}
	for _, r := range res.Rows {
		if r.OrganizationID != upOrg1 {
			t.Errorf("another workspace's row under an org filter: %+v", r)
		}
	}
	if res, err = u.Upcoming(context.Background(), 31, "99999999-9999-4999-8999-999999999999"); err != nil || len(res.Rows) != 0 || res.Rows == nil {
		t.Errorf("a workspace that has nothing, or does not exist, is an empty list: %+v %v", res, err)
	}
}

func TestUpcomingRefusesAWindowOutsideTheRange(t *testing.T) {
	u := newUpcoming(&upcomingFakeStore{}, nil, clearFlags(), fullUpcomingRules())
	for _, days := range []int{-1, 0, UpcomingMaxDays + 1} {
		if res, err := u.Upcoming(context.Background(), days, ""); !errors.Is(err, ErrUpcomingWindow) || res != nil {
			t.Errorf("days %d: %+v %v, want ErrUpcomingWindow", days, res, err)
		}
	}
	for _, days := range []int{1, UpcomingDefaultDays, UpcomingMaxDays} {
		if _, err := u.Upcoming(context.Background(), days, ""); err != nil {
			t.Errorf("days %d: %v", days, err)
		}
	}
}

// TestUpcomingNamesAreOneNullableLookup: the names are read once for the workspaces that have rows, sorted; a workspace
// the directory does not hold yet has a null name, never an empty string.
func TestUpcomingNamesAreOneNullableLookup(t *testing.T) {
	store := upcomingWindowStore()
	u := newUpcoming(store, nil, clearFlags(), fullUpcomingRules())
	res, err := u.Upcoming(context.Background(), 7, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(store.nameCalls) != 1 || !reflect.DeepEqual(store.nameCalls[0], []string{upOrg1, upOrg2, upOrg3, upOrg5}) {
		t.Errorf("one lookup for the workspaces with rows, sorted and deduplicated: %v", store.nameCalls)
	}
	for _, r := range res.Rows {
		switch r.OrganizationID {
		case upOrg1:
			if r.OrganizationName == nil || *r.OrganizationName != "Northwind Studio" {
				t.Errorf("a known name: %v", r.OrganizationName)
			}
		case upOrg3, upOrg5:
			if r.OrganizationName != nil {
				t.Errorf("a workspace the directory does not hold has a null name, not %q", *r.OrganizationName)
			}
		}
	}
}

// TestUpcomingSourcesAndShape: the weekly summary and the report schedules join the journeys' rows, and the JSON
// carries exactly the documented keys, with whole-second UTC instants, a blocked_by that is never null and a journey
// only on a journey row.
func TestUpcomingSourcesAndShape(t *testing.T) {
	store := upcomingWindowStore()
	store.schedules = []*database.ReportSchedule{
		{ID: "r1", OrganizationID: upOrg2, Every: "month", NextRunAt: mustTime("2026-11-10T08:00:00.400Z")},
		{ID: "r2", OrganizationID: upOrg2, Every: "quarter", NextRunAt: mustTime("2026-12-31T08:00:00Z")}, // beyond the window
		{ID: "r3", OrganizationID: upOrg3, Every: "quarter", NextRunAt: mustTime("2026-11-11T08:00:00Z")},
	}
	store.state = []database.LifecycleFeedState{{OrganizationID: upOrg1, SentAt: mustTime("2026-11-09T21:57:12Z"), WorkspaceExists: true}}
	weekly := &upcomingFakeWeekly{rows: []WeeklyUpcoming{
		{OrganizationID: upOrg1, Week: mustTime("2026-11-09T00:00:00Z"), Slot: mustTime("2026-11-16T07:00:00Z"), Due: mustTime("2026-11-16T07:00:00Z"), Zone: "Europe/Brussels"},
		{OrganizationID: upOrg2, Week: mustTime("2026-11-09T00:00:00Z"), Slot: mustTime("2026-11-16T07:00:00Z"), Due: mustTime("2026-11-16T08:00:00Z"), Zone: "Europe/Brussels"},
		{OrganizationID: upOrg3, Week: mustTime("2026-11-16T00:00:00Z"), Slot: mustTime("2026-11-23T07:00:00Z"), Due: mustTime("2026-11-23T07:00:00Z"), Zone: "UTC"}, // beyond the window
	}}
	u := newUpcoming(store, weekly, clearFlags(), fullUpcomingRules())
	res, err := u.Upcoming(context.Background(), 8, "")
	if err != nil {
		t.Fatal(err)
	}
	if !weekly.gotNow.Equal(upNow) {
		t.Errorf("the weekly schedule is read at the view's clock: %s", weekly.gotNow)
	}

	by := map[string][]UpcomingEmail{}
	for _, r := range res.Rows {
		by[r.Source] = append(by[r.Source], r)
	}
	sched := by[UpcomingSourceReportSchedule]
	if len(sched) != 2 || sched[0].OrganizationID != upOrg2 || sched[1].OrganizationID != upOrg3 {
		t.Fatalf("the monthly and the quarterly schedule inside the window: %+v", sched)
	}
	if sched[0].EmailType != "site_report_ready" || sched[0].Basis != "monthly report schedule" || sched[0].Precision != "within_17m" ||
		sched[0].DueAt.Format(time.RFC3339Nano) != "2026-11-10T08:00:00Z" || sched[1].Basis != "quarterly report schedule" || sched[0].Journey != "" {
		t.Errorf("schedule rows: %+v", sched)
	}
	wk := by[UpcomingSourceWeeklySummary]
	if len(wk) != 2 || wk[0].OrganizationID != upOrg1 || wk[1].OrganizationID != upOrg2 {
		t.Fatalf("two weekly slots inside the window: %+v", wk)
	}
	if wk[0].EmailType != "summary_weekly" || wk[0].Precision != "within_17m" || wk[0].DueAt.Format(time.RFC3339) != "2026-11-16T07:00:00Z" ||
		wk[0].Basis != "weekly slot Monday 08:00 Europe/Brussels, week of 9 Nov" {
		t.Errorf("weekly row: %+v", wk[0])
	}
	if wk[1].Basis != "weekly slot Monday 08:00 Europe/Brussels, week of 9 Nov, held until the last site's week ends" {
		t.Errorf("a slot held for a later site's week says so: %q", wk[1].Basis)
	}

	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	if got := sortedKeys(top); !reflect.DeepEqual(got, []string{"feed_last_success_at", "generated_at", "rows", "window_days"}) {
		t.Errorf("top-level keys %v", got)
	}
	if top["generated_at"] != "2026-11-09T22:00:00Z" || top["feed_last_success_at"] != "2026-11-09T21:57:12Z" || top["window_days"] != float64(8) {
		t.Errorf("generated %v, feed last success %v, window %v", top["generated_at"], top["feed_last_success_at"], top["window_days"])
	}
	for _, r := range top["rows"].([]any) {
		row := r.(map[string]any)
		want := []string{"basis", "blocked_by", "due_at", "email_type", "organization_id", "organization_name", "precision", "source", "timezone"}
		if row["source"] == UpcomingSourceJourney {
			want = append(want, "journey")
			sort.Strings(want)
		}
		if got := sortedKeys(row); !reflect.DeepEqual(got, want) {
			t.Errorf("row keys %v, want %v (%v)", got, want, row)
		}
		if blocked, ok := row["blocked_by"].([]any); !ok || len(blocked) != 0 {
			t.Errorf("nothing blocks these rows, and blocked_by is an empty list, never null: %#v", row["blocked_by"])
		}
		due, err := time.Parse(time.RFC3339, row["due_at"].(string))
		if err != nil || due.Location() != time.UTC || due.Nanosecond() != 0 || !strings.HasSuffix(row["due_at"].(string), "Z") {
			t.Errorf("due_at is a whole-second UTC instant: %v", row["due_at"])
		}
	}

	// Nothing sent yet: the feed has no last success.
	store.state = nil
	res, err = u.Upcoming(context.Background(), 8, "")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(res)
	if !strings.Contains(string(raw), `"feed_last_success_at":null`) {
		t.Errorf("a feed that never sent has a null last success: %s", raw)
	}
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestUpcomingNamesNoPersonAndNoDomain: ids, workspace names and email types, nothing else. The fixtures carry a site's
// domain, a schedule's name, its recipients and its site, a person's id: none may reach the answer.
func TestUpcomingNamesNoPersonAndNoDomain(t *testing.T) {
	const domain, scheduleName, person, siteID = "customer-secret.example", "Quarterly board numbers", "99999999-9999-4999-8999-999999999999", "site-secret-id"
	store := &upcomingFakeStore{
		workspaces: []database.LifecycleFeedWorkspace{{
			OrganizationID: upOrg1, Sites: 1, SitesWithoutData: 1, OwnerJoinedAt: tptr("2026-11-09T20:50:00Z"),
			Pending: &database.StalledInstall{SiteID: siteID, OrganizationID: upOrg1, Domain: domain, CreatedAt: mustTime("2026-11-09T20:00:00Z")},
		}},
		schedules: []*database.ReportSchedule{{ID: "r1", SiteID: siteID, OrganizationID: upOrg1, Name: scheduleName, Every: "month",
			RecipientUserIDs: []string{person}, CreatedBy: func() *string { s := person; return &s }(), NextRunAt: mustTime("2026-11-10T08:00:00Z")}},
		downs: []database.OpenDownEpisode{{OrganizationID: upOrg1, StartedAt: mustTime("2026-11-09T12:00:00Z")}},
		names: map[string]database.OrganizationDirectoryRow{upOrg1: {Name: "Northwind Studio", Slug: "northwind"}},
		sites: []*database.Site{weeklySite(siteID, upOrg1, domain, "Europe/Brussels", mustTime("2026-11-09T20:00:00Z"))},
	}
	u := newUpcoming(store, nil, clearFlags(), fullUpcomingRules())
	res, err := u.Upcoming(context.Background(), 31, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) < 4 {
		t.Fatalf("the fixture should produce welcome, install, report and outage rows: %+v", res.Rows)
	}
	raw, _ := json.Marshal(res)
	for _, secret := range []string{domain, scheduleName, person, siteID, "@", "northwind\""} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the answer carries %q: %s", secret, raw)
		}
	}
}

func TestUpcomingFeedLastSuccess(t *testing.T) {
	state := []database.LifecycleFeedState{
		{OrganizationID: upOrg1, SentAt: mustTime("2026-11-09T10:00:00Z"), WorkspaceExists: true},
		{OrganizationID: upOrg2, SentAt: mustTime("2026-11-09T12:00:00Z"), WorkspaceExists: true},
		{OrganizationID: upOrg3, SentAt: mustTime("2026-11-09T13:00:00Z"), WorkspaceExists: false}, // deleted: awaiting its erasure
	}
	got := feedLastSuccess(state)
	if got == nil || !got.Equal(mustTime("2026-11-09T12:00:00Z")) {
		t.Errorf("the newest send to a workspace that still exists: %v", got)
	}
	if feedLastSuccess(nil) != nil || feedLastSuccess(state[2:]) != nil {
		t.Error("nothing sent, or only to deleted workspaces: null")
	}
}

// TestUpcomingAReadThatFailsFailsTheAnswer: half a schedule that looks complete is worse than none, so any read that
// fails fails the whole answer, with no rows.
func TestUpcomingAReadThatFailsFailsTheAnswer(t *testing.T) {
	for _, method := range []string{"ListLifecycleFeedWorkspaces", "ListLifecycleTimerFacts", "ListLifecycleFeedState",
		"ListOpenDownEpisodes", "ListDueReportSchedules", "GetOrganizationsByIDs", "ListWeeklySummarySites"} {
		store := upcomingWindowStore()
		store.failing = method
		res, err := newUpcoming(store, nil, clearFlags(), fullUpcomingRules()).Upcoming(context.Background(), 7, "")
		if !errors.Is(err, errUpcomingRead) || res != nil {
			t.Errorf("%s failing: %+v %v, want the read error and no answer", method, res, err)
		}
	}
	weekly := &upcomingFakeWeekly{err: errUpcomingRead}
	if res, err := newUpcoming(upcomingWindowStore(), weekly, clearFlags(), fullUpcomingRules()).Upcoming(context.Background(), 7, ""); !errors.Is(err, errUpcomingRead) || res != nil {
		t.Errorf("the weekly schedule failing: %+v %v", res, err)
	}
	monthly := &upcomingFakeMonthly{err: errUpcomingRead}
	u := NewLifecycleUpcoming(upcomingWindowStore(), &upcomingFakeWeekly{}, monthly, clearFlags(), fullUpcomingRules(), func() time.Time { return upNow })
	if res, err := u.Upcoming(context.Background(), 7, ""); !errors.Is(err, errUpcomingRead) || res != nil {
		t.Errorf("the monthly schedule failing: %+v %v", res, err)
	}
}

// ── what would stop a row ──

// TestUpcomingRuleBlockers: the configured rules the message path applies, as the row names them.
func TestUpcomingRuleBlockers(t *testing.T) {
	floor := mustTime("2026-09-20T00:00:00Z")
	before, after := floor.Add(-time.Hour), floor.Add(time.Hour)
	full := fullUpcomingRules()
	without := func(mutate func(*LifecycleMessageRules)) LifecycleMessageRules {
		r := fullUpcomingRules()
		mutate(&r)
		return r
	}
	for _, c := range []struct {
		name    string
		email   notifications.NotificationType
		step    int
		instant time.Time
		rules   LifecycleMessageRules
		want    []string
	}{
		{"nudge: fully configured, joined after the floor", notifications.LifecycleNoSite, 1, after, full, nil},
		{"nudge: the type is unconfigured", notifications.LifecycleNoSite, 1, after, without(func(r *LifecycleMessageRules) { r.Nudge = nil }),
			[]string{"not_configured:LIFECYCLE_NUDGE_NOT_BEFORE"}},
		{"nudge: owner joined before the floor", notifications.LifecycleNoSite, 1, before, full, []string{"floor:LIFECYCLE_NUDGE_NOT_BEFORE"}},
		{"nudge: step 2 is off while its delay is 0", notifications.LifecycleNoSite, 2, after,
			without(func(r *LifecycleMessageRules) { r.Nudge.Step2AfterDays = 0 }), []string{"not_configured:LIFECYCLE_NUDGE_STEP2_AFTER_DAYS"}},
		{"nudge: step 1 is not stopped by a disabled step 2", notifications.LifecycleNoSite, 1, after,
			without(func(r *LifecycleMessageRules) { r.Nudge.Step2AfterDays = 0 }), nil},
		{"nudge: step 2 before the floor says both", notifications.LifecycleNoSite, 2, before,
			without(func(r *LifecycleMessageRules) { r.Nudge.Step2AfterDays = 0 }),
			[]string{"not_configured:LIFECYCLE_NUDGE_STEP2_AFTER_DAYS", "floor:LIFECYCLE_NUDGE_NOT_BEFORE"}},
		{"nudge: an unknown instant is judged by no floor", notifications.LifecycleNoSite, 1, time.Time{}, full, nil},
		{"install email: unconfigured", notifications.LifecycleInstallStalled, 0, after, without(func(r *LifecycleMessageRules) { r.InstallStalled = nil }),
			[]string{"not_configured:LIFECYCLE_INSTALL_STALLED_NOT_BEFORE"}},
		{"install email: site created before the floor", notifications.LifecycleInstallStalled, 0, before, full, []string{"floor:LIFECYCLE_INSTALL_STALLED_NOT_BEFORE"}},
		{"install note: its own delay unset", notifications.LifecycleInstallNote, 0, after,
			without(func(r *LifecycleMessageRules) { r.InstallStalled.NoteAfterDays = 0 }), []string{"not_configured:LIFECYCLE_INSTALL_NOTE_AFTER_DAYS"}},
		{"install final: its own delay unset", notifications.LifecycleInstallFinal, 0, after,
			without(func(r *LifecycleMessageRules) { r.InstallStalled.FinalAfterDays = 0 }), []string{"not_configured:LIFECYCLE_INSTALL_FINAL_AFTER_DAYS"}},
		{"install note: the final's delay does not stop the note", notifications.LifecycleInstallNote, 0, after,
			without(func(r *LifecycleMessageRules) { r.InstallStalled.FinalAfterDays = 0 }), nil},
		{"install final: site created before the floor", notifications.LifecycleInstallFinal, 0, before, full, []string{"floor:LIFECYCLE_INSTALL_STALLED_NOT_BEFORE"}},
		{"install email: the note's delay does not stop the email", notifications.LifecycleInstallStalled, 0, after,
			without(func(r *LifecycleMessageRules) { r.InstallStalled.NoteAfterDays = 0 }), nil},
		{"dormant: unconfigured", notifications.LifecycleDormant, 0, after, without(func(r *LifecycleMessageRules) { r.Dormant = nil }),
			[]string{"not_configured:LIFECYCLE_DORMANT_NOT_BEFORE"}},
		{"dormant: last data before the floor", notifications.LifecycleDormant, 0, before, full, []string{"floor:LIFECYCLE_DORMANT_NOT_BEFORE"}},
		{"payment reminder: the dunning window is not longer than the reminder's day", notifications.BillingPaymentReminder, 0, time.Time{},
			without(func(r *LifecycleMessageRules) { r.DunningDays = 7 }), []string{"not_configured:BILLING_DUNNING_DAYS"}},
		{"payment reminder: configured", notifications.BillingPaymentReminder, 0, time.Time{}, full, nil},
		{"still silent: unconfigured", notifications.SiteInstallStillSilent, 0, time.Time{}, without(func(r *LifecycleMessageRules) { r.InstallStillSilent = nil }),
			[]string{"not_configured:INSTALL_SILENT_NOTIFY_NOT_BEFORE"}},
		{"still silent: no day count", notifications.SiteInstallStillSilent, 0, time.Time{}, without(func(r *LifecycleMessageRules) { r.InstallStillSilent.AfterDays = 0 }),
			[]string{"not_configured:INSTALL_SILENT_NOTIFY_NOT_BEFORE"}},
		{"integration stopped: a stop before the emails shipped", notifications.SiteIntegrationStopped, 2, mustTime("2026-11-05T00:00:00Z"), full,
			[]string{"floor:INTEGRATION_EMAILS_NOT_BEFORE"}},
		{"integration stopped: a stop after it", notifications.SiteIntegrationStopped, 2, mustTime("2026-11-07T00:00:00Z"), full, nil},
		{"integration stopped: no floor", notifications.SiteIntegrationStopped, 2, mustTime("2026-11-07T00:00:00Z"),
			without(func(r *LifecycleMessageRules) { r.IntegrationsNotBefore = time.Time{} }), []string{"not_configured:INTEGRATION_EMAILS_NOT_BEFORE"}},
		{"welcome note: joined before it shipped", notifications.LifecycleWelcomeNote, 0, mustTime("2026-11-06T11:59:00Z"), full, []string{"floor:WELCOME_NOTE_NOT_BEFORE"}},
		{"welcome note: joined after", notifications.LifecycleWelcomeNote, 0, mustTime("2026-11-06T12:00:00Z"), full, nil},
		{"welcome note: no floor", notifications.LifecycleWelcomeNote, 0, mustTime("2026-11-07T00:00:00Z"),
			without(func(r *LifecycleMessageRules) { r.WelcomeNotBefore = time.Time{} }), []string{"not_configured:WELCOME_NOTE_NOT_BEFORE"}},
		{"types with no configured rule have none", notifications.BillingCardExpiring, 1, before, full, nil},
		{"plan ending has no floor", notifications.BillingPlanEnding, 0, before, full, nil},
		{"the monitor reminder has no rule", notifications.UptimeMonitorStillDown, 0, time.Time{}, full, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := ruleBlockers(c.email, c.step, c.instant, c.rules)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("blockers %v, want %v", got, c.want)
			}
		})
	}
}

// blockersOf runs the view over one workspace per type of row and returns each type's blocked_by.
func blockersOf(t *testing.T, flags features.Flags, rules LifecycleMessageRules) map[string][]string {
	t.Helper()
	store := &upcomingFakeStore{
		workspaces: []database.LifecycleFeedWorkspace{
			upWorkspace(upOrg1, "2026-11-08T21:50:00Z", 0), // nudge 1 now, nudge 2 in three days
			{OrganizationID: upOrg2, Sites: 1},
		},
		facts:     map[string]*database.SegmentFacts{upOrg2: {SubscriptionStatus: "past_due", PaymentFailedAt: tptr("2026-11-05T08:00:00Z")}},
		downs:     []database.OpenDownEpisode{{OrganizationID: upOrg3, StartedAt: mustTime("2026-11-09T10:00:00Z")}},
		schedules: []*database.ReportSchedule{{OrganizationID: upOrg1, Every: "month", NextRunAt: mustTime("2026-11-10T08:00:00Z")}},
	}
	weekly := &upcomingFakeWeekly{rows: []WeeklyUpcoming{
		{OrganizationID: upOrg1, Week: mustTime("2026-11-09T00:00:00Z"), Slot: mustTime("2026-11-16T07:00:00Z"), Due: mustTime("2026-11-16T07:00:00Z"), Zone: "UTC",
			Blocked: []string{"floor:WEEKLY_SUMMARY_NOT_BEFORE"}},
	}}
	// The still-down row's workspace is not in the feed's list: it has no journey rows but the outage's.
	store.workspaces = append(store.workspaces, database.LifecycleFeedWorkspace{OrganizationID: upOrg3, Sites: 1})
	res, err := newUpcoming(store, weekly, flags, rules).Upcoming(context.Background(), 8, "")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, r := range res.Rows {
		if r.BlockedBy == nil {
			t.Fatalf("blocked_by is never nil: %+v", r)
		}
		out[r.EmailType] = r.BlockedBy
	}
	for _, typ := range []string{"lifecycle_no_site", "billing_payment_reminder", "uptime_monitor_still_down", "summary_weekly", "site_report_ready"} {
		if _, ok := out[typ]; !ok {
			t.Fatalf("the fixture must produce a %s row: %v", typ, out)
		}
	}
	return out
}

// TestUpcomingBlockedBy: the kill switches a sender asks, asked the way it asks them (fail closed), in a fixed order:
// the umbrella, the type's own, then for a journey the feed's and the monitor reminder's routing, then the rules.
func TestUpcomingBlockedBy(t *testing.T) {
	const (
		umbrella = "kill_switch:customer-email-disabled"
		feed     = "kill_switch:lifecycle-feed-disabled"
	)
	engage := func(flags ...string) *featurestest.Fake {
		f := clearFlags()
		for _, name := range flags {
			f.Set(name, true)
		}
		return f
	}
	for _, c := range []struct {
		name  string
		flags *featurestest.Fake
		want  map[string][]string
	}{
		{"nothing engaged", engage(), map[string][]string{
			"lifecycle_no_site": {}, "billing_payment_reminder": {}, "uptime_monitor_still_down": {}, "summary_weekly": {"floor:WEEKLY_SUMMARY_NOT_BEFORE"}, "site_report_ready": {}}},
		{"the umbrella stops every email", engage(features.CustomerEmailDisabled), map[string][]string{
			"lifecycle_no_site": {umbrella}, "billing_payment_reminder": {umbrella}, "uptime_monitor_still_down": {umbrella},
			"summary_weekly": {umbrella, "floor:WEEKLY_SUMMARY_NOT_BEFORE"}, "site_report_ready": {umbrella}}},
		{"the nudge's own switch", engage(features.LifecycleNudgeDisabled), map[string][]string{
			"lifecycle_no_site": {"kill_switch:lifecycle-nudge-disabled"}, "billing_payment_reminder": {}, "uptime_monitor_still_down": {},
			"summary_weekly": {"floor:WEEKLY_SUMMARY_NOT_BEFORE"}, "site_report_ready": {}}},
		{"the plan emails' switch", engage(features.PlanEmailsDisabled), map[string][]string{
			"lifecycle_no_site": {}, "billing_payment_reminder": {"kill_switch:plan-emails-disabled"}, "uptime_monitor_still_down": {},
			"summary_weekly": {"floor:WEEKLY_SUMMARY_NOT_BEFORE"}, "site_report_ready": {}}},
		{"the monitor reminder's switch", engage(features.MonitorStillDownDisabled), map[string][]string{
			"lifecycle_no_site": {}, "billing_payment_reminder": {}, "uptime_monitor_still_down": {"kill_switch:monitor-still-down-disabled"},
			"summary_weekly": {"floor:WEEKLY_SUMMARY_NOT_BEFORE"}, "site_report_ready": {}}},
		{"the weekly summary's switch comes before its floor", engage(features.WeeklySummaryDisabled), map[string][]string{
			"lifecycle_no_site": {}, "billing_payment_reminder": {}, "uptime_monitor_still_down": {},
			"summary_weekly": {"kill_switch:weekly-summary-disabled", "floor:WEEKLY_SUMMARY_NOT_BEFORE"}, "site_report_ready": {}}},
		{"the report schedules' switch", engage(features.ReportSchedulesDisabled), map[string][]string{
			"lifecycle_no_site": {}, "billing_payment_reminder": {}, "uptime_monitor_still_down": {},
			"summary_weekly": {"floor:WEEKLY_SUMMARY_NOT_BEFORE"}, "site_report_ready": {"kill_switch:report-schedules-disabled"}}},
		{"the feed's switch stops the journeys' facts and nothing else", engage(features.LifecycleFeedDisabled), map[string][]string{
			"lifecycle_no_site": {feed}, "billing_payment_reminder": {feed}, "uptime_monitor_still_down": {feed},
			"summary_weekly": {"floor:WEEKLY_SUMMARY_NOT_BEFORE"}, "site_report_ready": {}}},
		{"umbrella and own switch, both listed, umbrella first", engage(features.CustomerEmailDisabled, features.LifecycleNudgeDisabled), map[string][]string{
			"lifecycle_no_site": {umbrella, "kill_switch:lifecycle-nudge-disabled"}, "billing_payment_reminder": {umbrella}, "uptime_monitor_still_down": {umbrella},
			"summary_weekly": {umbrella, "floor:WEEKLY_SUMMARY_NOT_BEFORE"}, "site_report_ready": {umbrella}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := blockersOf(t, c.flags, fullUpcomingRules())
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("blocked_by\n got %v\nwant %v", got, c.want)
			}
		})
	}

	t.Run("the monitor reminder follows the down email's routing", func(t *testing.T) {
		off := featurestest.New() // wave 4 not released: the down email takes today's path and starts no journey
		if got := blockersOf(t, off, fullUpcomingRules())["uptime_monitor_still_down"]; !reflect.DeepEqual(got, []string{"not_routed:dittofeed-route-wave-4"}) {
			t.Errorf("wave 4 off: %v", got)
		}
		bypassed := engage(features.DittofeedBypass)
		if got := blockersOf(t, bypassed, fullUpcomingRules())["uptime_monitor_still_down"]; !reflect.DeepEqual(got, []string{"kill_switch:dittofeed-bypass"}) {
			t.Errorf("bypass engaged: %v", got)
		}
	})

	t.Run("rules follow the switches, in one list", func(t *testing.T) {
		rules := fullUpcomingRules()
		rules.Nudge.NotBefore = mustTime("2026-11-09T00:00:00Z") // the owner joined the day before
		got := blockersOf(t, engage(features.CustomerEmailDisabled), rules)["lifecycle_no_site"]
		if want := []string{umbrella, "floor:LIFECYCLE_NUDGE_NOT_BEFORE"}; !reflect.DeepEqual(got, want) {
			t.Errorf("switches then rules: %v, want %v", got, want)
		}
		rules.Nudge = nil
		got = blockersOf(t, engage(), rules)["lifecycle_no_site"]
		if want := []string{"not_configured:LIFECYCLE_NUDGE_NOT_BEFORE"}; !reflect.DeepEqual(got, want) {
			t.Errorf("an unconfigured type: %v, want %v", got, want)
		}
	})

	t.Run("until the rules have loaded every switch counts as engaged, as it does for the sender", func(t *testing.T) {
		f := clearFlags()
		f.SetReady(false)
		got := blockersOf(t, f, fullUpcomingRules())
		if want := []string{umbrella, "kill_switch:lifecycle-nudge-disabled", feed}; !reflect.DeepEqual(got["lifecycle_no_site"], want) {
			t.Errorf("nudge: %v, want %v", got["lifecycle_no_site"], want)
		}
		if want := []string{umbrella, "kill_switch:monitor-still-down-disabled", feed, "kill_switch:dittofeed-bypass"}; !reflect.DeepEqual(got["uptime_monitor_still_down"], want) {
			t.Errorf("monitor reminder: %v, want %v", got["uptime_monitor_still_down"], want)
		}
		if want := []string{umbrella, "kill_switch:report-schedules-disabled"}; !reflect.DeepEqual(got["site_report_ready"], want) {
			t.Errorf("report schedule: %v, want %v", got["site_report_ready"], want)
		}
	})
}

func TestNewLifecycleUpcomingRefusesNoFlags(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("a view that cannot ask the kill switches would show every blocked email as free to go: it must not be built")
		}
	}()
	NewLifecycleUpcoming(&upcomingFakeStore{}, &upcomingFakeWeekly{}, &upcomingFakeMonthly{}, nil, LifecycleMessageRules{}, time.Now)
}

// TestUpcomingMonthlySummary: the monthly summary's slots are rows of their own source, stopped by their own kill switch
// and the umbrella (never by the weekly's), and every row carries its workspace's timezone: the oldest live site's, or
// null for a workspace with none.
func TestUpcomingMonthlySummary(t *testing.T) {
	now := mustTime("2026-11-25T12:00:00Z")
	engaged := func(flags ...string) *featurestest.Fake {
		f := clearFlags()
		for _, name := range flags {
			f.Set(name, true)
		}
		return f
	}
	const floor = "floor:MONTHLY_SUMMARY_NOT_BEFORE"
	for _, tc := range []struct {
		name  string
		flags *featurestest.Fake
		want  map[string][]string
	}{
		{"nothing engaged", clearFlags(), map[string][]string{upOrg1: {}, upOrg2: {floor}}},
		{"its own kill switch", engaged(features.MonthlySummaryDisabled),
			map[string][]string{upOrg1: {"kill_switch:monthly-summary-disabled"}, upOrg2: {"kill_switch:monthly-summary-disabled", floor}}},
		{"the weekly summary's switch does not stop it", engaged(features.WeeklySummaryDisabled), map[string][]string{upOrg1: {}, upOrg2: {floor}}},
		{"the umbrella", engaged(features.CustomerEmailDisabled),
			map[string][]string{upOrg1: {"kill_switch:customer-email-disabled"}, upOrg2: {"kill_switch:customer-email-disabled", floor}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &upcomingFakeStore{sites: []*database.Site{
				weeklySite("s-new", upOrg1, "new.example", "America/Los_Angeles", mustTime("2026-06-01T00:00:00Z")),
				weeklySite("s-old", upOrg1, "old.example", "Europe/Brussels", mustTime("2026-01-01T00:00:00Z")),
			}}
			monthly := &upcomingFakeMonthly{rows: []MonthlyUpcoming{
				{OrganizationID: upOrg1, Month: mustTime("2026-11-01T00:00:00Z"), Slot: mustTime("2026-12-01T07:00:00Z"),
					Due: mustTime("2026-12-01T08:00:00Z"), Zone: "Europe/Brussels"},
				{OrganizationID: upOrg2, Month: mustTime("2026-11-01T00:00:00Z"), Slot: mustTime("2026-12-01T07:00:00Z"),
					Due: mustTime("2026-12-01T07:00:00Z"), Zone: "Europe/Brussels", Blocked: []string{floor}},
				{OrganizationID: upOrg3, Month: mustTime("2026-12-01T00:00:00Z"), Slot: mustTime("2027-01-01T07:00:00Z"),
					Due: mustTime("2027-01-01T07:00:00Z"), Zone: "Europe/Brussels"}, // beyond the window
			}}
			u := NewLifecycleUpcoming(store, &upcomingFakeWeekly{}, monthly, tc.flags, fullUpcomingRules(), func() time.Time { return now })
			res, err := u.Upcoming(context.Background(), 7, "")
			if err != nil {
				t.Fatal(err)
			}
			if !monthly.gotNow.Equal(now) {
				t.Errorf("the monthly schedule is read at the view's clock: %s", monthly.gotNow)
			}
			got := map[string]UpcomingEmail{}
			for _, r := range res.Rows {
				if r.Source != UpcomingSourceMonthlySummary {
					t.Errorf("only monthly rows from this fixture: %+v", r)
				}
				got[r.OrganizationID] = r
			}
			if len(got) != 2 {
				t.Fatalf("rows %+v, want the two inside the window", res.Rows)
			}
			one, two := got[upOrg1], got[upOrg2]
			if one.EmailType != "summary_monthly" || one.Precision != UpcomingPrecisionWithin17m || one.DueAt.Format(time.RFC3339) != "2026-12-01T08:00:00Z" ||
				one.Basis != "monthly slot the 1st 08:00 Europe/Brussels, month of November 2026, held until the last site's month ends" {
				t.Errorf("the held row: %+v", one)
			}
			if two.Basis != "monthly slot the 1st 08:00 Europe/Brussels, month of November 2026" || two.DueAt.Format(time.RFC3339) != "2026-12-01T07:00:00Z" {
				t.Errorf("the plain row: %+v", two)
			}
			if one.Timezone == nil || *one.Timezone != "Europe/Brussels" {
				t.Errorf("the workspace's timezone is its oldest site's: %v", one.Timezone)
			}
			if two.Timezone != nil {
				t.Errorf("a workspace with no live site has no timezone: %q", *two.Timezone)
			}
			for org, want := range tc.want {
				if g := got[org].BlockedBy; !reflect.DeepEqual(g, want) {
					t.Errorf("%s blocked_by %#v, want %#v", org, g, want)
				}
			}
		})
	}
}
