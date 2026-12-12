//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
	"github.com/ciphera/pulse-backend/internal/installlook"
	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

type producedEvent struct {
	org      string
	typ      notifications.NotificationType
	payload  map[string]any
	link     string
	label    string
	dedupKey string
	toOwner  string
	siteID   string
	// recipients are the people a message was named to, in order (empty: the whole team).
	recipients []string
}

// deliverStore is Pulse's state for one workspace, and Iris.
type deliverStore struct {
	missing   bool
	owners    []database.SiteLessOrg
	firstData *database.OrgFirstData
	install   *database.StalledInstall
	dormancy  *database.DormantOrg
	// The inactive-workspace rule's view: nil row and no warning unless a test sets them.
	inactivityRow    *database.InactivityRow
	inactivityWarned bool
	ending           *database.PlanEnding
	// The plan-end email's data sentence: the workspace's oldest counted visit (round 23, D3 A).
	oldestVisit    time.Time
	hasOldestVisit bool
	oldestErr      error
	renewal        *database.Renewal
	quiet          []database.QuietEpisode
	stopped        []database.StoppedIntegration
	ready          []database.ReadyIntegration
	readyFrom      time.Time // the since ListReadyIntegrations was asked with
	noticed        []string  // MarkGrantEndNoticed calls: "<org> <end day>"
	noticeErr      error
	failure        *database.PaymentFailure
	first          *database.FirstOwner
	incident       *database.OpenUptimeIncident
	// The check's email choice (the Uptime module's phase 7): nil reads as the whole team. admins answer roles.manage,
	// members IsOrgMember.
	uptimeNotice *database.UptimeNoticeSite
	admins       []string
	members      map[string]bool
	card         *database.CardExpiring
	asked        []string // GetOpenUptimeIncident calls: the monitor ids
	produced     []producedEvent
	// * The routed path (dittofeed_path.go): stored messages, claims, and the requests produced from them.
	routed     map[string]*database.DittofeedMessage
	claimLost  bool // another delivery claims first
	produceErr error
	// billingRows are the teams' billing rows a routed type checks again at delivery (messageRechecks).
	billingRows map[string]*database.OrganizationBilling
	routedOut   []string // message ids produced to Iris

	// The workspace's open offer and the people who manage its billing (rulings D19 to D22): offerErr and managersErr
	// are failed reads.
	offer       *database.BillingOffer
	offerErr    error
	managers    []string
	managersErr error

	// The workspace's only site (ask 18): "" for a workspace with several, onlySiteErr a failed read.
	onlySite    string
	onlySiteErr error

	// The look before an install reminder (install_reminder_look.go): the row GetInstallLook answers, a failed read,
	// and the sites it was asked about.
	look      *installlook.Look
	lookErr   error
	lookAsked []string
}

func (s *deliverStore) CreateAndFanoutEvent(_ context.Context, org string, typ notifications.NotificationType, payload json.RawMessage, link, label *string, opts iris.ProduceOpts) (string, int, error) {
	e := producedEvent{org: org, typ: typ, dedupKey: opts.DedupKey}
	// * The welcome note passes no link (its one link is Iris's fixed address): nil stays "".
	if link != nil {
		e.link = *link
	}
	if label != nil {
		e.label = *label
	}
	_ = json.Unmarshal(payload, &e.payload)
	if len(opts.Recipients) == 1 {
		e.toOwner = opts.Recipients[0].SubjectRef
	}
	for _, r := range opts.Recipients {
		e.recipients = append(e.recipients, r.SubjectRef)
	}
	if opts.SiteID != nil {
		e.siteID = *opts.SiteID
	}
	s.produced = append(s.produced, e)
	return "evt", 1, nil
}

func (s *deliverStore) GetDittofeedMessage(_ context.Context, id string) (*database.DittofeedMessage, error) {
	m, ok := s.routed[id]
	if !ok {
		return nil, database.ErrNoSuchDittofeedMessage
	}
	c := *m
	return &c, nil
}
func (s *deliverStore) ClaimDittofeedMessage(_ context.Context, id, outcome string, at time.Time) (bool, error) {
	m, ok := s.routed[id]
	if !ok || m.DeliveredAt != nil || s.claimLost {
		return false, nil
	}
	m.DeliveredAt, m.Outcome = &at, outcome
	return true, nil
}
func (s *deliverStore) GetOrganizationBilling(_ context.Context, orgID string) (*database.OrganizationBilling, error) {
	ob := s.billingRows[orgID]
	if ob == nil {
		return nil, nil
	}
	c := *ob
	return &c, nil
}
func (s *deliverStore) ProduceRoutedMessage(_ context.Context, m *database.DittofeedMessage) error {
	if s.produceErr != nil {
		return s.produceErr
	}
	s.routedOut = append(s.routedOut, m.MessageID)
	return nil
}

