package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
)

// A site's picture right after it is added or its address changes (an internal note
// 04-12-2026-site-picture-at-creation-design.md, 3.1 and 6). The sweep is a stand-in here: what it does with a site
// it is given is tested in internal/performance (capture_now_test.go). The deliberate faults these tests are written
// against: an internal note

// spSweep stands in for the capture sweep: it records each site it is given as "<site id>@<address>", and takes none
// while full.
type spSweep struct {
	mu    sync.Mutex
	got   []string
	full  bool
	given chan string // when set, each site given is sent here too
}

func (s *spSweep) CaptureNow(siteID, domain string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.full {
		return false
	}
	s.got = append(s.got, siteID+"@"+domain)
	if s.given != nil {
		s.given <- siteID + "@" + domain
	}
	return true
}

func (s *spSweep) asked() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.got, ",")
}

// spTrigger is the trigger with the request's own hand in place of a goroutine, so a test reads what it did as soon
// as the request has answered.
func spTrigger(sweep SitePictures, rdb *redis.Client) *SitePictureTrigger {
	t := NewSitePictureTrigger(sweep, rdb, nil)
	t.spawn = func(f func()) { f() }
	return t
}

func spOutcomes() map[string]float64 {
	out := map[string]float64{}
	for _, o := range []string{"queued", "limited", "uncounted", "full", "skipped"} {
		out[o] = testutil.ToFloat64(metrics.SitePictureNowTotal.WithLabelValues(o))
	}
	return out
}

// spMoved says by how much each outcome moved since before, as "queued=1 limited=1" (only those that moved).
func spMoved(before map[string]float64) string {
	var moved []string
	for _, o := range []string{"queued", "limited", "uncounted", "full", "skipped"} {
		if d := testutil.ToFloat64(metrics.SitePictureNowTotal.WithLabelValues(o)) - before[o]; d != 0 {
			moved = append(moved, o+"="+strconv.FormatFloat(d, 'f', -1, 64))
		}
	}
	return strings.Join(moved, " ")
}

func spSite(id string) *database.Site {
	team := slaTeam
	return &database.Site{ID: id, OrganizationID: &team, Domain: "old.example.com"}
}

