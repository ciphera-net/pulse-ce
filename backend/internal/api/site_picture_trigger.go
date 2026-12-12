package api

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/redis/go-redis/v9"
)

// * A site's picture right after it is added or its address changes (04-12-2026;
// * an internal note). The setup screen opens seconds after a site is
// * added, and the site's own page stands on it. The daily capture sweep draws a new site's first picture at its next
// * round, 0 to 15 minutes later, so until then the screen showed the site's name and icon; a change of address
// * deletes the picture, and the same gap opened again.
// *
// * So the two routes ask for ONE picture of the site at once, drawn by the sweep itself
// * (performance.CaptureSweep.CaptureNow): no new route and no new capability; the same runner and its containment,
// * the same quality gate, failure record and backoff. The request never waits for it and nothing about it can fail
// * the request: whenever no picture is asked for, the sweep draws the site at its next round, as before.

const (
	// sitePicturesPerTeamHour bounds the pictures one team's added sites and changed addresses ask for in an hour
	// (the design's decision D2). The plan's site limit bounds how many sites a team has at once; this bounds a team
	// that adds and deletes sites in a loop to make the runner render on demand.
	sitePicturesPerTeamHour int64 = 20
	sitePictureLimitPrefix        = "pulse:site-picture:hour:"
	sitePictureWindow             = time.Hour
	// sitePictureCountTimeout is the time the team's count is given. As siteAddressCountTimeout says, it is not a hard
	// end for a command that is already on the wire. Nobody waits for it: it runs apart from the request.
	sitePictureCountTimeout = 2 * time.Second
)

// SitePictures asks for one site's picture now and never waits (performance.CaptureSweep.CaptureNow). False when it
// was not taken: the sweep then draws the site at its next round.
type SitePictures interface {
	CaptureNow(siteID, domain string) bool
}

// SitePictureTrigger asks for a site's picture right after the site was added or its address changed, at most
// sitePicturesPerTeamHour for one team in an hour. A nil trigger asks for nothing: a server without the Lighthouse
// runner has no sweep to draw with.
type SitePictureTrigger struct {
	pictures SitePictures
	rdb      *redis.Client
	// forTeam says whether a team's sites get their picture at once; nil is every team. The server passes
	// SetupFlowTeams: only the teams with the setup flow's beta (the design's decision D1, ruling R63).
	forTeam func(ctx context.Context, orgID string) bool
	// spawn runs what follows a request apart from it: a goroutine, or the test's own hand.
	spawn func(func())
}

// NewSitePictureTrigger builds the trigger, or nil without pictures to ask for. Without Redis it is built and asks
// for none (the team's count cannot be kept), which pulse_site_picture_now_total{outcome="uncounted"} shows. forTeam
// says which teams get their picture at once (nil: every team).
func NewSitePictureTrigger(pictures SitePictures, rdb *redis.Client, forTeam func(ctx context.Context, orgID string) bool) *SitePictureTrigger {
	if pictures == nil {
		return nil
	}
	return &SitePictureTrigger{pictures: pictures, rdb: rdb, forTeam: forTeam, spawn: func(f func()) { go f() }}
}

// SetupFlowTeams is the teams whose sites get their picture at once: the teams with the setup flow's beta (ruling
// R63, 04-12-2026), so the Ciphera team and every team with beta features on. Until the rules have loaded no
// team has it, as for every beta, and the sweep's next round draws the site; without flags no team has it.
func SetupFlowTeams(flags features.Flags) func(ctx context.Context, orgID string) bool {
	return func(_ context.Context, orgID string) bool {
		return flags != nil && flags.Enabled(features.SetupFlow, features.Subject{OrganizationID: orgID})
	}
}

// AskPicture asks for one picture of site at domain, the address the site was just stored with or just changed to. It
// returns at once: the team's count and the asking run apart from the request, on a context the request's end does
// not end (a person who closes the tab right after adding a site has still added it). Never for the demo site.
func (t *SitePictureTrigger) AskPicture(ctx context.Context, orgID string, site *database.Site, domain string) {
	if t == nil || site == nil || site.IsDemo || orgID == "" || domain == "" {
		return
	}
	siteID := site.ID
	base := context.WithoutCancel(ctx)
	t.spawn(func() {
		metrics.SitePictureNowTotal.WithLabelValues(t.queuePicture(base, orgID, siteID, domain)).Inc()
	})
}

// queuePicture counts the picture against its team's hour, hands the site to the sweep, and answers the outcome.
func (t *SitePictureTrigger) queuePicture(ctx context.Context, orgID, siteID, domain string) string {
	if t.forTeam != nil && !t.forTeam(ctx, orgID) {
		return "skipped"
	}
	// * Counted before it is asked for, and never given back. Without the count nothing is asked for: the count is
	// * what bounds the runner's work on demand, so an uncounted picture is the wrong failure.
	if t.rdb == nil {
		return "uncounted"
	}
	cctx, cancel := context.WithTimeout(ctx, sitePictureCountTimeout)
	n, err := incrWithin(cctx, t.rdb, sitePictureLimitPrefix+orgID, sitePictureWindow)
	cancel()
	if err != nil {
		return "uncounted"
	}
	if n > sitePicturesPerTeamHour {
		return "limited"
	}
	if !t.pictures.CaptureNow(siteID, domain) {
		return "full"
	}
	return "queued"
}