func (s *deliverStore) gone() error {
	if s.missing {
		return database.ErrNoSuchWorkspace
	}
	return nil
}
func (s *deliverStore) ListSiteLessOrgOwners(context.Context, string) ([]database.SiteLessOrg, error) {
	return s.owners, s.gone()
}
func (s *deliverStore) GetOrgFirstData(context.Context, string) (*database.OrgFirstData, error) {
	return s.firstData, s.gone()
}
func (s *deliverStore) GetInstallNeverStarted(_ context.Context, _, siteID string) (*database.StalledInstall, error) {
	if s.install != nil && s.install.SiteID != siteID {
		return nil, s.gone()
	}
	return s.install, s.gone()
}
func (s *deliverStore) GetInstallLook(_ context.Context, siteID string) (*installlook.Look, error) {
	s.lookAsked = append(s.lookAsked, siteID)
	if s.look == nil || s.look.SiteID != siteID {
		return nil, s.lookErr
	}
	c := *s.look
	return &c, s.lookErr
}
func (s *deliverStore) GetOrgDormancy(context.Context, string) (*database.DormantOrg, error) {
	return s.dormancy, s.gone()
}
func (s *deliverStore) GetInactivityRow(context.Context, string) (*database.InactivityRow, error) {
	return s.inactivityRow, nil
}
func (s *deliverStore) HasInactivityWarning(context.Context, string) (bool, error) {
	return s.inactivityWarned, nil
}
func (s *deliverStore) GetFirstOwner(context.Context, string) (*database.FirstOwner, error) {
	return s.first, s.gone()
}
func (s *deliverStore) GetOpenUptimeIncident(_ context.Context, monitorID string) (*database.OpenUptimeIncident, error) {
	s.asked = append(s.asked, monitorID)
	if s.incident == nil || s.incident.MonitorID != monitorID {
		return nil, nil
	}
	c := *s.incident
	return &c, nil
}
func (s *deliverStore) GetPlanEnding(context.Context, string) (*database.PlanEnding, error) {
	return s.ending, s.gone()
}
func (s *deliverStore) OldestCountedPageview(context.Context, string) (time.Time, bool, error) {
	return s.oldestVisit, s.hasOldestVisit, s.oldestErr
}
func (s *deliverStore) OnlySiteDomain(context.Context, string) (string, error) {
	return s.onlySite, s.onlySiteErr
}
func (s *deliverStore) GetOpenBillingOffer(context.Context, string) (*database.BillingOffer, error) {
	return s.offer, s.offerErr
}
func (s *deliverStore) ListOrgMembersWithPermission(_ context.Context, _, perm string) ([]string, error) {
	switch perm {
	case "billing.manage":
		return s.managers, s.managersErr
	case "roles.manage":
		return s.admins, nil
	}
	return nil, errors.New("read for " + perm + ", want billing.manage or roles.manage")
}
func (s *deliverStore) UptimeNoticeSiteOf(_ context.Context, monitorID string) (*database.UptimeNoticeSite, error) {
	if s.uptimeNotice != nil {
		c := *s.uptimeNotice
		return &c, nil
	}
	if s.incident == nil || s.incident.MonitorID != monitorID {
		return nil, nil
	}
	return &database.UptimeNoticeSite{OrganizationID: s.incident.OrganizationID, Domain: s.incident.Domain, AlertEmail: "team"}, nil
}
func (s *deliverStore) IsOrgMember(_ context.Context, _, userID string) (bool, error) {
	return s.members[userID], nil
}
func (s *deliverStore) GetCardExpiring(context.Context, string) (*database.CardExpiring, error) {
	return s.card, s.gone()
}
func (s *deliverStore) GetRenewal(context.Context, string) (*database.Renewal, error) {
	return s.renewal, s.gone()
}
func (s *deliverStore) ListOpenQuietEpisodes(context.Context, string) ([]database.QuietEpisode, error) {
	return s.quiet, s.gone()
}
func (s *deliverStore) ListStoppedIntegrations(context.Context, string, int) ([]database.StoppedIntegration, error) {
	return s.stopped, s.gone()
}
func (s *deliverStore) MarkGrantEndNoticed(_ context.Context, org string, endsOn time.Time) error {
	if s.noticeErr != nil {
		return s.noticeErr
	}
	s.noticed = append(s.noticed, org+" "+endsOn.Format(time.DateOnly))
	return nil
}
func (s *deliverStore) GetPaymentFailure(context.Context, string) (*database.PaymentFailure, error) {
	return s.failure, s.gone()
}
func (s *deliverStore) ListReadyIntegrations(_ context.Context, _ string, since time.Time) ([]database.ReadyIntegration, error) {
	s.readyFrom = since
	return s.ready, s.gone()
}

var (
	deliverNow   = mustTime("2026-11-05T12:00:00Z")
	deliverFloor = mustTime("2026-10-01T00:00:00Z")
)

// deliverRules is one configuration of the four types: nudge after 3 days (step 2 after 10), first data within 4
// days, install-stalled after 48 hours (its day-7 note after 7 days), dormant after 30 days; every floor 01-10-2026.
func deliverRules() LifecycleMessageRules {
	return LifecycleMessageRules{
		Nudge:          &LifecycleNudgeConfig{AfterDays: 3, WindowDays: 4, Step2AfterDays: 10, NotBefore: deliverFloor, ExcludedOwnerIDs: []string{"user-excluded"}},
		FirstData:      &LifecycleFirstDataConfig{WindowDays: 4, NotBefore: deliverFloor},
		InstallStalled: &LifecycleInstallStalledConfig{AfterHours: 48, NotBefore: deliverFloor, NoteAfterDays: 7, FinalAfterDays: 14},
		Dormant:        &LifecycleDormantConfig{AfterDays: 30, NotBefore: deliverFloor},
		// * W1-f, the day-14 email's floor and 30 days.
		InstallStillSilent: &LifecycleStillSilentConfig{AfterDays: 30, NotBefore: deliverFloor},
		// * W1-a and W1-b.
		IntegrationsNotBefore: deliverFloor,
		// * The welcome note.
		WelcomeNotBefore: deliverFloor,
		// * W1-e: a 14-day dunning window.
		DunningDays: 14,
	}
}

func deliver(t *testing.T, s *deliverStore, flags features.Flags, rules LifecycleMessageRules, m LifecycleMessage) LifecycleDelivery {
	t.Helper()
	if m.OrganizationID == "" {
		m.OrganizationID = "org-1"
	}
	d, err := DeliverLifecycleMessage(context.Background(), s, flags, rules, m, deliverNow)
	if err != nil {
		t.Fatalf("deliver %+v: %v", m, err)
	}
	return d
}

func wantSkipped(t *testing.T, d LifecycleDelivery, s *deliverStore, reason string) {
	t.Helper()
	if d.Produced || d.Skipped != reason {
		t.Errorf("delivery = %+v, want skipped %q", d, reason)
	}
	if len(s.produced) != 0 {
		t.Errorf("a skipped message produced %+v", s.produced)
	}
}

// The dormant email stands down when the inactive-workspace rule warns the workspace instead: it already has, or the
// workspace qualifies now and the rule is running. While the rule's switch is engaged the dormant email goes.
//
// MUST FAIL ON: both emails for one silence, the dormant email lost while the rule is paused, or a workspace somebody
// still uses losing its dormant email.
func TestDormantStandsDownForTheInactivityWarning(t *testing.T) {
	now := mustTime("2026-12-20T12:00:00Z") // after Terms 14.3 took effect
	quietSince := mustTime("2026-10-01T00:00:00Z")
	quietRow := &database.InactivityRow{OrganizationID: "org-1", CreatedAt: mustTime("2026-09-01T00:00:00Z"), Members: 1,
		LastEventAt: &quietSince}
	signedIn := mustTime("2026-12-10T09:00:00Z")
	usedRow := &database.InactivityRow{OrganizationID: "org-1", CreatedAt: mustTime("2026-09-01T00:00:00Z"), Members: 1,
		LastEventAt: &quietSince, LastActiveAt: &signedIn}
	paused := featurestest.New()
	paused.Set(features.InactiveDeletionDisabled, true)

	for _, tc := range []struct {
		name     string
		row      *database.InactivityRow
		warned   bool
		flags    features.Flags
		produced bool
	}{
		{"already warned", usedRow, true, featurestest.New(), false},
		{"quiet 80 days, the rule running", quietRow, false, featurestest.New(), false},
		{"quiet 80 days, the rule paused", quietRow, false, paused, true},
		{"its sites quiet, someone signed in 10 days ago", usedRow, false, featurestest.New(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &deliverStore{dormancy: &database.DormantOrg{OrganizationID: "org-1", LastEventAt: quietSince},
				inactivityRow: tc.row, inactivityWarned: tc.warned}
			d, err := DeliverLifecycleMessage(context.Background(), s, tc.flags, deliverRules(),
				LifecycleMessage{Type: notifications.LifecycleDormant, OrganizationID: "org-1"}, now)
			if err != nil {
				t.Fatal(err)
			}
			if tc.produced {
				if !d.Produced || len(s.produced) != 1 {
					t.Fatalf("delivery %+v: want the dormant email produced", d)
				}
				return
			}
			wantSkipped(t, d, s, SkipInactivityWarning)
		})
	}
}

