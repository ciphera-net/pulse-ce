package api

import (
	"strings"
	"testing"
)

// retiredQuarantineRoutes are the customer-facing quarantine routes: six deleted on 04-09-2026, when the
// customer UI that called them was removed in pulse#531 (every one was reachable, authenticated and
// unused, and four of them WROTE), and the last two on 26-11-2026 with the previous bot filter's code.
var retiredQuarantineRoutes = map[string]string{
	`protected.POST("/sites/:id/quarantine"`: "let anyone with quarantine.manage write a `manual` " +
		"conviction — evidence class ClassOperator, which overrides every other class and is NOT " +
		"engagement-rebuttable — onto live traffic, by hand. Cerberus decides this now",
	`protected.DELETE("/sites/:id/quarantine"`: "released convictions by hand from the customer UI; " +
		"the reconciliation sweep and the operator tools do this, and they call the database method " +
		"directly rather than this endpoint",
	`protected.GET("/sites/:id/sessions"`: "returned raw sessions AND their `suspicion_score` — the " +
		"engine's own internal reasoning, handed to a customer as a feature",
	`protected.GET("/sites/:id/quarantine/domains"`: "the domain-reputation table",
	`protected.POST("/sites/:id/quarantine/domains/:domain/override"`: "allow/block a referrer domain — " +
		"ZERO overrides were ever set by any customer, on any site, in the whole lifetime of the feature",
	`protected.DELETE("/sites/:id/quarantine/domains/:domain/override"`: "reset that override",
	`protected.GET("/sites/:id/quarantine/stats"`: "read the previous bot filter's counts; the Settings page " +
		"reads the bot filter's counts (GET /sites/:id/bot-filter) since Cerberus v2",
	`protected.GET("/sites/:id/quarantine/events"`: "listed the previous bot filter's pre-storage convictions " +
		"through its customer template; nothing has written them since Cerberus v2's switch",
}

// TestRetiredQuarantineRoutesStayRetired reads cmd/server/main.go and fails if any of them comes back.
//
// 🔑 A DELETION NEEDS A GUARD FOR THE SAME REASON A FEATURE NEEDS A TEST. Re-adding one of these is
// a decision — most of all `POST /sites/:id/quarantine`, which is a write path onto live customer
// traffic whose verdict no appeal can overturn — and a decision should have to argue with something
// rather than slip in as a merge.
//
// A source scan rather than a route walk, matching TestVisitorsAreMountedOnlyOnTheProtectedGroup:
// main.go registers these inline and there is no constructor a test could replay. Comment lines are
// skipped, so the block of prose left behind where the routes used to be does not trip it.
func TestRetiredQuarantineRoutesStayRetired(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}

	for _, line := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimSpace(line)
		// The retirement is explained in a comment block at the old registration site; only real
		// registrations count.
		if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "// *") {
			continue
		}
		for route, why := range retiredQuarantineRoutes {
			if strings.Contains(trimmed, route) {
				t.Errorf("a retired quarantine route is registered again:\n  %s\n\nIt was deleted "+
					"because it %s.\n\nIf this is deliberate, remove its entry from "+
					"retiredQuarantineRoutes in this file and say why in the commit.", trimmed, why)
			}
		}
	}
}

// TestTheBotFilterCountsRouteIsMounted is the other half, and without it the test above passes just as well
// against a file that registers nothing at all: the Settings page's counts route, which replaced the last two
// quarantine reads, must stay mounted.
func TestTheBotFilterCountsRouteIsMounted(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	if route := `protected.GET("/sites/:id/bot-filter", api.BotFilterSummaryHandler(`; !strings.Contains(string(src), route) {
		t.Errorf("the bot filter's counts route is no longer registered:\n  %s\nIt backs the Settings page's counts, the only evidence a customer has that filtering works", route)
	}
}
