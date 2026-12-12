package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/detect"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// Changing a site's address until its first visit (POST /api/v1/sites/:id/address/lookup and
// PUT /api/v1/sites/:id/address). The database is a stand-in here (its own statements are tested against Postgres:
// internal/database/site_address_change_test.go); the look runs through the real code with the public route's
// stand-ins, as in the app's look-up tests.

const (
	saSite       = "0a000000-0000-4000-8000-000000000001" // no first visit, registered as old.com
	saWWWSite    = "0a000000-0000-4000-8000-000000000002" // no first visit, registered as www.keep.com
	saLiveSite   = "0a000000-0000-4000-8000-000000000003" // has its first visit
	saBinnedSite = "0a000000-0000-4000-8000-000000000004" // waits to be deleted
	saOtherSite  = "0a000000-0000-4000-8000-000000000005" // another site of the team, at mine.com
	saTheirSite  = "0a000000-0000-4000-8000-000000000006" // another team's site
	saDemoSite   = "0a000000-0000-4000-8000-000000000007" // the demo, no first visit
)

type saAudit struct {
	org, action, resource string
	actor                 *string
	payload               map[string]string
}

// saStore stands in for the database.
type saStore struct {
	sites    map[string]*database.Site
	held     map[string]slaHeld
	attached map[string][]string
	counted  map[string]bool // ingest has accepted an event for the site, whatever its row says
	scoped   map[string]bool
	grants   map[string]map[string]bool

	asked   []string
	changes []string // "<site id> <host>" for every change that was made
	audits  []saAudit

	readErr   error // the verdict's readings fail
	changeErr error // the change fails
	// between is what arrives between the verdict and the change: "visit" (a first visit stamped on the row),
	// "counted" (a visit ingest accepted, the row still unstamped), "connection" (a CDN connection), "deleted" (the
	// site is put in the bin), "same" (another change to this very address was made first) and "nothing" (it is not
	// made and nothing explains it), after each of which the change is not made; and "moved" (another change, to
	// between.com, was made first), after which it is made, from that address.
	between string
	// takenBetween, when set, is who takes the asked address between the verdict and the change: the table's own
	// rule then refuses the statement (database.ErrSiteAddressTaken), and the holder is there to be read again.
	takenBetween *slaHeld
	auditErr     error
	// whileChanging runs when the change has been handed to the database and before it is made: a test uses it for
	// what happens in that moment (the client goes away).
	whileChanging func()
}

func (s *saStore) GetSiteByID(_ context.Context, id string) (*database.Site, error) {
	site, ok := s.sites[id]
	if !ok {
		return nil, nil
	}
	c := *site
	return &c, nil
}

func (s *saStore) IsSiteScoped(_ context.Context, roleID string) (bool, error) {
	if s.readErr != nil {
		return false, s.readErr
	}
	return s.scoped[roleID], nil
}

func (s *saStore) HasSiteGrant(_ context.Context, roleID, siteID string) (bool, error) {
	if s.readErr != nil {
		return false, s.readErr
	}
	return s.grants[roleID][siteID], nil
}

func (s *saStore) SiteAddressHolder(_ context.Context, host, orgID, exceptSiteID string) (database.AddressHolder, string, error) {
	s.asked = append(s.asked, "holder")
	if s.readErr != nil {
		return database.AddressFree, "", s.readErr
	}
	// An address and its "www." twin are one address, as the real reading has it.
	for _, name := range []string{host, "www." + host, strings.TrimPrefix(host, "www.")} {
		h, ok := s.held[name]
		if !ok || h.siteID == exceptSiteID {
			continue
		}
		switch {
		case h.team == orgID && !h.pending:
			return database.AddressYours, h.siteID, nil
		case h.team == orgID:
			return database.AddressPendingYours, "", nil
		}
		return database.AddressTaken, "", nil
	}
	return database.AddressFree, "", nil
}

func (s *saStore) SiteHasCountedVisits(_ context.Context, siteID string) (bool, error) {
	s.asked = append(s.asked, "counted")
	if s.readErr != nil {
		return false, s.readErr
	}
	return s.counted[siteID], nil
}

func (s *saStore) SiteAddressAttachments(_ context.Context, siteID string) ([]string, error) {
	s.asked = append(s.asked, "attached")
	if s.readErr != nil {
		return nil, s.readErr
	}
	return s.attached[siteID], nil
}

func (s *saStore) ChangeSiteAddress(ctx context.Context, siteID, host string) (string, bool, error) {
	if s.changeErr != nil {
		return "", false, s.changeErr
	}
	if s.whileChanging != nil {
		s.whileChanging()
	}
	// As the database: a statement whose context has ended is not made.
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	site := s.sites[siteID]
	if site == nil {
		return "", false, nil
	}
	if s.takenBetween != nil {
		s.held[host] = *s.takenBetween
		return "", false, database.ErrSiteAddressTaken
	}
	move := func(to string) {
		delete(s.held, site.Domain)
		site.Domain = to
		s.held[to] = slaHeld{team: *site.OrganizationID, siteID: siteID}
	}
	now := time.Now()
	switch s.between {
	case "visit":
		site.FirstEventAt = &now
	case "counted":
		s.counted[siteID] = true
	case "connection":
		s.attached[siteID] = []string{database.AttachedCDN}
	case "deleted":
		site.DeletedAt = &now
	case "same":
		move(host)
	case "moved":
		move("between.com")
	case "nothing":
		return "", false, nil
	}
	// As the real change reads the row under its lock: the address it has by now, and whether it still qualifies.
	if site.Domain == host || site.FirstEventAt != nil || site.DeletedAt != nil || site.IsDemo || s.counted[siteID] || len(s.attached[siteID]) > 0 {
		return "", false, nil
	}
	from := site.Domain
	move(host)
	s.changes = append(s.changes, siteID+" "+host)
	return from, true, nil
}