func TestDeliverNudgeProducesTheNudge(t *testing.T) {
	joined := deliverNow.AddDate(0, 0, -5)
	s := &deliverStore{owners: []database.SiteLessOrg{{OrganizationID: "org-1", OwnerUserID: "user-1", OwnerJoinedAt: joined}}}
	d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleNoSite, Step: 1})
	if !d.Produced || len(s.produced) != 1 {
		t.Fatalf("delivery %+v produced %+v", d, s.produced)
	}
	e := s.produced[0]
	if e.typ != notifications.LifecycleNoSite || e.dedupKey != lifecycleDedupKeyFor("org-1", 1) || e.toOwner != "user-1" {
		t.Errorf("event = %+v: the nudge's type, its per-step dedup key and the owner alone", e)
	}
	if e.payload["days_since_created"] != float64(5) || e.payload["step"] != float64(1) || e.link != "/sites/new" {
		t.Errorf("payload %v link %q", e.payload, e.link)
	}
	// * The second step under its own key, once Step2AfterDays has passed.
	s2 := &deliverStore{owners: []database.SiteLessOrg{{OrganizationID: "org-1", OwnerUserID: "user-1", OwnerJoinedAt: deliverNow.AddDate(0, 0, -11)}}}
	if d := deliver(t, s2, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleNoSite, Step: 2}); !d.Produced || s2.produced[0].dedupKey != lifecycleDedupKeyFor("org-1", 2) {
		t.Errorf("step 2: %+v %+v", d, s2.produced)
	}
}

func TestDeliverNudgeSkipsWhatItMustNotSend(t *testing.T) {
	owner := func(id string, joined time.Time) []database.SiteLessOrg {
		return []database.SiteLessOrg{{OrganizationID: "org-1", OwnerUserID: id, OwnerJoinedAt: joined}}
	}
	for _, tc := range []struct {
		name   string
		owners []database.SiteLessOrg
		step   int
		rules  func(*LifecycleMessageRules)
		reason string
	}{
		{"the workspace has a site now", nil, 1, nil, SkipNoLongerTrue},
		{"joined two days ago", owner("user-1", deliverNow.AddDate(0, 0, -2)), 1, nil, SkipTooEarly},
		{"joined before the floor", owner("user-1", deliverFloor.Add(-time.Hour)), 1, nil, SkipBeforeFloor},
		{"an excluded owner", owner("user-excluded", deliverNow.AddDate(0, 0, -5)), 1, nil, SkipExcluded},
		{"step 2 before its day", owner("user-1", deliverNow.AddDate(0, 0, -5)), 2, nil, SkipTooEarly},
		{"step 2 switched off", owner("user-1", deliverNow.AddDate(0, 0, -20)), 2, func(r *LifecycleMessageRules) { r.Nudge.Step2AfterDays = 0 }, SkipStepDisabled},
		{"the type is not configured", owner("user-1", deliverNow.AddDate(0, 0, -5)), 1, func(r *LifecycleMessageRules) { r.Nudge = nil }, SkipNotConfigured},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := deliverRules()
			if tc.rules != nil {
				tc.rules(&rules)
			}
			s := &deliverStore{owners: tc.owners}
			wantSkipped(t, deliver(t, s, featurestest.New(), rules, LifecycleMessage{Type: notifications.LifecycleNoSite, Step: tc.step}), s, tc.reason)
		})
	}
}

func TestDeliverFirstData(t *testing.T) {
	data := func(at time.Time) *database.OrgFirstData {
		return &database.OrgFirstData{OrganizationID: "org-1", SiteID: "site-1", Domain: "example.com", FirstEventAt: at}
	}
	s := &deliverStore{firstData: data(deliverNow.Add(-6 * time.Hour))}
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleFirstData}); !d.Produced {
		t.Fatalf("delivery %+v", d)
	}
	e := s.produced[0]
	if e.dedupKey != lifecycleFirstDataDedupKey("org-1") || e.siteID != "site-1" || e.toOwner != "" || e.payload["domain"] != "example.com" {
		t.Errorf("event = %+v: the per-workspace key, the site, the whole workspace, the domain added here", e)
	}
	for _, tc := range []struct {
		name   string
		data   *database.OrgFirstData
		reason string
	}{
		{"no data yet", nil, SkipNoLongerTrue},
		{"landed five days ago", data(deliverNow.AddDate(0, 0, -5)), SkipNotRecent},
		{"landed before the floor", data(deliverFloor.Add(-time.Hour)), SkipBeforeFloor},
	} {
		s := &deliverStore{firstData: tc.data}
		wantSkipped(t, deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleFirstData}), s, tc.reason)
	}
}

// TestDeliverFirstDataMentionsTheWeeklySummary (W1-g): the payload says the summary is on only when the weekly job
// would send it to the workspace: its kill switch not engaged. Every workspace gets the summary since 09-11-2026 (the
// beta flag that held it to some workspaces was released and removed).
func TestDeliverFirstDataMentionsTheWeeklySummary(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags func() *featurestest.Fake
		want  bool
	}{
		{"its kill switch released", featurestest.New, true},
		{"its kill switch engaged", func() *featurestest.Fake {
			f := featurestest.New()
			f.Set(features.WeeklySummaryDisabled, true)
			return f
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &deliverStore{firstData: &database.OrgFirstData{OrganizationID: "org-1", SiteID: "site-1", Domain: "example.com",
				FirstEventAt: deliverNow.Add(-6 * time.Hour)}}
			if d := deliver(t, s, tc.flags(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleFirstData}); !d.Produced {
				t.Fatalf("delivery %+v", d)
			}
			got, present := s.produced[0].payload["weekly_summary"]
			if tc.want && got != true {
				t.Errorf("weekly_summary = %v, want true", got)
			}
			if !tc.want && present {
				t.Errorf("weekly_summary present (%v): the email must say nothing about the summary", got)
			}
		})
	}
}

