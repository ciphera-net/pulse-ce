package api

import (
	"fmt"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
)

// * Public ingest paths — the tracker script posts to these cross-origin from every
// * tracked website, so CORS must be permissive on exactly this set.
// *
// * 🔴 This list is the SINGLE source of truth. CORSMiddleware derives its permissive
// * set from it, and cmd/server calls AssertIngestRoutesRegistered at boot to prove
// * every path here is actually routed. Adding an ingest route without adding it here
// * yields an endpoint that answers fine to curl and is silently rejected by every
// * browser — no error, no log, just missing data.
const (
	PathIngestEvents = "/api/v1/events"

	// * PathIngestMetrics is the LEGACY engagement-beacon path, kept alive indefinitely.
	// * EasyPrivacy carries a bare, domain-agnostic substring rule "/api/v1/metrics"
	// * (written for an unrelated vendor), so every uBlock Origin / Brave visitor has
	// * this request cancelled client-side: the pageview lands, the engagement beacon
	// * does not. PathIngestEngagement is the replacement. This path must keep working
	// * for scripts already cached at the edge, tags pinned to an old script version
	// * (js.ciphera.net/v<version>/, offered until 07-11-2026) and WordPress proxy
	// * installs, which keep posting here for as long as they live.
	// * See an internal note
	PathIngestMetrics = "/api/v1/metrics"

	// * PathIngestEngagement carries the same payload as PathIngestMetrics. It exists
	// * only because the legacy path collides with a filter-list rule; the two are
	// * served by the same handler and must stay behaviourally identical.
	PathIngestEngagement = "/api/v1/engagement"
)

// * IngestPaths is every public ingest route, in registration order.
var IngestPaths = []string{PathIngestEvents, PathIngestMetrics, PathIngestEngagement}

// * The tracker's one public GET route: a site's script settings, asked only by a browser that sends a privacy
// * signal (ScriptSettingsHandler). It carries the domain as a PATH parameter, never a query string, because the
// * pulse-api zone ignores query strings in its cache key and caches this path. Not in IngestPaths: CORS matches
// * those exactly, and this one by PathScriptSettingsPrefix, answering "*" without credentials.
const (
	PathScriptSettings       = "/api/v1/script-settings/:domain"
	PathScriptSettingsPrefix = "/api/v1/script-settings/"
)

// * EngagementPaths is the subset of IngestPaths that carries the engagement beacon
// * (duration, visible duration, scroll depth). Both are served by UpdateMetricsHandler.
var EngagementPaths = []string{PathIngestMetrics, PathIngestEngagement}

// * AssertIngestRoutesRegistered proves every path in IngestPaths is reachable as a
// * POST route. It exists because CORS permissiveness and route registration live in
// * two different files: a path present in one and absent from the other fails in the
// * browser only, which is invisible from the server side. Called at boot; a failure
// * here is a programming error, not a runtime condition.
func AssertIngestRoutesRegistered(routes gin.RoutesInfo) error {
	registered := make(map[string]bool, len(routes))
	for _, r := range routes {
		registered[r.Method+" "+r.Path] = true
	}

	var missing []string
	for _, p := range IngestPaths {
		if !registered["POST "+p] {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf(
			"ingest paths declared in api.IngestPaths but not registered as POST routes: %s "+
				"(these would receive permissive CORS while returning 404)",
			strings.Join(missing, ", "),
		)
	}
	// * The settings route too: CORS opens its prefix to every origin, and a tracker whose settings request 404s
	// * respects every privacy signal, so a site that counts those browsers would silently stop counting them.
	if !registered["GET "+PathScriptSettings] {
		return fmt.Errorf("the script settings path %s is not registered as a GET route "+
			"(CORS opens it to every origin, and the tracker would read every answer as a failure)", PathScriptSettings)
	}
	return nil
}
