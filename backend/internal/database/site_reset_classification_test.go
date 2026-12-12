package database_test

import (
	"sort"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// siteKeyedTableFate says what a site reset does with every table that carries a site_id column,
// and why. Each value starts with one of:
//
//	"reset:<module>"  the module's branch of ResetSiteData deletes (or, for imports, cancels) it
//	"kept:"           a reset deliberately leaves it, for the reason given
//	"gap:#<issue>"    it SHOULD be reset and is not yet; the open issue tracks the fix
//
// The analytics module's derived tables are not listed here: they come from
// database.AnalyticsResetTables(), the list ResetSiteData itself deletes from.
var siteKeyedTableFate = map[string]string{
	"events": "reset:analytics",

	"data_imports":         "reset:analytics (the import is cancelled; the worker deletes its imported_* rows)",
	"imported_acquisition": "reset:analytics (deleted by the cancelled-import worker, DeleteCancelledDataImportRows)",
	"imported_daily":       "reset:analytics (deleted by the cancelled-import worker)",
	"imported_dimensions":  "reset:analytics (deleted by the cancelled-import worker)",
	"imported_events":      "reset:analytics (deleted by the cancelled-import worker)",
	"imported_monthly":     "reset:analytics (deleted by the cancelled-import worker)",

	"journey_day_state": "reset:journeys (the forward aggregator's completion record; the rows are tombstoned on ClickHouse first)",

	"funnels": "reset:funnels",
	"goals":   "reset:funnels",

	"performance_checks": "reset:pagespeed",
	"bunny_data":         "reset:cdn",

	"gsc_data":         "reset:search_console",
	"gsc_daily":        "reset:search_console (with its watermark, gsc_connections.gsc_daily_backfilled_at)",
	"gsc_countries":    "reset:search_console",
	"gsc_devices":      "reset:search_console",
	"gsc_totals":       "reset:search_console (with its filled day, gsc_connections.gsc_fine_filled_from)",
	"gsc_rows":         "reset:search_console (with its filled day, gsc_connections.gsc_fine_filled_from)",
	"gsc_index_checks": "reset:search_console (with its checked day, gsc_connections.gsc_index_checked_on)",
	"bing_daily":       "reset:bing",

	"events_old":             "kept: pre-partitioning leftover of migration 037, present only in migration-built databases (not production); read by nothing",
	"quarantined_events_old": "kept: pre-partitioning leftover, as events_old",
	"quarantined_events":     "kept: rejected traffic, under its own retention (data-retention-policy.md); whether a reset should clear it is a follow-up",

	"cerberus_session_holds":      "reset:analytics (deleteSiteHolds, in the reset's transaction: the holds are the marks of the events it deletes; not in analyticsDerivedTables because it is written only while CERBERUS_SESSION_HOLDS is on)",
	"cerberus_decisions":          "kept: bot-detection evidence, removed by the site cascade",
	"cerberus_verdict_scope":      "kept: bot-detection evidence, removed by the site cascade",
	"fingerprint_reputation":      "kept: bot-detection reputation, removed by the site cascade",
	"domain_reputation_overrides": "kept: operator configuration",
	"botfilter_releases":          "kept: an operator's record that a held visit was a person (migration 277), not collected data, like domain_reputation_overrides; a reset deletes that visit's events and no later visit has its session id, so the row matches nothing afterwards; removed by the site cascade",
	"botfilter_manual_holds":      "kept: an operator's record of a visit held by hand (migration 279), not collected data, like botfilter_releases; a reset deletes that visit's events and no later visit has its session id; removed by the site cascade",

	"bing_connections":           "kept: integration connection; the bing reset clears last_synced_at so the next tick re-fetches",
	"bunny_connections":          "kept: integration connection; the CDN reset requests a full re-sync on it",
	"site_connections":           "kept: a platform app's connection to the site (migration 318, the WordPress plugin), configuration and not collected data; a reset leaves the plugin connected, and the row goes with its revoke or the site cascade",
	"gsc_connections":            "kept: integration connection; the search_console reset clears its daily watermark and requests a full re-sync on it",
	"performance_config":         "kept: configuration",
	"uptime_monitors":            "kept: configuration; the uptime reset deletes its checks, daily stats and incidents by monitor_id",
	"uptime_maintenance_windows": "kept: configuration, the site's planned work (migration 315), like uptime_monitors; the checks it covered are kept as checks, so the uptime reset deletes them with the rest; removed by the site cascade",
	"uptime_status_pages":        "kept: configuration, the site's public status page settings (migration 324), like uptime_monitors; the page is drawn from the checks' history, which the uptime reset deletes; removed by the site cascade",
	"role_site_grants":           "kept: access control",
	"report_schedules":           "kept: configuration",
	"report_snapshots":           "kept: a frozen report the owner created and may have shared; the owner revokes it (revoked_at)",

	"api_key_usage":                 "kept: API-key accounting, under its own 90-day purge",
	"daystate_site_views":           "kept: day-state scheduling (when the site was last viewed), not collected data",
	"site_captures":                 "kept: a screenshot of the site's own page, not visitor data",
	"site_ingest_drops":             "kept: ingest-health counters of events never stored",
	"site_script_sightings":         "kept: hosts the site's tag ran on while its visits were refused (migration 290), an install hint from events never stored and not collected data, like site_ingest_drops, under its own 30-day purge; removed by the site cascade",
	"site_install_looks":            "kept: what the look before an install reminder found on the site's own homepage (migration 316), codes and hostnames and not collected data, replaced by each look and purged by the look job once the site has data or is 14 days old; removed by the site cascade",
	"site_install_episodes":         "kept: alert history",
	"site_page_decay_episodes":      "kept: alert history",
	"site_rejection_episodes":       "kept: alert history",
	"site_retention_state":          "kept: retention bookkeeping",
	"cerberus_session_hold_changes": "kept: migration 243's trigger writes one per change to cerberus_session_holds, the reset's deleteSiteHolds included; the holds mirror that drained them is deleted (Cerberus v2 PR 2: a reset takes ClickHouse's holds itself, eventstore.DeleteSiteHolds), so they wait for the previous filter's tables to be dropped with them",
	"event_deletions":               "kept: the record of event deletions (migrations 240, 241); once ClickHouse is the system of record an analytics reset WRITES one (reason site_reset) instead of deleting Postgres events, and internal/sitereset deletes against it",
	"demo_site_state":               "kept: the demo-site generator's cursor (migration 246), bookkeeping and not collected data; the demo site is read-only for its own team, so no member resets it",
	"barry_notes":                   "kept: the team's own notes about the site, context for Barry's answers and not collected data, like report_schedules (migration 267); removed by the site cascade",
	"site_dashboard_layouts":        "kept: how the team arranged the site's dashboard, configuration and not collected data, like saved_filters (migration 276); removed by the site cascade",
	"saved_filters":                 "kept: the team's own saved filter sets, configuration and not collected data, like report_schedules (migration 274); removed by the site cascade",
	"barry_memory_settings":         "kept: the site's memories switch, a team setting and not collected data, kept with the memories it governs (migration 271); removed by the site cascade",
}

// TestEverySiteKeyedTableIsClassifiedForReset reads the migrated schema rather than trusting a
// list, so a new site-keyed table cannot be added without someone deciding what a reset does with
// it. That is exactly the decision nobody made for ten rollup tables between 08-2026 and
// 06-10-2026 (PULSE-321, pulse-backend#1044): each was added without touching ResetSiteData, and
// an analytics reset left all of them behind.
//
// It covers tables with a site_id column. Tables keyed only through a parent (uptime_checks via
// uptime_monitors) are outside its reach; the module tests cover those.
func TestEverySiteKeyedTableIsClassifiedForReset(t *testing.T) {
	c := dbtesting.OpenDB(t)

	rows, err := c.DB().Query(`
		SELECT c.relname
		  FROM pg_attribute a
		  JOIN pg_class c ON c.oid = a.attrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE a.attname = 'site_id' AND NOT a.attisdropped
		   AND n.nspname = 'public' AND c.relkind IN ('r', 'p') AND NOT c.relispartition`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	present := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !present["events"] || len(present) < 20 {
		t.Fatalf("found %d site-keyed tables (events present: %v): the catalog query is not looking at the migrated schema, and the test would pass vacuously", len(present), present["events"])
	}

	fate := map[string]string{}
	for k, v := range siteKeyedTableFate {
		fate[k] = v
	}
	for _, table := range database.AnalyticsResetTables() {
		if prev, dup := fate[table]; dup {
			t.Errorf("%s is in database.AnalyticsResetTables() AND classified here as %q: list it in one place", table, prev)
		}
		fate[table] = "reset:analytics (AnalyticsResetTables)"
	}

	modules := map[string]bool{}
	for _, m := range database.AllResetModules {
		modules[string(m)] = true
	}

	var unclassified, stale []string
	for table := range present {
		if _, ok := fate[table]; !ok {
			unclassified = append(unclassified, table)
		}
	}
	for table, f := range fate {
		if !present[table] {
			stale = append(stale, table)
		}
		if !(strings.HasPrefix(f, "reset:") || strings.HasPrefix(f, "kept: ") || strings.HasPrefix(f, "gap:#")) {
			t.Errorf("%s: fate %q must start with reset:<module>, \"kept: <reason>\" or gap:#<issue>", table, f)
		}
		// A reset:<module> fate must name a module ResetSiteData accepts, or it records a reset
		// nobody can request.
		if rest, ok := strings.CutPrefix(f, "reset:"); ok {
			module, _, _ := strings.Cut(rest, " ")
			if !modules[module] {
				t.Errorf("%s: fate %q names module %q, which is not in database.AllResetModules", table, f, module)
			}
		}
	}
	sort.Strings(unclassified)
	sort.Strings(stale)
	for _, table := range unclassified {
		t.Errorf("site-keyed table %s is not classified: decide what a site reset does with it. If it is derived from events, add it to analyticsDerivedTables in sites.go; otherwise give it a fate in siteKeyedTableFate", table)
	}
	for _, table := range stale {
		t.Errorf("%s is classified but no longer exists (or lost its site_id): remove its entry", table)
	}
}

// The reset handler accepts exactly what ValidateResetModules accepts. bing joined the set with
// PULSE-324; the API must take it before any client sends it.
func TestValidateResetModulesAcceptsEveryModuleIncludingBing(t *testing.T) {
	names := make([]string, 0, len(database.AllResetModules))
	for _, m := range database.AllResetModules {
		names = append(names, string(m))
	}
	got, err := database.ValidateResetModules(names)
	if err != nil {
		t.Fatalf("ValidateResetModules(%v): %v", names, err)
	}
	if len(got) != len(names) {
		t.Fatalf("ValidateResetModules(%v) = %v, want every module back", names, got)
	}
	if got, err := database.ValidateResetModules([]string{"bing"}); err != nil || len(got) != 1 || got[0] != database.ResetModuleBing {
		t.Errorf(`ValidateResetModules(["bing"]) = %v, %v; want [bing]`, got, err)
	}
	if _, err := database.ValidateResetModules([]string{"bing_webmaster"}); err == nil {
		t.Error("ValidateResetModules accepted an unknown module")
	}
}