// saFailDel makes every Redis DEL fail and nothing else: the day's count is a script and still works, so a change
// reaches the step that clears the install check's kept result.
type saFailDel struct{}

func (saFailDel) DialHook(next redis.DialHook) redis.DialHook { return next }

func (saFailDel) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if strings.EqualFold(cmd.Name(), "del") {
			err := errors.New("redis: the delete is away")
			cmd.SetErr(err)
			return err
		}
		return next(ctx, cmd)
	}
}

func (saFailDel) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// saRedisHook runs on() before every Redis command whose name is in names, and then lets the command go on: a test
// uses it for what happens at that very moment (the client goes away, or the command stalls until its time is up).
type saRedisHook struct {
	names []string
	on    func(ctx context.Context) error
}

func (saRedisHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h saRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		for _, name := range h.names {
			if strings.EqualFold(cmd.Name(), name) {
				if err := h.on(ctx); err != nil {
					cmd.SetErr(err)
					return err
				}
			}
		}
		return next(ctx, cmd)
	}
}

func (saRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (s *saStore) InsertAuditLog(ctx context.Context, orgID string, actorID *string, _ *string, action, resourceType string, payload interface{}) error {
	if s.auditErr != nil {
		return s.auditErr
	}
	// As the database: a row whose context has ended is not written.
	if err := ctx.Err(); err != nil {
		return err
	}
	p, _ := payload.(map[string]string)
	s.audits = append(s.audits, saAudit{org: orgID, action: action, resource: resourceType, actor: actorID, payload: p})
	return nil
}

type saEnv struct {
	r      *gin.Engine
	mr     *miniredis.Miniredis
	rdb    *redis.Client
	looker *slLooker
	flags  *featurestest.Fake
	store  *saStore
	// pictures asks for a site's picture after a change, into asked (site_picture_trigger_test.go), in the request's own hand.
	pictures *SitePictureTrigger
	asked    *spSweep
	// who is asking, and with which role; a test may change them between requests.
	person, team, role string
}

func newSAEnv(t *testing.T) *saEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	mine, theirs := slaTeam, slaOtherTeam
	visited := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	binned := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	env := &saEnv{
		r: gin.New(), mr: mr, rdb: redis.NewClient(&redis.Options{Addr: mr.Addr()}), flags: featurestest.New(),
		person: slaPerson, team: slaTeam, role: slaRole,
		looker: &slLooker{sites: map[string]*detect.Site{
			"new.com":  {FinalHost: "new.com", Status: 200, Name: "New", Framework: "wordpress"},
			"keep.com": {FinalHost: "keep.com", Status: 200, Name: "Keep"},
		}},
		store: &saStore{
			sites: map[string]*database.Site{
				saSite:       {ID: saSite, OrganizationID: &mine, Domain: "old.com"},
				saWWWSite:    {ID: saWWWSite, OrganizationID: &mine, Domain: "www.keep.com"},
				saLiveSite:   {ID: saLiveSite, OrganizationID: &mine, Domain: "live.com", FirstEventAt: &visited},
				saBinnedSite: {ID: saBinnedSite, OrganizationID: &mine, Domain: "binned.com", DeletedAt: &binned},
				saOtherSite:  {ID: saOtherSite, OrganizationID: &mine, Domain: "mine.com"},
				saTheirSite:  {ID: saTheirSite, OrganizationID: &theirs, Domain: "theirs.com"},
				saDemoSite:   {ID: saDemoSite, OrganizationID: &mine, Domain: "demo.pulse.example", IsDemo: true},
			},
			held: map[string]slaHeld{
				"old.com":      {team: mine, siteID: saSite},
				"www.keep.com": {team: mine, siteID: saWWWSite},
				"live.com":     {team: mine, siteID: saLiveSite},
				"binned.com":   {team: mine, siteID: saBinnedSite, pending: true},
				"mine.com":     {team: mine, siteID: saOtherSite},
				"theirs.com":   {team: theirs, siteID: saTheirSite},
				"theirbin.com": {team: theirs, siteID: "0a000000-0000-4000-8000-0000000000ff", pending: true},
			},
			attached: map[string][]string{}, counted: map[string]bool{}, scoped: map[string]bool{}, grants: map[string]map[string]bool{},
		},
	}
	resolver := ssResolver{"new.com": {"93.184.215.14"}, "keep.com": {"93.184.215.15"}, "down.com": {"1.1.1.1"}, "www.down.com": {"1.1.1.1"}}
	env.asked = &spSweep{}
	env.pictures = spTrigger(env.asked, env.rdb)
	env.r.Use(func(c *gin.Context) {
		if env.person != "" {
			c.Set("userID", env.person)
		}
		if env.team != "" {
			c.Set("organizationID", env.team)
		}
		if env.role != "" {
			c.Set("roleID", env.role)
		}
		c.Next()
	})
	env.r.POST("/api/v1/sites/:id/address/lookup", SiteAddressLookupHandler(env.store, env.flags, env.rdb, env.looker, resolver))
	env.r.PUT("/api/v1/sites/:id/address", ChangeSiteAddressHandler(env.store, env.rdb, env.pictures))
	return env
}