func TestDeliverInstallStalled(t *testing.T) {
	site := func(created time.Time, verified bool, dropped map[string]int64) *database.StalledInstall {
		return &database.StalledInstall{SiteID: "site-1", OrganizationID: "org-1", Domain: "example.com", CreatedAt: created, Verified: verified, Dropped: dropped}
	}
	s := &deliverStore{install: site(deliverNow.Add(-72*time.Hour), true, map[string]int64{string(ingestdrops.ReasonQuarantined): 9})}
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleInstallStalled, SiteID: "site-1"}); !d.Produced {
		t.Fatalf("delivery %+v", d)
	}
	e := s.produced[0]
	if e.dedupKey != lifecycleInstallStalledDedupKey("site-1") || e.siteID != "site-1" || e.payload["traffic"] != "filtered" || e.payload["filter_reason"] != "automated" || e.label != "open_dashboard" {
		t.Errorf("event = %+v: the per-site key and its traffic classification", e)
	}
	for _, tc := range []struct {
		name    string
		install *database.StalledInstall
		reason  string
	}{
		{"the site has data now, or is gone", nil, SkipNoLongerTrue},
		{"added a day ago", site(deliverNow.Add(-24*time.Hour), false, nil), SkipTooEarly},
		{"added before the floor", site(deliverFloor.Add(-time.Hour), false, nil), SkipBeforeFloor},
		{"refused by the workspace's limit", site(deliverNow.Add(-72*time.Hour), true, map[string]int64{string(ingestdrops.ReasonOverHardCeiling): 3}), SkipRefused},
		{"verified, nothing stored, no drop", site(deliverNow.Add(-72*time.Hour), true, nil), SkipUnexplained},
	} {
		s := &deliverStore{install: tc.install}
		wantSkipped(t, deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleInstallStalled, SiteID: "site-1"}), s, tc.reason)
	}
	// * A message for another workspace's site, or with no site at all.
	other := &deliverStore{install: site(deliverNow.Add(-72*time.Hour), false, nil)}
	wantSkipped(t, deliver(t, other, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleInstallStalled, SiteID: "site-2"}), other, SkipNoLongerTrue)
	if _, err := DeliverLifecycleMessage(context.Background(), other, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleInstallStalled, OrganizationID: "org-1"}, deliverNow); !errors.Is(err, ErrLifecycleBadRequest) {
		t.Errorf("no site: err = %v, want ErrLifecycleBadRequest", err)
	}
}

// TestDeliverInstallFinal: the last install reminder (copy round 19) is the note's check with its own 14-day minimum and
// its own per-site key, under install-stalled's switch.
//
// MUST FAIL ON: the reminder sharing the 24-hour email's or the note's key (Iris would drop it as a duplicate), a
// reminder before day 14, a site that has data or is gone, a site the limit refused, the switch not stopping it.
func TestDeliverInstallFinal(t *testing.T) {
	site := func(created time.Time, verified bool, dropped map[string]int64) *database.StalledInstall {
		return &database.StalledInstall{SiteID: "site-1", OrganizationID: "org-1", Domain: "example.com", CreatedAt: created, Verified: verified, Dropped: dropped}
	}
	final := LifecycleMessage{Type: notifications.LifecycleInstallFinal, SiteID: "site-1"}
	s := &deliverStore{install: site(deliverNow.AddDate(0, 0, -30), false, nil)}
	if d := deliver(t, s, featurestest.New(), deliverRules(), final); !d.Produced {
		t.Fatalf("delivery %+v", d)
	}
	e := s.produced[0]
	if e.typ != notifications.LifecycleInstallFinal || e.dedupKey != "lifecycle_install_final:site-1" || e.siteID != "site-1" ||
		e.payload["domain"] != "example.com" || e.payload["traffic"] != "none" || e.payload["site_created_at"] == nil {
		t.Errorf("event = %+v: the reminder's own type and per-site key, install-stalled's payload", e)
	}
	if e.dedupKey == lifecycleInstallStalledDedupKey("site-1") || e.dedupKey == lifecycleInstallNoteDedupKey("site-1") {
		t.Error("the reminder must not share the 24-hour email's or the note's dedup key: Iris would drop it as a duplicate")
	}
	for _, tc := range []struct {
		name    string
		install *database.StalledInstall
		reason  string
	}{
		{"the site has data now, or is gone", nil, SkipNoLongerTrue},
		{"added 13 days ago", site(deliverNow.AddDate(0, 0, -13), false, nil), SkipTooEarly},
		{"two minutes short of 14 days", site(deliverNow.AddDate(0, 0, -14).Add(2*time.Minute), false, nil), SkipTooEarly},
		{"added before the floor", site(deliverFloor.Add(-time.Hour), false, nil), SkipBeforeFloor},
		{"refused by the workspace's limit", site(deliverNow.AddDate(0, 0, -30), true, map[string]int64{string(ingestdrops.ReasonOverHardCeiling): 3}), SkipRefused},
		{"verified, nothing stored, no drop", site(deliverNow.AddDate(0, 0, -30), true, nil), SkipUnexplained},
	} {
		s := &deliverStore{install: tc.install}
		wantSkipped(t, deliver(t, s, featurestest.New(), deliverRules(), final), s, tc.reason)
	}
	// * Exactly 14 days is due.
	due := &deliverStore{install: site(deliverNow.AddDate(0, 0, -14), false, nil)}
	if d := deliver(t, due, featurestest.New(), deliverRules(), final); !d.Produced {
		t.Errorf("a site added exactly 14 days ago: %+v", d)
	}
	// * Not configured: no FinalAfterDays, or no install-stalled rules at all. The note's delay does not stop it.
	rules := deliverRules()
	rules.InstallStalled.FinalAfterDays = 0
	s = &deliverStore{install: site(deliverNow.AddDate(0, 0, -30), false, nil)}
	wantSkipped(t, deliver(t, s, featurestest.New(), rules, final), s, SkipNotConfigured)
	rules = deliverRules()
	rules.InstallStalled.NoteAfterDays = 0
	if d := deliver(t, &deliverStore{install: site(deliverNow.AddDate(0, 0, -30), false, nil)}, featurestest.New(), rules, final); !d.Produced {
		t.Errorf("the note's unset delay stopped the reminder: %+v", d)
	}
	rules.InstallStalled = nil
	wantSkipped(t, deliver(t, s, featurestest.New(), rules, final), s, SkipNotConfigured)
	// * Install-stalled's switch stops the reminder; no site is a malformed message.
	flags := featurestest.New()
	flags.Set(features.LifecycleInstallStalledDisabled, true)
	s = &deliverStore{install: site(deliverNow.AddDate(0, 0, -30), false, nil)}
	wantSkipped(t, deliver(t, s, flags, deliverRules(), final), s, SkipKillSwitch)
	if _, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleInstallFinal, OrganizationID: "org-1"}, deliverNow); !errors.Is(err, ErrLifecycleBadRequest) {
		t.Errorf("no site: err = %v, want ErrLifecycleBadRequest", err)
	}
}

