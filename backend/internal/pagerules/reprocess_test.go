// Package pagerules_test (an EXTERNAL test package, deliberately not `package pagerules`) is
// where PULSE-128 adversarial review finding #7's second half lives: driving ActionKeep through
// the REAL pagerules.Reprocessor.Run, backed by a real database. internal/pagerules cannot import
// internal/database or internal/database/dbtesting from its own (white-box) test files —
// internal/database imports internal/pagerules for Site.ParsedPageRules and friends, so that
// would be a cycle. An external test package sidesteps it exactly the way Go intends.
package pagerules_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/pagerules"
)

func ensurePartitions(t *testing.T, c *database.Client) {
	t.Helper()
	for _, monthsAhead := range []int{-2, -1, 0} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create events partition (months_ahead=%d): %v", monthsAhead, err)
		}
	}
}

// ensurePartition creates one additional partition, for tests that need to seed an event further
// back than ensurePartitions' default -2..0 window (e.g. an 18-month-old row for a "keep forever"
// retention test).
func ensurePartition(t *testing.T, c *database.Client, monthsAhead int) {
	t.Helper()
	if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
		t.Fatalf("create events partition (months_ahead=%d): %v", monthsAhead, err)
	}
}

func seedPageview(t *testing.T, c *database.Client, siteID, path string, ts time.Time) string {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', $4, 'desktop', 'Firefox', $5, false)`,
		id, siteID, uuid.New().String(), path, ts,
	)
	if err != nil {
		t.Fatalf("seed pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
	return id
}

// TestReprocessorRunActionKeepPinsPathVerbatim pins PULSE-128 adversarial review finding #7:
// UpdateSiteHandler already validates a "keep" rule at the API layer (see
// internal/api/sites_page_rules_test.go for that half) — this is the other half, that
// pagerules.Reprocessor.Run itself actually HONOURS a "keep" rule end to end against a real
// database, and specifically that it wins over shape auto-grouping. "/products/123456" is a
// number-shaped child pagerules.AutoGroup would ordinarily group into "/products/:id" (asserted
// below as a sanity check on the fixture); with a "keep" rule matching it and autoGroup=true, the
// stored path must survive VERBATIM.
func TestReprocessorRunActionKeepPinsPathVerbatim(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)

	const path = "/products/123456"

	// * Sanity check on the fixture: without a keep rule, shape auto-grouping WOULD rewrite this
	// * path. If this ever stops being true (e.g. the numeric-id heuristic changes), the test
	// * below would pass for the wrong reason — pin it explicitly.
	if grouped, didGroup := pagerules.AutoGroup(path); !didGroup || grouped != "/products/:id" {
		t.Fatalf("fixture assumption broken: AutoGroup(%q) = (%q, %v), want (/products/:id, true)", path, grouped, didGroup)
	}

	now := time.Now().UTC()
	eventID := seedPageview(t, c, site.ID, path, now)

	rules := []pagerules.Rule{{Type: "keep", Pattern: "/products/*"}}
	reprocessor := pagerules.NewReprocessor(c.DB())
	reprocessor.Run(ctx, site.ID, rules, true /* autoGroup */, nil, 6)

	var storedPath string
	var rawPath *string
	var excluded bool
	if err := c.DB().QueryRow(`SELECT path, raw_path, excluded FROM events WHERE id = $1`, eventID).
		Scan(&storedPath, &rawPath, &excluded); err != nil {
		t.Fatalf("read event: %v", err)
	}
	if storedPath != path {
		t.Errorf("path = %q, want %q verbatim — a keep rule must win over autoGroup", storedPath, path)
	}
	if rawPath != nil {
		t.Errorf("raw_path = %q, want nil — keep never records a raw path (nothing was grouped)", *rawPath)
	}
	if excluded {
		t.Error("excluded = true, want false")
	}
}

// TestReprocessorRunKeepForeverReachesOldEvents pins PULSE-128 adversarial review finding #1's
// pagerules.Reprocessor.Run half: data_retention_months == 0 means "keep forever"
// (database.Site.DataRetentionMonths' own contract), so a reprocess pass with retentionMonths=0
// must still rewrite an event far outside any FINITE retention window — here, 18 months old.
// Before the fix, Run computed `cutoff := time.Now().AddDate(0, -retentionMonths, 0)`, and
// AddDate(0, -0, 0) is just time.Now(): the cutoff silently collapsed to "today", so this
// 18-month-old row's timestamp was always < cutoff and the WHERE clause never selected it — the
// automatic reprocess was a permanent no-op for every "keep forever" site.
func TestReprocessorRunKeepForeverReachesOldEvents(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	ensurePartition(t, c, -18)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)

	old := time.Now().UTC().AddDate(0, -18, 0)
	eventID := seedPageview(t, c, site.ID, "/admin/secret-panel", old)

	rules := []pagerules.Rule{{Type: "exclude", Pattern: "/admin/**"}}
	reprocessor := pagerules.NewReprocessor(c.DB())
	reprocessor.Run(ctx, site.ID, rules, false /* autoGroup */, nil, 0 /* data_retention_months: keep forever */)

	var excluded bool
	if err := c.DB().QueryRow(`SELECT excluded FROM events WHERE id = $1`, eventID).Scan(&excluded); err != nil {
		t.Fatalf("read event: %v", err)
	}
	if !excluded {
		t.Fatalf("excluded = false, want true — retentionMonths=0 (\"keep forever\") must reprocess an " +
			"18-month-old event, not just today's; a cutoff that collapsed to now() would silently skip it")
	}
}