// send asks one of the two routes and returns the status, the answer and the raw body.
func (e *saEnv) send(t *testing.T, method, siteID, body string) (int, SiteAddressAnswer, string) {
	t.Helper()
	path := "/api/v1/sites/" + siteID + "/address"
	if method == http.MethodPost {
		path += "/lookup"
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	e.r.ServeHTTP(w, req)
	var ans SiteAddressAnswer
	_ = json.Unmarshal(w.Body.Bytes(), &ans)
	return w.Code, ans, strings.TrimSpace(w.Body.String())
}

func saBody(site string) string {
	b, _ := json.Marshal(map[string]string{"site": site})
	return string(b)
}

func (e *saEnv) look(t *testing.T, siteID, typed string) (SiteAddressAnswer, string) {
	t.Helper()
	code, ans, raw := e.send(t, http.MethodPost, siteID, saBody(typed))
	if code != http.StatusOK {
		t.Fatalf("look-up for %s -> %q: code %d (%s), want 200", siteID, typed, code, raw)
	}
	return ans, raw
}

// The verdict, one table: each value of `change`, and the first reason of the order when several hold.
func TestSiteAddress_TheVerdictAndItsOrder(t *testing.T) {
	cases := []struct {
		name   string
		siteID string
		typed  string
		setup  func(*saEnv)
		want   string // the look-up's whole answer
	}{
		{"no address a site can have", saSite, "nodot", nil, `{"change":"invalid"}`},
		{"a name that never reaches the public internet", saSite, "printer.local", nil, `{"change":"invalid"}`},
		{"its own address, however it is typed", saSite, "https://WWW.Old.com/shop?x=1", nil, `{"host":"old.com","change":"same"}`},
		{"a site with its first visit", saLiveSite, "new.com", nil, `{"host":"new.com","change":"locked"}`},
		{"the demo", saDemoSite, "new.com", nil, `{"host":"new.com","change":"locked"}`},
		{"a site whose row shows no first visit, with visits counted all the same", saSite, "new.com", func(e *saEnv) {
			e.store.counted[saSite] = true
		}, `{"host":"new.com","change":"locked"}`},
		{"something is attached", saSite, "new.com", func(e *saEnv) {
			e.store.attached[saSite] = []string{database.AttachedSearchConsole, database.AttachedImport}
		}, `{"host":"new.com","change":"attached","attached":["search_console","import"]}`},
		{"the team's other site has it", saSite, "mine.com", nil, `{"host":"mine.com","change":"yours","site_id":"` + saOtherSite + `"}`},
		{"the team's other site has it, typed with www.", saSite, "www.mine.com", nil, `{"host":"mine.com","change":"yours","site_id":"` + saOtherSite + `"}`},
		{"the team's site that waits to be deleted has it", saSite, "binned.com", nil, `{"host":"binned.com","change":"pending_deletion"}`},
		{"another team's site has it", saSite, "theirs.com", nil, `{"host":"theirs.com","change":"taken"}`},
		{"another team's site that waits to be deleted has it", saSite, "theirbin.com", nil, `{"host":"theirbin.com","change":"taken"}`},
		{"a site registered with www. may take its bare address: itself is left out", saWWWSite, "www.keep.com", nil,
			`{"host":"keep.com","change":"ok","look":{"status":"found","name":"Keep"}}`},
		{"a free address", saSite, "new.com", nil,
			`{"host":"new.com","change":"ok","look":{"status":"found","name":"New","platform":{"id":"wordpress","name":"WordPress"}}}`},
		// The order when several hold.
		{"same comes before locked", saLiveSite, "live.com", nil, `{"host":"live.com","change":"same"}`},
		{"locked comes before attached and taken", saLiveSite, "theirs.com", func(e *saEnv) {
			e.store.attached[saLiveSite] = []string{database.AttachedCDN}
		}, `{"host":"theirs.com","change":"locked"}`},
		{"counted visits lock before attached and taken", saSite, "theirs.com", func(e *saEnv) {
			e.store.counted[saSite] = true
			e.store.attached[saSite] = []string{database.AttachedCDN}
		}, `{"host":"theirs.com","change":"locked"}`},
		{"attached comes before yours and taken", saSite, "mine.com", func(e *saEnv) {
			e.store.attached[saSite] = []string{database.AttachedBing}
		}, `{"host":"mine.com","change":"attached","attached":["bing"]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newSAEnv(t)
			if tc.setup != nil {
				tc.setup(env)
			}
			_, raw := env.look(t, tc.siteID, tc.typed)
			if raw != tc.want {
				t.Errorf("look-up answered\n  %s\nwant\n  %s", raw, tc.want)
			}
			// The change route gives the same verdict: 200 with it for ok, 409 with it as the code otherwise.
			env2 := newSAEnv(t)
			if tc.setup != nil {
				tc.setup(env2)
			}
			code, ans, raw2 := env2.send(t, http.MethodPut, tc.siteID, saBody(tc.typed))
			var want SiteAddressAnswer
			_ = json.Unmarshal([]byte(tc.want), &want)
			wantCode := http.StatusConflict
			if want.Change == "ok" {
				wantCode = http.StatusOK
			}
			if code != wantCode || ans.Change != want.Change || ans.Host != want.Host || ans.SiteID != want.SiteID ||
				strings.Join(ans.Attached, ",") != strings.Join(want.Attached, ",") || ans.Look != nil {
				t.Errorf("the change answered %d %s; want %d with the verdict %q and its fields, and no look", code, raw2, wantCode, want.Change)
			}
			if want.Change != "ok" && !strings.Contains(raw2, `"code":"`+want.Change+`"`) {
				t.Errorf("the refusal %s does not carry the verdict as its code", raw2)
			}
		})
	}
}

// The look-up changes nothing, and looks at the new address only when the change would be made.
func TestSiteAddress_TheLookupChangesNothingAndLooksOnlyForOk(t *testing.T) {
	env := newSAEnv(t)
	env.store.attached[saWWWSite] = []string{database.AttachedCDN}
	for _, q := range [][2]string{
		{saSite, "nodot"}, {saSite, "old.com"}, {saLiveSite, "new.com"}, {saWWWSite, "new.com"},
		{saSite, "mine.com"}, {saSite, "binned.com"}, {saSite, "theirs.com"},
	} {
		ans, raw := env.look(t, q[0], q[1])
		if ans.Look != nil || ans.Change == "ok" {
			t.Errorf("%s -> %s: %s; want a verdict other than ok and no look", q[0], q[1], raw)
		}
	}
	if got := env.looker.asked(); len(got) != 0 {
		t.Errorf("the looker was asked %v for changes that would not be made", got)
	}
	ans, _ := env.look(t, saSite, "new.com")
	if ans.Change != "ok" || ans.Look == nil || ans.Look.Status != "found" {
		t.Errorf("a free address: %+v look %+v; want ok and found", ans, ans.Look)
	}
	// A site that gives no answer can still be chosen: the look says so, and the verdict stays ok.
	ans, _ = env.look(t, saSite, "down.com")
	if ans.Change != "ok" || ans.Look == nil || ans.Look.Status != "unreachable" {
		t.Errorf("an address that gives no answer: %+v look %+v; want ok and unreachable", ans, ans.Look)
	}
	// The kill switch pauses the look, never the verdict.
	env.flags.Set(features.SiteLookupDisabled, true)
	ans, _ = env.look(t, saSite, "new.com")
	if ans.Change != "ok" || ans.Look == nil || ans.Look.Status != "unchecked" || ans.Look.Reason != "paused" {
		t.Errorf("with the look paused: %+v look %+v; want ok and unchecked (paused)", ans, ans.Look)
	}
	if len(env.store.changes) != 0 || len(env.store.audits) != 0 {
		t.Errorf("the look-up changed %v and audited %d", env.store.changes, len(env.store.audits))
	}
	if got := env.store.sites[saSite].Domain; got != "old.com" {
		t.Errorf("after look-ups only, the site's address is %q", got)
	}
}

// The change: it is made once, the install check's kept result goes, and the audit row is written. What goes with
// the address inside the database (the picture, the performance checks, the default uptime monitor) is the
// change's own transaction, proven against Postgres (TestChangeSiteAddress).
func TestSiteAddress_TheChange(t *testing.T) {
	env := newSAEnv(t)
	// What the install check kept for the old address.
	if err := env.rdb.Set(context.Background(), installCheckKeyPrefix+saSite, `{"status":"done"}`, time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	if err := env.rdb.Set(context.Background(), installCheckKeyPrefix+saOtherSite, `{"status":"done"}`, time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	// The minute's hold on marking a site verified, as ingest set it for a request at the old address.
	for _, id := range []string{saSite, saOtherSite} {
		if err := env.rdb.Set(context.Background(), siteVerifyKey(id), "1", time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
	}
	code, _, raw := env.send(t, http.MethodPut, saSite, saBody("https://www.New.com/"))
	if code != http.StatusOK || raw != `{"host":"new.com","change":"ok"}` {
		t.Fatalf("the change answered %d %s; want 200 {\"host\":\"new.com\",\"change\":\"ok\"}", code, raw)
	}
	if got := strings.Join(env.store.changes, "|"); got != saSite+" new.com" {
		t.Errorf("changes made: %q", got)
	}
	if env.mr.Exists(installCheckKeyPrefix + saSite) {
		t.Error("the install check's kept result for the old address is still there")
	}
	if !env.mr.Exists(installCheckKeyPrefix + saOtherSite) {
		t.Error("another site's kept install check was removed")
	}
	if env.mr.Exists(siteVerifyKey(saSite)) {
		t.Error("the hold on marking the site verified is still there: the first request for the new address would not mark it")
	}
	if !env.mr.Exists(siteVerifyKey(saOtherSite)) {
		t.Error("another site's hold was removed")
	}
	if len(env.store.audits) != 1 {
		t.Fatalf("audit rows: %d, want 1", len(env.store.audits))
	}
	a := env.store.audits[0]
	if a.org != slaTeam || a.action != "site_address_changed" || a.resource != "site" || a.actor == nil || *a.actor != slaPerson ||
		a.payload["site_id"] != saSite || a.payload["from"] != "old.com" || a.payload["to"] != "new.com" || len(a.payload) != 3 {
		t.Errorf("audit row %+v payload %v; want site_address_changed by the asker with site_id, from old.com, to new.com", a, a.payload)
	}
	if got := env.looker.asked(); len(got) != 0 {
		t.Errorf("the change looked at %v: it must not depend on an outside call", got)
	}
}

// Every refused change leaves the site exactly as it was.
func TestSiteAddress_ARefusedChangeLeavesTheSiteAlone(t *testing.T) {
	env := newSAEnv(t)
	env.store.attached[saWWWSite] = []string{database.AttachedSearchConsole}
	_ = env.rdb.Set(context.Background(), installCheckKeyPrefix+saSite, `{"status":"done"}`, time.Hour).Err()
	for _, q := range [][3]string{
		{saSite, "nodot", "invalid"}, {saSite, "old.com", "same"}, {saLiveSite, "new.com", "locked"},
		{saWWWSite, "new.com", "attached"}, {saSite, "mine.com", "yours"}, {saSite, "binned.com", "pending_deletion"},
		{saSite, "theirs.com", "taken"},
	} {
		code, ans, raw := env.send(t, http.MethodPut, q[0], saBody(q[1]))
		if code != http.StatusConflict || ans.Change != q[2] || !strings.Contains(raw, `"code":"`+q[2]+`"`) || !strings.Contains(raw, `"error":"`+q[2]+`"`) {
			t.Errorf("%s -> %s: %d %s; want 409 with the code %s", q[0], q[1], code, raw, q[2])
		}
	}
	if len(env.store.changes) != 0 || len(env.store.audits) != 0 {
		t.Errorf("refused changes changed %v and audited %d", env.store.changes, len(env.store.audits))
	}
	if !env.mr.Exists(installCheckKeyPrefix + saSite) {
		t.Error("a refused change removed the kept install check")
	}
	// A refusal counts nothing against the site's ten changes a day.
	if keys := env.mr.Keys(); len(keys) != 1 {
		t.Errorf("after refusals only, Redis holds %v; want the install check's key alone", keys)
	}
}

// What arrives between the verdict and the change decides: the change is not made, the verdict is read again on
// the site as it is now, and that is the answer. An address somebody took in between reads taken.
func TestSiteAddress_TheStatementDecides(t *testing.T) {
	env := newSAEnv(t)
	env.store.between = "visit"
	code, ans, raw := env.send(t, http.MethodPut, saSite, saBody("new.com"))
	if code != http.StatusConflict || ans.Change != "locked" || !strings.Contains(raw, `"code":"locked"`) {
		t.Errorf("a first visit in between: %d %s; want 409 locked", code, raw)
	}
	env = newSAEnv(t)
	env.store.between = "counted"
	code, ans, raw = env.send(t, http.MethodPut, saSite, saBody("new.com"))
	if code != http.StatusConflict || ans.Change != "locked" || !strings.Contains(raw, `"code":"locked"`) {
		t.Errorf("a visit counted in between, the row not stamped yet: %d %s; want 409 locked", code, raw)
	}
	env = newSAEnv(t)
	env.store.between = "connection"
	code, ans, raw = env.send(t, http.MethodPut, saSite, saBody("new.com"))
	if code != http.StatusConflict || ans.Change != "attached" || strings.Join(ans.Attached, ",") != "cdn" || !strings.Contains(raw, `"code":"attached"`) {
		t.Errorf("a connection made in between: %d %s; want 409 attached with cdn", code, raw)
	}
	env = newSAEnv(t)
	env.store.between = "deleted"
	if code, _, raw = env.send(t, http.MethodPut, saSite, saBody("new.com")); code != http.StatusNotFound {
		t.Errorf("the site put in the bin in between: %d %s; want 404", code, raw)
	}
	env = newSAEnv(t)
	env.store.between = "nothing"
	code, _, raw = env.send(t, http.MethodPut, saSite, saBody("new.com"))
	if code != http.StatusInternalServerError || strings.Contains(raw, `"change"`) || strings.Contains(raw, `"code"`) {
		t.Errorf("no row changed and nothing says why: %d %s; want 500 and no verdict", code, raw)
	}
	if got := env.store.sites[saSite].Domain; got != "old.com" || len(env.store.audits) != 0 {
		t.Errorf("after a change that was not made: address %q, %d audit rows", got, len(env.store.audits))
	}
	env = newSAEnv(t)
	env.store.changeErr = database.ErrSiteAddressTaken
	code, ans, raw = env.send(t, http.MethodPut, saSite, saBody("new.com"))
	if code != http.StatusConflict || ans.Change != "taken" || !strings.Contains(raw, `"code":"taken"`) {
		t.Errorf("the address taken in between, and free again by the next reading: %d %s; want 409 taken", code, raw)
	}
	// * Whoever took it in between is read again, and the answer says whose it is, as the look-up would.
	mine, theirs := slaTeam, slaOtherTeam
	for _, tc := range []struct {
		label string
		by    slaHeld
		want  string
	}{
		{"the team's other site", slaHeld{team: mine, siteID: saOtherSite}, `{"error":"yours","code":"yours","host":"new.com","change":"yours","site_id":"` + saOtherSite + `"}`},
		{"the team's site that waits to be deleted", slaHeld{team: mine, siteID: saBinnedSite, pending: true}, `{"error":"pending_deletion","code":"pending_deletion","host":"new.com","change":"pending_deletion"}`},
		{"another team's site", slaHeld{team: theirs, siteID: saTheirSite}, `{"error":"taken","code":"taken","host":"new.com","change":"taken"}`},
	} {
		env = newSAEnv(t)
		by := tc.by
		env.store.takenBetween = &by
		if code, _, raw = env.send(t, http.MethodPut, saSite, saBody("new.com")); code != http.StatusConflict || raw != tc.want {
			t.Errorf("the address taken in between by %s: %d %s; want 409 %s", tc.label, code, raw, tc.want)
		}
		if got := env.store.sites[saSite].Domain; got != "old.com" || len(env.store.audits) != 0 {
			t.Errorf("taken in between by %s: the site is at %q with %d audit rows; want it untouched", tc.label, got, len(env.store.audits))
		}
	}

	// * Another change to this very address was made first: this one changes nothing, and says the site has the
	// * address already. Nothing is recorded a second time.
	env = newSAEnv(t)
	env.store.between = "same"
	code, ans, raw = env.send(t, http.MethodPut, saSite, saBody("new.com"))
	if code != http.StatusConflict || ans.Change != "same" || !strings.Contains(raw, `"code":"same"`) {
		t.Errorf("the same change made first by another request: %d %s; want 409 same", code, raw)
	}
	if len(env.store.changes) != 0 || len(env.store.audits) != 0 {
		t.Errorf("the same change made first: this request changed %v and audited %d; want neither", env.store.changes, len(env.store.audits))
	}

	// * Another change, to another address, was made first: this one is made, and its record says what it
	// * replaced, which is not the address this request read at its start.
	env = newSAEnv(t)
	env.store.between = "moved"
	if code, _, raw = env.send(t, http.MethodPut, saSite, saBody("new.com")); code != http.StatusOK {
		t.Fatalf("a change after another change: %d %s; want 200", code, raw)
	}
	if len(env.store.audits) != 1 || env.store.audits[0].payload["from"] != "between.com" || env.store.audits[0].payload["to"] != "new.com" {
		t.Errorf("the audit row after another change came first: %+v; want from between.com (what was replaced) to new.com", env.store.audits)
	}
	env = newSAEnv(t)
	env.store.changeErr = errors.New("pq: the table is on fire")
	code, _, raw = env.send(t, http.MethodPut, saSite, saBody("new.com"))
	if code != http.StatusInternalServerError || strings.Contains(raw, "fire") {
		t.Errorf("the statement failing: %d %s; want 500 without the cause", code, raw)
	}
	if len(env.store.audits) != 0 {
		t.Errorf("without a change, audited %d", len(env.store.audits))
	}
}

// The two steps after the change do not undo it when they fail: the install check's kept result runs out by
// itself, and the audit row is a record, never a gate.
func TestSiteAddress_AFailingStepAfterTheChangeDoesNotUndoIt(t *testing.T) {
	env := newSAEnv(t)
	env.rdb.AddHook(saFailDel{})
	env.store.auditErr = errors.New("the audit table is away")
	code, _, raw := env.send(t, http.MethodPut, saSite, saBody("new.com"))
	if code != http.StatusOK || raw != `{"host":"new.com","change":"ok"}` {
		t.Errorf("the change with failing steps after it: %d %s; want 200 ok", code, raw)
	}
	if got := env.store.sites[saSite].Domain; got != "new.com" {
		t.Errorf("the site's address is %q, want new.com", got)
	}
}

// A person who goes away right after asking has still asked. From the moment the request counts itself, the client's
// leaving neither stops it nor costs its record: the place in the day's count is taken, the change is made, the
// install check's kept result and the hold on the verified mark go, and the audit row is written. On the request's
// own context the client's leaving would end a step half way: the place taken and nothing changed, the statement cut
// short, or, worst, only the steps after it, an address changed with no record of who changed it from what.
func TestSiteAddress_AClientThatLeavesStillGetsItsChangeAndItsRecord(t *testing.T) {
	for _, tc := range []struct {
		label string
		// leaveAt arranges for the client to go away at one moment of the request.
		leaveAt func(env *saEnv, leave func())
	}{
		{"while the request takes its place in the day's count", func(env *saEnv, leave func()) {
			env.rdb.AddHook(saRedisHook{names: []string{"evalsha", "eval"}, on: func(context.Context) error { leave(); return nil }})
		}},
		{"while the change is made", func(env *saEnv, leave func()) { env.store.whileChanging = leave }},
	} {
		env := newSAEnv(t)
		if err := env.rdb.Set(context.Background(), installCheckKeyPrefix+saSite, `{"status":"done"}`, time.Hour).Err(); err != nil {
			t.Fatal(err)
		}
		if err := env.rdb.Set(context.Background(), siteVerifyKey(saSite), "1", time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		// The client goes away: its request's context ends.
		ctx, leave := context.WithCancel(context.Background())
		tc.leaveAt(env, leave)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/v1/sites/"+saSite+"/address", strings.NewReader(saBody("new.com"))).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		env.r.ServeHTTP(w, req)

		if ctx.Err() == nil {
			t.Fatalf("%s: the client never left: what follows proves nothing", tc.label)
		}
		leave()
		if got := strings.Join(env.store.changes, "|"); got != saSite+" new.com" || env.store.sites[saSite].Domain != "new.com" {
			t.Errorf("%s: changes made: %q, address %q, answer %d; want the change made although the client left", tc.label, got, env.store.sites[saSite].Domain, w.Code)
			continue
		}
		if w.Code != http.StatusOK {
			t.Errorf("%s: the change answered %d (%s), want 200", tc.label, w.Code, strings.TrimSpace(w.Body.String()))
		}
		if len(env.store.audits) != 1 || env.store.audits[0].payload["from"] != "old.com" || env.store.audits[0].payload["to"] != "new.com" {
			t.Errorf("%s: audit rows %+v; want the one row of the change, from old.com to new.com", tc.label, env.store.audits)
		}
		if env.mr.Exists(installCheckKeyPrefix+saSite) || env.mr.Exists(siteVerifyKey(saSite)) {
			t.Errorf("%s: the install check's kept result or the hold on the verified mark is still there", tc.label)
		}
		if got := saDayCount(t, env, saSite); got != "1" {
			t.Errorf("%s: the day's count is %q, want 1: the change was made", tc.label, got)
		}
	}
}

// The record of a change does not wait for Redis. The two steps after a change are the audit row and two keys in
// Redis; Redis is the one that can stall. With the delete first and one time for both, a Redis that did not answer
// used the time up and the audit write found it already run out: an address changed, the answer 200, and no record
// of it.
//
// What this proves is the ORDER: put the delete first again and it fails, every time and not by timing. It does not
// prove that each step has a time of its own (the audit first under one shared time would pass as well), and its
// stall is kinder than production's: the hook gives up when its context ends, while the real client lets a command
// that is already on the wire run to its own read timeout (siteAddressAfterTimeout says so).
func TestSiteAddress_ARedisThatStallsDoesNotCostTheAuditRow(t *testing.T) {
	env := newSAEnv(t)
	was := siteAddressAfterTimeout
	siteAddressAfterTimeout = 150 * time.Millisecond
	t.Cleanup(func() { siteAddressAfterTimeout = was })
	// Redis takes the delete and never answers it: the command ends only when its own time is up.
	stalled := false
	env.rdb.AddHook(saRedisHook{names: []string{"del"}, on: func(ctx context.Context) error {
		stalled = true
		<-ctx.Done()
		return ctx.Err()
	}})
	code, _, raw := env.send(t, http.MethodPut, saSite, saBody("new.com"))
	if !stalled {
		t.Fatal("the delete never reached Redis: what follows proves nothing")
	}
	if code != http.StatusOK || raw != `{"host":"new.com","change":"ok"}` {
		t.Errorf("the change with a stalled Redis after it: %d %s; want 200 ok", code, raw)
	}
	if len(env.store.audits) != 1 || env.store.audits[0].payload["from"] != "old.com" || env.store.audits[0].payload["to"] != "new.com" {
		t.Errorf("audit rows %+v; want the one row of the change although Redis stalled", env.store.audits)
	}
}

// One site's address changes at most ten times a day, another site is not held by it, and without the count the
// change is refused.
func TestSiteAddress_TenChangesADayForOneSite(t *testing.T) {
	env := newSAEnv(t)
	for i := 1; i <= int(siteAddressChangesPerDay); i++ {
		host := fmt.Sprintf("n%d.com", i)
		if code, _, raw := env.send(t, http.MethodPut, saSite, saBody(host)); code != http.StatusOK {
			t.Fatalf("change %d: %d %s", i, code, raw)
		}
	}
	code, _, raw := env.send(t, http.MethodPut, saSite, saBody("eleven.com"))
	if code != http.StatusTooManyRequests || raw != `{"error":"limited"}` {
		t.Errorf("the eleventh change: %d %s; want 429 limited", code, raw)
	}
	if got := env.store.sites[saSite].Domain; got != "n10.com" {
		t.Errorf("after a limited change the address is %q, want n10.com", got)
	}
	if code, _, raw := env.send(t, http.MethodPut, saWWWSite, saBody("keep.com")); code != http.StatusOK {
		t.Errorf("another site's change after the first site's limit: %d %s; want 200", code, raw)
	}
	// The look-up is not counted against the ten.
	if ans, _ := env.look(t, saSite, "twelve.com"); ans.Change != "ok" {
		t.Errorf("a look-up after the limit: %+v; want ok", ans)
	}
	// A refused eleventh change is not counted either: the count is of changes that were made.
	if got := saDayCount(t, env, saSite); got != "10" {
		t.Errorf("after ten changes and one over the limit, the day's count is %q; want 10", got)
	}

	// * A change that passes the verdict and is then not made gives its place back: refused by the statement (a
	// * first visit in between), failed, or refused by the table's rule. Ten of each, and the site can still be
	// * changed ten times.
	env3 := newSAEnv(t)
	for i := 0; i < int(siteAddressChangesPerDay); i++ {
		env3.store.between = "visit"
		if code, _, raw := env3.send(t, http.MethodPut, saSite, saBody("new.com")); code != http.StatusConflict {
			t.Fatalf("a change the statement refuses: %d %s; want 409", code, raw)
		}
		env3.store.sites[saSite].FirstEventAt, env3.store.between = nil, ""
		env3.store.changeErr = errors.New("pq: the table is on fire")
		if code, _, raw := env3.send(t, http.MethodPut, saSite, saBody("new.com")); code != http.StatusInternalServerError {
			t.Fatalf("a change that fails: %d %s; want 500", code, raw)
		}
		env3.store.changeErr = database.ErrSiteAddressTaken
		if code, _, raw := env3.send(t, http.MethodPut, saSite, saBody("new.com")); code != http.StatusConflict {
			t.Fatalf("a change the table's rule refuses: %d %s; want 409", code, raw)
		}
		env3.store.changeErr = nil
	}
	if got := saDayCount(t, env3, saSite); got != "0" {
		t.Errorf("after thirty changes that were not made, the day's count is %q; want 0", got)
	}
	for i := 1; i <= int(siteAddressChangesPerDay); i++ {
		if code, _, raw := env3.send(t, http.MethodPut, saSite, saBody(fmt.Sprintf("m%d.com", i))); code != http.StatusOK {
			t.Fatalf("change %d after the ones that were not made: %d %s; want 200", i, code, raw)
		}
	}

	env2 := newSAEnv(t)
	env2.mr.Close()
	code, _, raw = env2.send(t, http.MethodPut, saSite, saBody("new.com"))
	if code != http.StatusServiceUnavailable || raw != `{"error":"busy"}` || len(env2.store.changes) != 0 {
		t.Errorf("without the limit store: %d %s, changes %v; want 503 busy and no change", code, raw, env2.store.changes)
	}
}

// saDayCount is what Redis holds as the site's count of the day's changes ("" when it holds none).
func saDayCount(t *testing.T, env *saEnv, siteID string) string {
	t.Helper()
	var found []string
	for _, k := range env.mr.Keys() {
		if strings.HasPrefix(k, siteAddressLimitPrefix) && strings.HasSuffix(k, ":"+siteID) {
			found = append(found, k)
		}
	}
	if len(found) == 0 {
		return ""
	}
	if len(found) > 1 {
		t.Fatalf("the site has %d counts of a day's changes (%v): the test ran across midnight UTC; run it again", len(found), found)
	}
	v, err := env.mr.Get(found[0])
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A role limited to some sites learns of the team's other site at the new address only when that site is granted to
// it; otherwise the answer is another team's, byte for byte.
func TestSiteAddress_ARoleLimitedToSomeSitesLearnsOnlyOfItsOwn(t *testing.T) {
	env := newSAEnv(t)
	env.role = slaScopedRole
	env.store.scoped[slaScopedRole] = true
	env.store.grants[slaScopedRole] = map[string]bool{saSite: true, saOtherSite: true}
	if ans, _ := env.look(t, saSite, "mine.com"); ans.Change != "yours" || ans.SiteID != saOtherSite {
		t.Errorf("a role granted the other site: %+v; want yours with its id", ans)
	}
	env.store.grants[slaScopedRole] = map[string]bool{saSite: true}
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		_, ans, raw := env.send(t, method, saSite, saBody("mine.com"))
		if ans.Change != "taken" || ans.SiteID != "" || strings.Contains(raw, saOtherSite) || strings.Contains(raw, "site_id") {
			t.Errorf("%s by a role without the other site's grant: %s; want taken and no id", method, raw)
		}
	}
	_, scoped := env.look(t, saSite, "mine.com")
	_, theirs := env.look(t, saSite, "theirs.com")
	if strings.ReplaceAll(theirs, "theirs.com", "mine.com") != scoped {
		t.Errorf("the answer about the team's own site (%s) differs from the answer about another team's (%s)", scoped, theirs)
	}
	env.role = ""
	if ans, _ := env.look(t, saSite, "mine.com"); ans.Change != "taken" || ans.SiteID != "" {
		t.Errorf("no role in the request: %+v; want taken and no id", ans)
	}
}

// Who may not ask: nobody signed in, another team, a site that waits to be deleted or does not exist, a bad body.
func TestSiteAddress_RefusesWhoMayNotAskAndABadBody(t *testing.T) {
	env := newSAEnv(t)
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		for _, tc := range []struct {
			name, siteID, body string
			want               int
		}{
			{"another team's site", saTheirSite, saBody("new.com"), http.StatusForbidden},
			{"a site that waits to be deleted", saBinnedSite, saBody("new.com"), http.StatusNotFound},
			{"a site that does not exist", "0a000000-0000-4000-8000-00000000dead", saBody("new.com"), http.StatusNotFound},
			{"an id that is no id", "not-a-uuid", saBody("new.com"), http.StatusBadRequest},
			{"no body", saSite, ``, http.StatusBadRequest},
			{"an empty address", saSite, `{"site":""}`, http.StatusBadRequest},
			{"301 characters", saSite, saBody(strings.Repeat("a", 301)), http.StatusBadRequest},
			{"a body over the limit", saSite, `{"site":"new.com","pad":"` + strings.Repeat("x", 2000) + `"}`, http.StatusBadRequest},
		} {
			code, _, raw := env.send(t, method, tc.siteID, tc.body)
			if code != tc.want {
				t.Errorf("%s %s: %d %s; want %d", method, tc.name, code, raw, tc.want)
			}
		}
	}
	// The other team cannot change the first team's site, whatever it asks for.
	env.team, env.person = slaOtherTeam, slaOther
	if code, _, raw := env.send(t, http.MethodPut, saSite, saBody("new.com")); code != http.StatusForbidden {
		t.Errorf("another team changing the site: %d %s; want 403", code, raw)
	}
	env.team = ""
	if code, _, raw := env.send(t, http.MethodPut, saSite, saBody("new.com")); code == http.StatusOK || code == http.StatusConflict {
		t.Errorf("no team in the request: %d %s; want a refusal", code, raw)
	}
	env.team, env.person = slaTeam, ""
	if code, _, raw := env.send(t, http.MethodPost, saSite, saBody("new.com")); code != http.StatusUnauthorized {
		t.Errorf("a look-up with nobody signed in: %d %s; want 401", code, raw)
	}
	if len(env.store.changes) != 0 {
		t.Errorf("refused requests changed %v", env.store.changes)
	}
}

// A database that does not answer is a fault, never a verdict, and its cause stays inside.
func TestSiteAddress_ADatabaseFaultIsAFaultNotAnAnswer(t *testing.T) {
	env := newSAEnv(t)
	env.store.readErr = errors.New("pq: the readings are on fire")
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		code, _, raw := env.send(t, method, saSite, saBody("new.com"))
		if code != http.StatusInternalServerError || strings.Contains(raw, "fire") || strings.Contains(raw, "change") {
			t.Errorf("%s with the database away: %d %s; want 500 without the cause or a verdict", method, code, raw)
		}
	}
	if len(env.store.changes) != 0 {
		t.Errorf("with the database away the site was changed: %v", env.store.changes)
	}
}

// The typed address is in no log line of either route. (The team's own audit row carries both addresses: that is
// the team's record, not the server's log.)
func TestSiteAddress_LogsNoTypedAddress(t *testing.T) {
	var logged bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(was) })

	env := newSAEnv(t)
	env.look(t, saSite, "lookedat.com")
	env.look(t, saSite, "printer.local")
	env.look(t, saSite, "theirs.com")
	env.send(t, http.MethodPut, saSite, saBody("changedto.com"))
	failing := newSAEnv(t)
	failing.rdb.AddHook(saFailDel{})
	failing.store.auditErr = errors.New("the audit table is away")
	failing.send(t, http.MethodPut, saSite, saBody("clearfault.com")) // these steps log
	env.store.changeErr = errors.New("the statement failed")
	env.send(t, http.MethodPut, saSite, saBody("statementfault.com")) // this one logs
	env.store.changeErr = nil
	env.store.readErr = errors.New("the database is away")
	env.send(t, http.MethodPost, saSite, saBody("readfault.com")) // this one logs
	env.store.readErr = nil
	env.mr.Close()
	env.send(t, http.MethodPut, saSite, saBody("limitfault.com")) // the limit store is down: this one logs

	out := logged.String()
	for _, line := range []string{"clearing the install check failed", "audit log write failed", "the statement failed", "the verdict could not be read", "the limit store did not answer"} {
		if !strings.Contains(out, line) {
			t.Fatalf("the log was not captured (no %q in %q): the check below proves nothing", line, out)
		}
	}
	for _, host := range []string{"lookedat.com", "printer.local", "theirs.com", "changedto.com", "clearfault.com", "statementfault.com", "readfault.com", "limitfault.com", "old.com"} {
		if strings.Contains(out, host) {
			t.Errorf("the log names %s:\n%s", host, out)
		}
	}
}