// TestDeliverInstallLaterReminders: the install reminders of day 30 and day 60 (copy round 22, ruled 28-11-2026) are
// install-stalled's checks, each with its own minimum and per-site key, only where nothing at all has arrived; day 30
// gives way once day 60 is due, and day 60 gives way to the inactive-workspace rule's warning.
//
// MUST FAIL ON: a reminder for a site whose visits are all filtered; both reminders to a site already past day 60; a
// key shared with day 14 or with each other; day 60 beside an inactivity warning; install-stalled's switch ignored; a
// reminder that goes before its day.
func TestDeliverInstallLaterReminders(t *testing.T) {
	now := mustTime("2026-12-20T12:00:00Z")
	rules := deliverRules()
	rules.InstallStalled.NotBefore = mustTime("2026-09-01T00:00:00Z")
	rules.InstallStalled.LiveAfterDays, rules.InstallStalled.LastAfterDays = 30, 60
	site := func(created time.Time, verified bool, dropped map[string]int64) *database.StalledInstall {
		return &database.StalledInstall{SiteID: "site-1", OrganizationID: "org-1", Domain: "example.com", CreatedAt: created, Verified: verified, Dropped: dropped}
	}
	live := LifecycleMessage{Type: notifications.LifecycleInstallLive, SiteID: "site-1", OrganizationID: "org-1"}
	last := LifecycleMessage{Type: notifications.LifecycleInstallLast, SiteID: "site-1", OrganizationID: "org-1"}
	ask := func(s *deliverStore, flags features.Flags, r LifecycleMessageRules, m LifecycleMessage) LifecycleDelivery {
		t.Helper()
		d, err := DeliverLifecycleMessage(context.Background(), s, flags, r, m, now)
		if err != nil {
			t.Fatalf("deliver %+v: %v", m, err)
		}
		return d
	}
	days := func(n int) time.Time { return now.AddDate(0, 0, -n) }

	for _, tc := range []struct {
		name string
		m    LifecycleMessage
		age  int
		typ  notifications.NotificationType
		key  string
	}{
		{"day 30 at 40 days", live, 40, notifications.LifecycleInstallLive, "lifecycle_install_live:site-1"},
		{"day 60 at 61 days", last, 61, notifications.LifecycleInstallLast, "lifecycle_install_last:site-1"},
		{"day 30 on its day", live, 30, notifications.LifecycleInstallLive, "lifecycle_install_live:site-1"},
		{"day 60 on its day", last, 60, notifications.LifecycleInstallLast, "lifecycle_install_last:site-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &deliverStore{install: site(days(tc.age), false, nil)}
			if d := ask(s, featurestest.New(), rules, tc.m); !d.Produced || len(s.produced) != 1 {
				t.Fatalf("delivery %+v produced %+v", d, s.produced)
			}
			e := s.produced[0]
			if e.typ != tc.typ || e.dedupKey != tc.key || e.siteID != "site-1" || e.payload["domain"] != "example.com" ||
				e.payload["traffic"] != "none" || e.payload["site_created_at"] == nil {
				t.Errorf("event = %+v: the reminder's own type and per-site key, install-stalled's payload", e)
			}
			for _, other := range []string{lifecycleInstallStalledDedupKey("site-1"), lifecycleInstallNoteDedupKey("site-1"),
				lifecycleInstallFinalDedupKey("site-1")} {
				if e.dedupKey == other {
					t.Errorf("the reminder shares %q: Iris would drop it as a duplicate", other)
				}
			}
			if err := notifications.ValidatePayload(e.typ, mustJSON(t, e.payload)); err != nil {
				t.Errorf("the payload does not match the shared schema: %v", err)
			}
		})
	}
	if lifecycleInstallLiveDedupKey("site-1") == lifecycleInstallLastDedupKey("site-1") {
		t.Error("day 30 and day 60 share a key: the second would be dropped")
	}

	filtered := map[string]int64{string(ingestdrops.ReasonQuarantined): 9}
	refused := map[string]int64{string(ingestdrops.ReasonOverHardCeiling): 3}
	for _, tc := range []struct {
		name    string
		m       LifecycleMessage
		install *database.StalledInstall
		reason  string
	}{
		{"day 30: the site has data now, or is gone", live, nil, SkipNoLongerTrue},
		{"day 60: the site has data now, or is gone", last, nil, SkipNoLongerTrue},
		{"day 30 at 29 days", live, site(days(29), false, nil), SkipTooEarly},
		{"day 60 at 59 days", last, site(days(59), false, nil), SkipTooEarly},
		{"day 30 past day 60: the last one goes instead", live, site(days(61), false, nil), SkipSuperseded},
		{"day 30 on day 60 itself", live, site(days(60), false, nil), SkipSuperseded},
		{"day 30: every visit filtered, the script works", live, site(days(40), true, filtered), SkipScriptWorks},
		{"day 60: every visit filtered, the script works", last, site(days(61), true, filtered), SkipScriptWorks},
		{"day 30: refused by the workspace's limit", live, site(days(40), true, refused), SkipRefused},
		{"day 60: verified, nothing stored, no drop", last, site(days(61), true, nil), SkipUnexplained},
		{"day 60: added before the floor", last, site(mustTime("2026-08-01T00:00:00Z"), false, nil), SkipBeforeFloor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &deliverStore{install: tc.install}
			wantSkipped(t, ask(s, featurestest.New(), rules, tc.m), s, tc.reason)
		})
	}

	// * Day 60 gives way to the inactivity warning (already sent here; the rule's own tests cover when it is due), as
	// * the dormant email does. Day 30 does not: a site at day 30 is still well inside the 60 quiet days a warning needs.
	s := &deliverStore{install: site(days(61), false, nil), inactivityWarned: true}
	wantSkipped(t, ask(s, featurestest.New(), rules, last), s, SkipInactivityWarning)
	s = &deliverStore{install: site(days(40), false, nil), inactivityWarned: true}
	if d := ask(s, featurestest.New(), rules, live); !d.Produced {
		t.Errorf("day 30 stood down for an inactivity warning: %+v", d)
	}

	// * Not configured: each reminder's own delay, or no install-stalled rules at all.
	noLive := deliverRules()
	noLive.InstallStalled.NotBefore, noLive.InstallStalled.LastAfterDays = rules.InstallStalled.NotBefore, 60
	s = &deliverStore{install: site(days(40), false, nil)}
	wantSkipped(t, ask(s, featurestest.New(), noLive, live), s, SkipNotConfigured)
	noLast := deliverRules()
	noLast.InstallStalled.NotBefore, noLast.InstallStalled.LiveAfterDays = rules.InstallStalled.NotBefore, 30
	s = &deliverStore{install: site(days(61), false, nil)}
	wantSkipped(t, ask(s, featurestest.New(), noLast, last), s, SkipNotConfigured)
	// * With day 60 unset, day 30 never gives way to it.
	s = &deliverStore{install: site(days(61), false, nil)}
	if d := ask(s, featurestest.New(), noLast, live); !d.Produced {
		t.Errorf("day 30 gave way to a day 60 that is not configured: %+v", d)
	}
	none := deliverRules()
	none.InstallStalled = nil
	s = &deliverStore{install: site(days(61), false, nil)}
	wantSkipped(t, ask(s, featurestest.New(), none, last), s, SkipNotConfigured)

	// * Install-stalled's switch stops both; no site is a malformed message.
	flags := featurestest.New()
	flags.Set(features.LifecycleInstallStalledDisabled, true)
	for _, m := range []LifecycleMessage{live, last} {
		s = &deliverStore{install: site(days(61), false, nil)}
		wantSkipped(t, ask(s, flags, rules, m), s, SkipKillSwitch)
		bad := m
		bad.SiteID = ""
		if _, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), rules, bad, now); !errors.Is(err, ErrLifecycleBadRequest) {
			t.Errorf("%s with no site: err = %v, want ErrLifecycleBadRequest", m.Type, err)
		}
	}
}