// One picture for a site, at the address the caller names (the one it was just stored with or changed to, not the
// one the site value carries), counted in its team's hour.
func TestSitePicture_OneForASiteInItsTeamsHour(t *testing.T) {
	mr := miniredis.RunT(t)
	sweep := &spSweep{}
	trigger := spTrigger(sweep, redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	before := spOutcomes()

	trigger.AskPicture(context.Background(), slaTeam, spSite(saSite), "new.example.com")

	if got := sweep.asked(); got != saSite+"@new.example.com" {
		t.Errorf("the sweep was given %q; want the site at the address it was just given", got)
	}
	key := sitePictureLimitPrefix + slaTeam
	if got, _ := mr.Get(key); got != "1" {
		t.Errorf("the team's count is %q; want 1", got)
	}
	if ttl := mr.TTL(key); ttl <= 59*time.Minute || ttl > time.Hour {
		t.Errorf("the team's count lives %v; want an hour", ttl)
	}
	if got := spMoved(before); got != "queued=1" {
		t.Errorf("outcomes moved: %q; want queued=1", got)
	}
}

// At most twenty a team in an hour. The twenty-first is not given to the sweep (its next round draws the site, as for
// any new site), another team is not held by the first, and the next hour gives the team twenty again.
func TestSitePicture_TheTwentyFirstOfAnHourIsLeftToTheSweep(t *testing.T) {
	mr := miniredis.RunT(t)
	sweep := &spSweep{}
	trigger := spTrigger(sweep, redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	before := spOutcomes()
	for i := 0; i < int(sitePicturesPerTeamHour); i++ {
		trigger.AskPicture(context.Background(), slaTeam, spSite(saSite), "new.example.com")
	}
	trigger.AskPicture(context.Background(), slaTeam, spSite(saOtherSite), "twentyfirst.example.com")
	if n := strings.Count(sweep.asked(), "@"); n != int(sitePicturesPerTeamHour) || strings.Contains(sweep.asked(), "twentyfirst") {
		t.Errorf("the sweep was given %d sites (%s); want the first twenty and not the twenty-first", n, sweep.asked())
	}
	if got := spMoved(before); got != "queued=20 limited=1" {
		t.Errorf("outcomes moved: %q; want queued=20 limited=1", got)
	}
	trigger.AskPicture(context.Background(), slaOtherTeam, spSite(saTheirSite), "theirs.example.com")
	if !strings.HasSuffix(sweep.asked(), saTheirSite+"@theirs.example.com") {
		t.Errorf("another team's site after the first team's twenty: given %q; want it given", sweep.asked())
	}
	mr.FastForward(time.Hour + time.Second)
	trigger.AskPicture(context.Background(), slaTeam, spSite(saOtherSite), "nexthour.example.com")
	if !strings.HasSuffix(sweep.asked(), saOtherSite+"@nexthour.example.com") {
		t.Errorf("the team's site in the next hour: given %q; want it given", sweep.asked())
	}
}

// Without the team's count no picture is asked for, and nothing reaches the request: a Redis that does not answer,
// and a server without Redis.
func TestSitePicture_WithoutTheCountNoneIsAskedFor(t *testing.T) {
	mr := miniredis.RunT(t)
	sweep := &spSweep{}
	trigger := spTrigger(sweep, redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	mr.Close()
	before := spOutcomes()
	trigger.AskPicture(context.Background(), slaTeam, spSite(saSite), "new.example.com")
	spTrigger(sweep, nil).AskPicture(context.Background(), slaTeam, spSite(saSite), "new.example.com")
	if got := sweep.asked(); got != "" {
		t.Errorf("the sweep was given %q without the count; want nothing", got)
	}
	if got := spMoved(before); got != "uncounted=2" {
		t.Errorf("outcomes moved: %q; want uncounted=2", got)
	}
}

// Never for the demo site, which the sweep never draws (its generator writes its picture), and nothing is counted
// for it either.
func TestSitePicture_NeverForTheDemoSite(t *testing.T) {
	mr := miniredis.RunT(t)
	sweep := &spSweep{}
	trigger := spTrigger(sweep, redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	before := spOutcomes()
	demo := spSite(saDemoSite)
	demo.IsDemo = true
	trigger.AskPicture(context.Background(), slaTeam, demo, "demo.pulse.example")
	if got := sweep.asked(); got != "" {
		t.Errorf("the sweep was given %q for the demo site; want nothing", got)
	}
	if keys := mr.Keys(); len(keys) != 0 {
		t.Errorf("Redis holds %v after the demo site; want nothing counted", keys)
	}
	if got := spMoved(before); got != "" {
		t.Errorf("outcomes moved for the demo site: %q; want none", got)
	}
}

// A sweep whose queue is full takes the site no more than a refused count does: the sweep's next round draws it.
func TestSitePicture_AFullQueueIsLeftToTheSweep(t *testing.T) {
	mr := miniredis.RunT(t)
	sweep := &spSweep{full: true}
	before := spOutcomes()
	spTrigger(sweep, redis.NewClient(&redis.Options{Addr: mr.Addr()})).AskPicture(context.Background(), slaTeam, spSite(saSite), "new.example.com")
	if got := spMoved(before); got != "full=1" {
		t.Errorf("outcomes moved: %q; want full=1", got)
	}
}

// Which teams get their picture at once is one function (the design's decision D1): none set is every team, and a
// team it leaves out gets none and spends nothing of its hour.
func TestSitePicture_WhichTeamsIsOneFunction(t *testing.T) {
	mr := miniredis.RunT(t)
	sweep := &spSweep{}
	trigger := spTrigger(sweep, redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	if trigger.forTeam != nil {
		t.Fatal("the trigger is built for some teams only; want every team until a gate is ruled")
	}
	trigger.forTeam = func(_ context.Context, orgID string) bool { return orgID == slaOtherTeam }
	before := spOutcomes()
	trigger.AskPicture(context.Background(), slaTeam, spSite(saSite), "new.example.com")
	trigger.AskPicture(context.Background(), slaOtherTeam, spSite(saTheirSite), "theirs.example.com")
	if got := sweep.asked(); got != saTheirSite+"@theirs.example.com" {
		t.Errorf("the sweep was given %q; want only the site of the team the function names", got)
	}
	if _, err := mr.Get(sitePictureLimitPrefix + slaTeam); err == nil {
		t.Error("the team left out spent a place of its hour")
	}
	if got := spMoved(before); got != "queued=1 skipped=1" {
		t.Errorf("outcomes moved: %q; want queued=1 skipped=1", got)
	}
}

// Only the teams with the setup flow's beta get their picture at once (ruling R63): the rule the server hands the
// trigger, read on the team's own flags, for the team and no person. Until the rules have loaded no team has it, and
// without flags none does. The flag is the dashboard's own `setup-flow` (components/setup-flow/flag.ts).
func TestSitePicture_OnlyTheSetupFlowsTeams(t *testing.T) {
	if features.SetupFlow != "setup-flow" {
		t.Fatalf("the setup flow's beta is %q; want setup-flow, the name the dashboard and the list of betas use", features.SetupFlow)
	}
	flags := featurestest.New()
	flags.SetFor(features.SetupFlow, slaOtherTeam)
	forTeam := SetupFlowTeams(flags)
	ctx := context.Background()
	if forTeam(ctx, slaTeam) {
		t.Error("a team without the setup flow's beta gets its picture at once")
	}
	if !forTeam(ctx, slaOtherTeam) {
		t.Error("a team with the setup flow's beta does not get its picture at once")
	}
	if seen := flags.Seen(); len(seen) == 0 || seen[len(seen)-1] != (features.Subject{OrganizationID: slaOtherTeam}) {
		t.Errorf("the flags were asked about %v; want the team alone", seen)
	}
	flags.SetReady(false)
	if forTeam(ctx, slaOtherTeam) {
		t.Error("a team gets its picture at once before the rules have loaded")
	}
	if SetupFlowTeams(nil)(ctx, slaOtherTeam) {
		t.Error("a team gets its picture at once without any flags")
	}

	// The constructor keeps the rule it is given (the server passes this one).
	flags.SetReady(true)
	if built := NewSitePictureTrigger(&spSweep{}, nil, SetupFlowTeams(flags)); built.forTeam == nil || built.forTeam(ctx, slaTeam) || !built.forTeam(ctx, slaOtherTeam) {
		t.Error("the trigger built with the setup flow's rule does not keep it")
	}

	// Through the trigger: only the beta team's site is handed to the sweep, and the other team spends nothing.
	mr := miniredis.RunT(t)
	sweep := &spSweep{}
	trigger := spTrigger(sweep, redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	trigger.forTeam = SetupFlowTeams(flags)
	trigger.AskPicture(ctx, slaTeam, spSite(saSite), "new.example.com")
	trigger.AskPicture(ctx, slaOtherTeam, spSite(saTheirSite), "theirs.example.com")
	if got := sweep.asked(); got != saTheirSite+"@theirs.example.com" {
		t.Errorf("the sweep was given %q; want only the beta team's site", got)
	}
	if _, err := mr.Get(sitePictureLimitPrefix + slaTeam); err == nil {
		t.Error("the team without the beta spent a place of its hour")
	}
}

// The request never waits: AskPicture returns while the team's count is still on its way, the asking goes on after the
// request has ended (a person who closes the tab has still added the site), and a nil trigger asks for nothing.
func TestSitePicture_TheRequestNeverWaits(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	release := make(chan struct{})
	counting := make(chan struct{}, 1)
	rdb.AddHook(saRedisHook{names: []string{"evalsha", "eval"}, on: func(context.Context) error {
		select {
		case counting <- struct{}{}:
		default:
		}
		<-release
		return nil
	}})
	sweep := &spSweep{given: make(chan string, 1)}
	trigger := NewSitePictureTrigger(sweep, rdb, nil) // the real goroutine
	ctx, endRequest := context.WithCancel(context.Background())

	returned := make(chan struct{})
	go func() {
		trigger.AskPicture(ctx, slaTeam, spSite(saSite), "new.example.com")
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("AskPicture did not return while the team's count was held: the request waits for it")
	}
	select {
	case <-counting:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the count never started: what follows proves nothing")
	}
	endRequest()
	close(release)
	select {
	case got := <-sweep.given:
		if got != saSite+"@new.example.com" {
			t.Errorf("the sweep was given %q; want the site", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no picture was asked for once the request had ended; want it asked for all the same")
	}

	var none *SitePictureTrigger
	none.AskPicture(context.Background(), slaTeam, spSite(saSite), "new.example.com")
	if NewSitePictureTrigger(nil, rdb, nil) != nil {
		t.Error("a trigger without pictures to ask for was built; want nil")
	}
}

// A change of address that was made asks for the picture of the new address, once.
func TestSiteAddress_AChangeThatWasMadeAsksForThePictureOfItsNewAddress(t *testing.T) {
	env := newSAEnv(t)
	code, _, raw := env.send(t, http.MethodPut, saSite, saBody("https://www.New.com/"))
	if code != http.StatusOK {
		t.Fatalf("the change answered %d %s; want 200", code, raw)
	}
	if got := env.asked.asked(); got != saSite+"@new.com" {
		t.Errorf("pictures asked for: %q; want the site's, at the address it was changed to", got)
	}
}

// A change that was not made asks for no picture: every verdict that refuses it, the demo, the day's limit, a
// statement that refuses or fails, and a server whose count of changes is away.
func TestSiteAddress_AChangeThatWasNotMadeAsksForNoPicture(t *testing.T) {
	env := newSAEnv(t)
	env.store.attached[saWWWSite] = []string{database.AttachedSearchConsole}
	for _, q := range [][2]string{
		{saSite, "nodot"}, {saSite, "old.com"}, {saLiveSite, "new.com"}, {saWWWSite, "new.com"}, {saSite, "mine.com"},
		{saSite, "binned.com"}, {saSite, "theirs.com"}, {saDemoSite, "new.com"},
	} {
		if code, _, raw := env.send(t, http.MethodPut, q[0], saBody(q[1])); code != http.StatusConflict {
			t.Fatalf("%s -> %s: %d %s; want 409", q[0], q[1], code, raw)
		}
	}
	env.store.between = "visit"
	if code, _, raw := env.send(t, http.MethodPut, saSite, saBody("new.com")); code != http.StatusConflict {
		t.Fatalf("a change the statement refuses: %d %s; want 409", code, raw)
	}
	env.store.sites[saSite].FirstEventAt, env.store.between = nil, ""
	env.store.changeErr = context.DeadlineExceeded
	if code, _, raw := env.send(t, http.MethodPut, saSite, saBody("new.com")); code != http.StatusInternalServerError {
		t.Fatalf("a change that fails: %d %s; want 500", code, raw)
	}
	if got := env.asked.asked(); got != "" {
		t.Errorf("pictures asked for after changes that were not made: %q; want none", got)
	}

	// * The day's limit: ten changes are made and ask for ten pictures, the eleventh asks for none.
	env = newSAEnv(t)
	for i := 1; i <= int(siteAddressChangesPerDay); i++ {
		if code, _, raw := env.send(t, http.MethodPut, saSite, saBody("n"+strings.Repeat("x", i)+".com")); code != http.StatusOK {
			t.Fatalf("change %d: %d %s", i, code, raw)
		}
	}
	if code, _, raw := env.send(t, http.MethodPut, saSite, saBody("eleven.com")); code != http.StatusTooManyRequests {
		t.Fatalf("the eleventh change: %d %s; want 429", code, raw)
	}
	if n := strings.Count(env.asked.asked(), "@"); n != int(siteAddressChangesPerDay) || strings.Contains(env.asked.asked(), "eleven") {
		t.Errorf("pictures asked for: %d (%s); want one for each of the ten changes made", n, env.asked.asked())
	}

	env = newSAEnv(t)
	env.mr.Close()
	if code, _, raw := env.send(t, http.MethodPut, saSite, saBody("new.com")); code != http.StatusServiceUnavailable {
		t.Fatalf("without the count of changes: %d %s; want 503", code, raw)
	}
	if got := env.asked.asked(); got != "" {
		t.Errorf("pictures asked for without the count of changes: %q; want none", got)
	}
}

// A create that is refused, or fails before the site is stored, asks for no picture. Without a database: each of
// these answers before a site could be stored (the database is away, so the address check fails).
func TestCreateSite_ARefusedCreateAsksForNoPicture(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	sweep := &spSweep{}
	trigger := spTrigger(sweep, redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", slaPerson)
		c.Set("organizationID", slaTeam)
		c.Next()
	})
	router.POST("/sites", CreateSiteHandler(database.NewTestClient(), trigger))
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"domain":"nodot","name":"Refused"}`, http.StatusBadRequest},
		{`{"domain":"printer.local","name":"Refused"}`, http.StatusBadRequest},
		{`{"domain":"","name":"Refused"}`, http.StatusBadRequest},
		{`{"domain":"new.example.com","name":"` + strings.Repeat("n", MaxSiteNameLen+1) + `"}`, http.StatusBadRequest},
		{`not json`, http.StatusBadRequest},
		// The database is away: the address check fails, and the site is not stored.
		{`{"domain":"new.example.com","name":"Away"}`, http.StatusInternalServerError},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/sites", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("%s: %d %s; want %d", tc.body, w.Code, w.Body.String(), tc.want)
		}
	}
	if got := sweep.asked(); got != "" {
		t.Errorf("pictures asked for after creates that stored no site: %q; want none", got)
	}
	if keys := mr.Keys(); len(keys) != 0 {
		t.Errorf("Redis holds %v; want nothing counted for creates that stored no site", keys)
	}
}

// A site that is added asks for its first picture, at the address it was registered with (not the one that was
// typed), and a create that is refused because the address is taken asks for none. Against Postgres (CI): the site
// has to be stored.
//
// MUTATION CHECK (CI only; picture-mutate.py runs without Postgres): take the call out of CreateSiteHandler and the
// first half fails; make it with the typed address and the address check fails; make it before the site is stored
// and the taken address asks for one.
func TestCreateSite_ASiteThatIsAddedAsksForItsFirstPicture(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, db)
	mr := miniredis.RunT(t)
	sweep := &spSweep{}
	trigger := spTrigger(sweep, redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	// * A name of its own per run, on a public ending (".example" would be refused as not public).
	host := "picture-" + uuid.New().String()[:12] + ".example.com"

	code, site := postSiteWith(t, db, orgID, "https://WWW."+host+"/shop?x=1", trigger)
	if code != http.StatusCreated {
		t.Fatalf("the create answered %d (%+v); want 201", code, site)
	}
	if got := sweep.asked(); got != site.ID+"@"+host {
		t.Errorf("pictures asked for: %q; want %q, the site at the address it was registered with", got, site.ID+"@"+host)
	}
	if got, _ := mr.Get(sitePictureLimitPrefix + orgID); got != "1" {
		t.Errorf("the team's count is %q; want 1", got)
	}
	code, taken := postSiteWith(t, db, orgID, host, trigger)
	if code != http.StatusConflict {
		t.Fatalf("the same address again: %d (%+v); want 409", code, taken)
	}
	if n := strings.Count(sweep.asked(), "@"); n != 1 {
		t.Errorf("pictures asked for after a refused create: %s; want only the first site's", sweep.asked())
	}
}
