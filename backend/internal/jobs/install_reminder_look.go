//go:build !community

package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/installlook"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// What the setup-flow beta adds to an install reminder (08-12-2026, design
// an internal note): the site's key, so the script Iris prints carries it,
// and what Pulse found when it last looked at the site (install_look_job.go), as codes Iris says in the words of the
// copy round of 08-12-2026.
//
// 🔴 THE SEND NEVER WAITS AND NEVER FAILS ON THIS. It reads one row; a read that fails, a row that is missing, old,
// about another address or that settled nothing all add no finding, and the reminder goes with its words of today.
// Only the reminders that print the script (day 1, 14, 30 and 60) ask, only when nothing has arrived from the site,
// and only for a team with the beta: for every other team the payload is exactly what it was. The day-4 note never
// asks: it stays a person's note.

// installReminderAdditions is what the beta adds to one reminder's payload. The zero value adds nothing.
type installReminderAdditions struct {
	siteKey string
	look    *notifications.InstallSiteLook
}

// apply writes the additions into the payload.
func (a installReminderAdditions) apply(p *notifications.LifecycleInstallStalledPayload) {
	p.SiteKey = a.siteKey
	p.SiteLook = a.look
}

// installLookReader is what the send reads: one site's row of site_install_looks.
type installLookReader interface {
	GetInstallLook(ctx context.Context, siteID string) (*installlook.Look, error)
}

// installReminderAdditionsFor is what the beta adds to a reminder about si, whose traffic is traffic, sent at now.
func installReminderAdditionsFor(ctx context.Context, store installLookReader, flags features.Flags, si database.StalledInstall,
	traffic installTraffic, now time.Time) installReminderAdditions {
	if traffic != installTrafficNone || flags == nil ||
		!flags.Enabled(features.SetupFlow, features.Subject{OrganizationID: si.OrganizationID}) {
		return installReminderAdditions{}
	}
	var a installReminderAdditions
	if database.IsSiteKey(si.SiteKey) {
		a.siteKey = si.SiteKey
	}
	state := "none"
	defer func() { metrics.InstallReminderFindings.WithLabelValues(state).Inc() }()
	if flags.Disabled(features.InstallReminderLooksDisabled, features.FailClosed) {
		return a // * the looks are paused: no finding, and the key is no finding
	}
	l, err := store.GetInstallLook(ctx, si.SiteID)
	if err != nil {
		slog.Warn("install reminder: the site's look could not be read; the reminder goes with its general words",
			"siteID", si.SiteID, "error", err)
		return a
	}
	f := installlook.Decide(l, installlook.Site{Domain: si.Domain, Key: si.SiteKey}, now)
	if f == nil {
		return a
	}
	state = f.State
	a.look = &notifications.InstallSiteLook{
		State:        f.State,
		LookedAt:     f.LookedAt.UTC().Format(time.RFC3339),
		HTTPStatus:   f.HTTPStatus,
		FinalHost:    f.FinalHost,
		Platform:     f.Platform,
		PlatformName: f.PlatformName,
		ScriptDomain: f.ScriptDomain,
	}
	return a
}