// TestDeliverInstallNote: the day-7 note is install-stalled's check with its own 7-day minimum and its own
// per-site key, under install-stalled's switch.
func TestDeliverInstallNote(t *testing.T) {
	site := func(created time.Time, verified bool, dropped map[string]int64) *database.StalledInstall {
		return &database.StalledInstall{SiteID: "site-1", OrganizationID: "org-1", Domain: "example.com", CreatedAt: created, Verified: verified, Dropped: dropped}
	}
	note := LifecycleMessage{Type: notifications.LifecycleInstallNote, SiteID: "site-1"}
	s := &deliverStore{install: site(deliverNow.AddDate(0, 0, -8), false, nil)}
	if d := deliver(t, s, featurestest.New(), deliverRules(), note); !d.Produced {
		t.Fatalf("delivery %+v", d)
	}
	e := s.produced[0]
	if e.typ != notifications.LifecycleInstallNote || e.dedupKey != "lifecycle_install_note:site-1" || e.siteID != "site-1" ||
		e.payload["domain"] != "example.com" || e.payload["traffic"] != "none" || e.payload["site_created_at"] != "2026-10-28T12:00:00Z" {
		t.Errorf("event = %+v: the note's own type and per-site key, install-stalled's payload", e)
	}
	if e.dedupKey == lifecycleInstallStalledDedupKey("site-1") {
		t.Error("the note must not share the 48-hour email's dedup key: Iris would drop it as a duplicate")
	}
	for _, tc := range []struct {
		name    string
		install *database.StalledInstall
		reason  string
	}{
		{"the site has data now, or is gone", nil, SkipNoLongerTrue},
		{"added 6 days ago", site(deliverNow.AddDate(0, 0, -6), false, nil), SkipTooEarly},
		{"two minutes short of 7 days", site(deliverNow.AddDate(0, 0, -7).Add(2*time.Minute), false, nil), SkipTooEarly},
		{"added before the floor", site(deliverFloor.Add(-time.Hour), false, nil), SkipBeforeFloor},
		{"refused by the workspace's limit", site(deliverNow.AddDate(0, 0, -8), true, map[string]int64{string(ingestdrops.ReasonOverHardCeiling): 3}), SkipRefused},
		{"verified, nothing stored, no drop", site(deliverNow.AddDate(0, 0, -8), true, nil), SkipUnexplained},
	} {
		s := &deliverStore{install: tc.install}
		wantSkipped(t, deliver(t, s, featurestest.New(), deliverRules(), note), s, tc.reason)
	}
	// * Exactly 7 days is due.
	due := &deliverStore{install: site(deliverNow.AddDate(0, 0, -7), false, nil)}
	if d := deliver(t, due, featurestest.New(), deliverRules(), note); !d.Produced {
		t.Errorf("a site added exactly 7 days ago: %+v", d)
	}
	// * Not configured: no NoteAfterDays, or no install-stalled rules at all.
	rules := deliverRules()
	rules.InstallStalled.NoteAfterDays = 0
	s = &deliverStore{install: site(deliverNow.AddDate(0, 0, -8), false, nil)}
	wantSkipped(t, deliver(t, s, featurestest.New(), rules, note), s, SkipNotConfigured)
	rules.InstallStalled = nil
	wantSkipped(t, deliver(t, s, featurestest.New(), rules, note), s, SkipNotConfigured)
	// * Install-stalled's switch stops the note; no site is a malformed message.
	flags := featurestest.New()
	flags.Set(features.LifecycleInstallStalledDisabled, true)
	s = &deliverStore{install: site(deliverNow.AddDate(0, 0, -8), false, nil)}
	wantSkipped(t, deliver(t, s, flags, deliverRules(), note), s, SkipKillSwitch)
	if _, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleInstallNote, OrganizationID: "org-1"}, deliverNow); !errors.Is(err, ErrLifecycleBadRequest) {
		t.Errorf("no site: err = %v, want ErrLifecycleBadRequest", err)
	}
}

func TestDeliverDormant(t *testing.T) {
	s := &deliverStore{dormancy: &database.DormantOrg{OrganizationID: "org-1", LastEventAt: deliverNow.AddDate(0, 0, -31)}}
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleDormant}); !d.Produced {
		t.Fatalf("delivery %+v", d)
	}
	e := s.produced[0]
	if e.dedupKey != lifecycleDormantDedupKey("org-1", 30) || e.payload["window_days"] != float64(30) || e.siteID != "" {
		t.Errorf("event = %+v: the (workspace, window) key, no site", e)
	}
	for _, tc := range []struct {
		name   string
		d      *database.DormantOrg
		reason string
	}{
		{"never had data", nil, SkipNoLongerTrue},
		{"quiet for ten days", &database.DormantOrg{OrganizationID: "org-1", LastEventAt: deliverNow.AddDate(0, 0, -10)}, SkipTooEarly},
		{"quiet since before the floor", &database.DormantOrg{OrganizationID: "org-1", LastEventAt: deliverFloor.Add(-time.Hour)}, SkipBeforeFloor},
	} {
		s := &deliverStore{dormancy: tc.d}
		wantSkipped(t, deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleDormant}), s, tc.reason)
	}
}

