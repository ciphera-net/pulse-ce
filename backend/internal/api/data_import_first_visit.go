package api

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/upload"
	"github.com/ciphera/pulse-backend/internal/features"
)

// * A new import waits for the site's first visit (the setup flow's beta, features.SetupFlow).
// *
// * A site brings in its history from another analytics tool only once Pulse has counted its first visit: until then
// * the setup stands in place of the site's dashboard, and an import is no way around it. The server is the source of
// * truth, so the import routes refuse it themselves, for a team with the beta. Every other team imports as before.
// *
// * WHAT IS REFUSED: a request that creates a NEW import or starts one that has never run.
// *
// *   POST /sites/:id/data-imports                        an upload is created and started in one step
// *   POST /sites/:id/data-imports/matomo/connect         without import_id: a new connected import
// *   POST /sites/:id/data-imports/ga4/auth-url           without import_id: the first step of a new GA4 import,
// *                                                       refused before the person is sent to Google
// *   GET  /api/v1/integrations/ga4/callback              a state without an import: the new GA4 import's row; it lands
// *                                                       the Google window with ?ga4=first_visit_required before any
// *                                                       code is exchanged, so nothing is stored and no token is held
// *   POST /sites/:id/data-imports/:importId/confirm      a connected import awaiting its property: confirming starts it
// *
// * WHAT IS NOT: the reads (sources, upload-window, status, Matomo's property list), the previews that store nothing
// * (events-preview, GA4's property, hostnames and plan-preview), the batches of an upload that already exists, a
// * reconnect of an existing import (import_id on connect and auth-url, a state naming the import on the callback),
// * cancel and delete, and an import that is already running.
// *
// * A site's first visit is read from its row at request time (sites.first_event_at and last_event_at, through
// * database.InstallStatusAt, the same never_installed every surface shows), never from a cache. The row is never
// * written back to "no visit", so a site that passed once always passes.
// *
// * The Community Edition asks the same flags, and they have setup-flow on for every team (features.CommunityOn: the new
// * setup screens are its onboarding), so a Community server refuses a new import for every site with no first visit,
// * as Cloud does for a team with the beta.

// firstVisitRequiredMessage is the refusal's sentence. Approved text: keep it word for word.
const firstVisitRequiredMessage = "Add the script first. After the first visit, you can bring in this site's history from another analytics tool."

// importWaitsForFirstVisit reports whether a request that would create or start a new import for site must be refused:
// Pulse has counted no visit from the site yet (never_installed) and the site's team has the setup flow's beta. False
// without flags or a team, as for every beta.
func importWaitsForFirstVisit(flags features.Flags, site *database.Site, now time.Time) bool {
	if flags == nil || site == nil || site.OrganizationID == nil || *site.OrganizationID == "" {
		return false
	}
	if database.InstallStatusAt(site.FirstEventAt, site.LastEventAt, site.QuietAfterHours, now) != database.InstallStatusNeverInstalled {
		return false
	}
	return flags.Enabled(features.SetupFlow, features.Subject{OrganizationID: *site.OrganizationID})
}

// refuseBeforeFirstVisit answers 409 first_visit_required and reports true when the new import this request would
// create or start must wait for the site's first visit (importWaitsForFirstVisit). A route calls it once the request
// is known to create or start a new import, before it reads the source or stores anything.
func (h *dataImportRoutes) refuseBeforeFirstVisit(c *gin.Context, site *database.Site) bool {
	if !importWaitsForFirstVisit(h.flags, site, h.now()) {
		return false
	}
	importError(c, http.StatusConflict, upload.CodeFirstVisitRequired, firstVisitRequiredMessage, nil)
	return true
}