// 🔴 TestDeliverMinimumDelaysKeepTheBoundaryOnTime: a journey wakes at the feed's whole-second copy of a time plus
// the delay, up to a second short of the minimum these checks read in microseconds, and a skipped message is
// never asked again (05-11-2026: two live install runs were due 0.893 s and 0.649 s early). Within
// lifecycleBoundarySlack of every minimum the message is on time; further out it is still too early.
func TestDeliverMinimumDelaysKeepTheBoundaryOnTime(t *testing.T) {
	owners := func(joined time.Time) *deliverStore {
		return &deliverStore{owners: []database.SiteLessOrg{{OrganizationID: "org-1", OwnerUserID: "user-1", OwnerJoinedAt: joined}}}
	}
	site := func(created time.Time) *deliverStore {
		return &deliverStore{install: &database.StalledInstall{SiteID: "site-1", OrganizationID: "org-1", Domain: "example.com", CreatedAt: created}}
	}
	quiet := func(last time.Time) *deliverStore {
		return &deliverStore{dormancy: &database.DormantOrg{OrganizationID: "org-1", LastEventAt: last}}
	}
	for _, tc := range []struct {
		name  string
		store func(time.Time) *deliverStore
		msg   LifecycleMessage
		due   time.Time // the minimum: the moment the rule first allows the message
	}{
		{"nudge 1", owners, LifecycleMessage{Type: notifications.LifecycleNoSite, Step: 1}, deliverNow.AddDate(0, 0, -3)},
		{"nudge 2", owners, LifecycleMessage{Type: notifications.LifecycleNoSite, Step: 2}, deliverNow.AddDate(0, 0, -10)},
		{"install stalled", site, LifecycleMessage{Type: notifications.LifecycleInstallStalled, SiteID: "site-1"}, deliverNow.Add(-48 * time.Hour)},
		{"install note", site, LifecycleMessage{Type: notifications.LifecycleInstallNote, SiteID: "site-1"}, deliverNow.AddDate(0, 0, -7)},
		{"install final", site, LifecycleMessage{Type: notifications.LifecycleInstallFinal, SiteID: "site-1"}, deliverNow.AddDate(0, 0, -14)},
		{"dormant", quiet, LifecycleMessage{Type: notifications.LifecycleDormant}, deliverNow.AddDate(0, 0, -30)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// * The fact is 893 ms younger than the minimum: the journey's whole-second copy put its wake there.
			s := tc.store(tc.due.Add(893 * time.Millisecond))
			if d := deliver(t, s, featurestest.New(), deliverRules(), tc.msg); !d.Produced {
				t.Errorf("893 ms short of the minimum: %+v, want produced", d)
			}
			s = tc.store(tc.due.Add(2 * time.Minute))
			wantSkipped(t, deliver(t, s, featurestest.New(), deliverRules(), tc.msg), s, SkipTooEarly)
		})
	}
	// * A nudge on time by the slack says its full number of days, never one fewer.
	s := owners(deliverNow.AddDate(0, 0, -10).Add(500 * time.Millisecond))
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleNoSite, Step: 2}); !d.Produced || s.produced[0].payload["days_since_created"] != float64(10) {
		t.Errorf("nudge 2 half a second short: %+v %+v, want produced saying 10 days", d, s.produced)
	}
}

// 🔴 The kill switches stop the message path: the umbrella over customer email and the type's own switch, and
// before the rules load. Nothing is read or produced.
func TestDeliverStopsForTheKillSwitches(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*featurestest.Fake)
	}{
		{"umbrella", func(f *featurestest.Fake) { f.Set(features.CustomerEmailDisabled, true) }},
		{"own switch", func(f *featurestest.Fake) { f.Set(features.LifecycleFirstDataDisabled, true) }},
		{"rules not loaded", func(f *featurestest.Fake) { f.SetReady(false) }},
	} {
		flags := featurestest.New()
		tc.set(flags)
		s := &deliverStore{missing: true} // * a read would return an error: the switch must come first
		d, err := DeliverLifecycleMessage(context.Background(), s, flags, deliverRules(), LifecycleMessage{Type: notifications.LifecycleFirstData, OrganizationID: "org-1"}, deliverNow)
		if err != nil || d.Skipped != SkipKillSwitch || len(s.produced) != 0 {
			t.Errorf("%s: delivery %+v err %v", tc.name, d, err)
		}
	}
	// * Another type's switch does not stop this one.
	flags := featurestest.New()
	flags.Set(features.LifecycleDormantDisabled, true)
	s := &deliverStore{firstData: &database.OrgFirstData{OrganizationID: "org-1", SiteID: "site-1", FirstEventAt: deliverNow.Add(-time.Hour)}}
	if d := deliver(t, s, flags, deliverRules(), LifecycleMessage{Type: notifications.LifecycleFirstData}); !d.Produced {
		t.Errorf("dormant's switch stopped first data: %+v", d)
	}
}

// 🔴 Each type stops for its own switch (the day-7 note for install-stalled's) and for no other type's: a swapped
// constant in lifecycleSwitchFor would let a stopped email through or stop the wrong one. This is the per-type pin
// the hourly jobs' kill-switch tests held for their own ticks, now on the message path.
func TestDeliverEachTypeStopsForItsOwnSwitchAlone(t *testing.T) {
	switches := []string{
		features.LifecycleNudgeDisabled, features.LifecycleFirstDataDisabled,
		features.LifecycleInstallStalledDisabled, features.LifecycleDormantDisabled,
		features.LifecycleWelcomeDisabled,
	}
	for _, tc := range []struct {
		name string
		msg  LifecycleMessage
		own  string
	}{
		{"nudge", LifecycleMessage{Type: notifications.LifecycleNoSite, Step: 1}, features.LifecycleNudgeDisabled},
		{"first data", LifecycleMessage{Type: notifications.LifecycleFirstData}, features.LifecycleFirstDataDisabled},
		{"install stalled", LifecycleMessage{Type: notifications.LifecycleInstallStalled, SiteID: "site-1"}, features.LifecycleInstallStalledDisabled},
		{"install note", LifecycleMessage{Type: notifications.LifecycleInstallNote, SiteID: "site-1"}, features.LifecycleInstallStalledDisabled},
		{"install final", LifecycleMessage{Type: notifications.LifecycleInstallFinal, SiteID: "site-1"}, features.LifecycleInstallStalledDisabled},
		{"dormant", LifecycleMessage{Type: notifications.LifecycleDormant}, features.LifecycleDormantDisabled},
		{"welcome note", LifecycleMessage{Type: notifications.LifecycleWelcomeNote}, features.LifecycleWelcomeDisabled},
	} {
		for _, engaged := range switches {
			t.Run(tc.name+"/"+engaged, func(t *testing.T) {
				flags := featurestest.New()
				flags.Set(engaged, true)
				m := tc.msg
				m.OrganizationID = "org-1"
				s := &deliverStore{missing: true} // * a read returns an error: a stopped message must not get that far
				d, err := DeliverLifecycleMessage(context.Background(), s, flags, deliverRules(), m, deliverNow)
				stopped := err == nil && d.Skipped == SkipKillSwitch
				if want := engaged == tc.own; stopped != want {
					t.Errorf("with %s engaged: stopped = %v (delivery %+v, err %v), want %v", engaged, stopped, d, err, want)
				}
			})
		}
	}
}

func TestDeliverRefusesWhatIsNotALifecycleMessage(t *testing.T) {
	s := &deliverStore{}
	for _, m := range []LifecycleMessage{
		{Type: notifications.NotificationType("billing_payment_failed"), OrganizationID: "org-1"},
		{Type: notifications.LifecycleNoSite, OrganizationID: "org-1", Step: 3},
	} {
		if _, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), deliverRules(), m, deliverNow); !errors.Is(err, ErrLifecycleBadRequest) {
			t.Errorf("%+v: err = %v, want ErrLifecycleBadRequest", m, err)
		}
	}
	gone := &deliverStore{missing: true}
	if _, err := DeliverLifecycleMessage(context.Background(), gone, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleDormant, OrganizationID: "org-x"}, deliverNow); !errors.Is(err, database.ErrNoSuchWorkspace) {
		t.Errorf("unknown workspace: err = %v", err)
	}
	if len(s.produced)+len(gone.produced) != 0 {
		t.Error("a refused message produced")
	}
}

// TestDeliverInstallLastNamesTheTeamDeletionDay: day 60 carries the day the inactive-workspace rule deletes the team if
// nobody signs in (inactive_deletion_on, ruling R158, W2 b), read from the same view of the rule that makes it
// stand down for a warning: only for a team the rule runs on, does not warn yet, does not exempt, and whose sites never
// received data. The day is the rule's own (90 days after the newest sign-in or join, as a UTC day) and never enters the
// dedup key; day 30 never carries it.
//
// MUST FAIL ON: no day for a team on its way; a day for a team with data, a paid plan, the demo, or while the rule is
// paused; a day computed from an older sign-in; a day in another form or in the dedup key; day 30 carrying it; day 60
// produced beside a warning.
func TestDeliverInstallLastNamesTheTeamDeletionDay(t *testing.T) {
	now := mustTime("2026-12-20T12:00:00Z")
	rules := deliverRules()
	rules.InstallStalled.NotBefore = mustTime("2026-09-01T00:00:00Z")
	rules.InstallStalled.LiveAfterDays, rules.InstallStalled.LastAfterDays = 30, 60
	at := func(s string) *time.Time { v := mustTime(s); return &v }
	site := &database.StalledInstall{SiteID: "site-1", OrganizationID: "org-1", Domain: "example.com", CreatedAt: now.AddDate(0, 0, -61)}
	last := LifecycleMessage{Type: notifications.LifecycleInstallLast, SiteID: "site-1", OrganizationID: "org-1"}
	live := LifecycleMessage{Type: notifications.LifecycleInstallLive, SiteID: "site-1", OrganizationID: "org-1"}
	// * A team on its way: two members, the last sign-in 20 days ago, its sites never received data.
	row := func(mod func(*database.InactivityRow)) *database.InactivityRow {
		r := &database.InactivityRow{OrganizationID: "org-1", CreatedAt: mustTime("2026-09-01T00:00:00Z"), Members: 2,
			LastActiveAt: at("2026-11-30T12:00:00Z"), LastJoinedAt: at("2026-09-01T00:00:00Z")}
		if mod != nil {
			mod(r)
		}
		return r
	}
	paused := featurestest.New()
	paused.Set(features.InactiveDeletionDisabled, true)

	for _, tc := range []struct {
		name  string
		m     LifecycleMessage
		row   *database.InactivityRow
		flags features.Flags
		want  string // "" when the payload must not carry the field
	}{
		{"on its way: signed in 20 days ago, no data ever", last, row(nil), featurestest.New(), "2027-02-28"},
		{"somebody signed in yesterday: the day moves later", last, row(func(r *database.InactivityRow) {
			r.LastActiveAt = at("2026-12-19T08:00:00Z")
		}), featurestest.New(), "2027-03-19"},
		{"a member joined after the last sign-in", last, row(func(r *database.InactivityRow) {
			r.LastJoinedAt = at("2026-12-15T10:00:00Z")
		}), featurestest.New(), "2027-03-15"},
		{"another site of the team received data 50 days ago", last, row(func(r *database.InactivityRow) {
			r.LastEventAt = at("2026-10-31T12:00:00Z")
		}), featurestest.New(), ""},
		{"another site of the team received data an hour ago", last, row(func(r *database.InactivityRow) {
			r.LastEventAt = at("2026-12-20T11:00:00Z")
		}), featurestest.New(), ""},
		{"a paid plan", last, row(func(r *database.InactivityRow) { r.Paying = true }), featurestest.New(), ""},
		{"the demo site", last, row(func(r *database.InactivityRow) { r.HasDemo = true }), featurestest.New(), ""},
		{"the rule paused: it deletes nobody, so no day", last, row(nil), paused, ""},
		{"the rule has no row for the team", last, nil, featurestest.New(), ""},
		{"day 30 never carries it", live, row(nil), featurestest.New(), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &deliverStore{install: site, inactivityRow: tc.row}
			if tc.m.Type == notifications.LifecycleInstallLive {
				s.install = &database.StalledInstall{SiteID: "site-1", OrganizationID: "org-1", Domain: "example.com",
					CreatedAt: now.AddDate(0, 0, -40)}
			}
			d, err := DeliverLifecycleMessage(context.Background(), s, tc.flags, rules, tc.m, now)
			if err != nil {
				t.Fatal(err)
			}
			if !d.Produced || len(s.produced) != 1 {
				t.Fatalf("delivery %+v produced %+v", d, s.produced)
			}
			e := s.produced[0]
			got, has := e.payload["inactive_deletion_on"]
			switch {
			case tc.want == "" && has:
				t.Errorf("the payload names %v, want no day", got)
			case tc.want != "" && got != tc.want:
				t.Errorf("inactive_deletion_on = %v, want %q", got, tc.want)
			}
			// * One email per site, ever: the day never enters the key.
			if want := "lifecycle_install_last:site-1"; tc.m.Type == notifications.LifecycleInstallLast && e.dedupKey != want {
				t.Errorf("dedup key %q, want %q", e.dedupKey, want)
			}
			if err := notifications.ValidatePayload(e.typ, mustJSON(t, e.payload)); err != nil {
				t.Errorf("the payload does not match the shared schema: %v", err)
			}
		})
	}

	// * The team already warned, or quiet 60 days with the rule running: the warning goes, and day 60 stands down.
	for name, s := range map[string]*deliverStore{
		"already warned": {install: site, inactivityRow: row(nil), inactivityWarned: true},
		"quiet 60 days": {install: site, inactivityRow: row(func(r *database.InactivityRow) {
			r.LastActiveAt = at("2026-10-20T12:00:00Z")
		})},
	} {
		t.Run(name, func(t *testing.T) {
			d, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), rules, last, now)
			if err != nil {
				t.Fatal(err)
			}
			wantSkipped(t, d, s, SkipInactivityWarning)
		})
	}
}
