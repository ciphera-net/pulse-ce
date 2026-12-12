package journeys

// Cut gate 9b (an internal note §4A.14): the producer's site
// discovery on both engines. Env: TEST_DATABASE_URL, TEST_CLICKHOUSE_ADDR, CLICKHOUSE_USERNAME/
// PASSWORD (the production-shaped pulse_dashboard reader), CLICKHOUSE_TEST_WRITER_USERNAME/PASSWORD
// (fixture loading). CI: cdc-test.yml's chdash-equivalence step.

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestSiteDiscoveryIsTheSameOnBothEngines: on the same traffic (each Postgres row copied into
// pulse.events as pulse-cdc writes it) the ClickHouse arm schedules exactly the sites the Postgres
// probe schedules: a plain site, a site whose rows are all excluded or convicted, a soft-deleted
// site, a site whose only row is months old, a site with rows in two partitions — and not a site
// with no event. Then the cases only ClickHouse can see after the cut: a site whose rows were written
// after it (none in Postgres) IS scheduled; a site whose rows were all deleted (lightweight DELETE) or
// whose only row is a tombstone is not; and a site ClickHouse still holds rows for but `sites` no
// longer has is not. After the cut the Postgres leaf is never the answer: with the surface off the
// discovery is refused.
//
// MUTATION CHECKS: activeSiteIDsEver calling the Postgres leaf only (the post-cut site is never
// scheduled); the ClickHouse arm not filtered to `sites` (the deleted site is scheduled); the
// statement without `_deleted = 0` (the tombstone-only site is scheduled).
func TestSiteDiscoveryIsTheSameOnBothEngines(t *testing.T) {
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping the ClickHouse site discovery test")
	}
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)
	now := time.Now().UTC()
	prevMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
	for _, monthsAhead := range []int{-2, -1, 0} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create partition: %v", err)
		}
	}

	ch, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: "pulse",
		Username: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	version := uint64(now.UnixNano())
	chRow := func(siteID string, ts time.Time, deleted uint8, excluded bool, verdict *string) {
		t.Helper()
		version++
		var v any
		if verdict != nil {
			v = *verdict
		}
		if err := ch.Exec(ctx, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded, cerberus_verdict_id, _version, _deleted)
			VALUES (?, ?, ?, 'pageview', '/', 'desktop', ?, ?, ?, ?, ?)`,
			uuid.New(), uuid.MustParse(siteID), uuid.NewString(), ts, excluded, v, version, deleted); err != nil {
			t.Fatalf("seed pulse.events: %v", err)
		}
	}
	// pg writes one Postgres row and its ClickHouse copy (the same traffic on both engines).
	pg := func(siteID string, ts time.Time, excluded bool, verdict *string) {
		t.Helper()
		if _, err := c.DB().Exec(`INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded, cerberus_verdict_id)
			VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4, $5, $6)`, uuid.NewString(), siteID, uuid.NewString(), ts, excluded, verdict); err != nil {
			t.Fatalf("seed events: %v", err)
		}
		chRow(siteID, ts, 0, excluded, verdict)
	}
	seed := func() string { return dbtesting.SeedSite(t, c, org).ID }

	normal := seed()
	pg(normal, now.Add(-2*time.Hour), false, nil)
	excludedOrConvicted := seed()
	verdict := uuid.NewString()
	if _, err := c.DB().Exec(`INSERT INTO cerberus_verdicts (id, subject_kind, subject_key, scope_site_id, state, strength, evidence_from, evidence_to, enforce_from, expires_at)
		VALUES ($1, 'session', 's', $2, 'active', 'strong', now(), now(), now(), now() + interval '1 day')`, verdict, excludedOrConvicted); err != nil {
		t.Fatalf("seed verdict: %v", err)
	}
	pg(excludedOrConvicted, now.Add(-2*time.Hour), true, nil)
	pg(excludedOrConvicted, now.Add(-time.Hour), false, &verdict)
	softDeleted := seed()
	pg(softDeleted, now.Add(-2*time.Hour), false, nil)
	if _, err := c.DB().Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, softDeleted); err != nil {
		t.Fatal(err)
	}
	longAgo := seed()
	pg(longAgo, prevMonth.AddDate(0, 0, -20), false, nil)
	twoPartitions := seed()
	pg(twoPartitions, prevMonth.AddDate(0, 0, 1), false, nil)
	pg(twoPartitions, now.Add(-2*time.Hour), false, nil)
	noEvents := seed()

	// Only ClickHouse can tell these apart.
	postCut := seed() // its rows were written after the cut: none in Postgres
	chRow(postCut, now.Add(-time.Minute), 0, false, nil)
	allDeleted := seed() // every row removed by a lightweight DELETE (retention, a site reset)
	chRow(allDeleted, now.Add(-time.Hour), 0, false, nil)
	if err := ch.Exec(ctx, `DELETE FROM pulse.events WHERE site_id = ? SETTINGS lightweight_deletes_sync = 2`, uuid.MustParse(allDeleted)); err != nil {
		t.Fatalf("lightweight delete: %v", err)
	}
	tombstoneOnly := seed() // its only stored version is a tombstone
	chRow(tombstoneOnly, now.Add(-time.Hour), 1, false, nil)
	goneFromSites := uuid.NewString() // rows in ClickHouse, no `sites` row (waiting for the deletion worker)
	chRow(goneFromSites, now.Add(-time.Hour), 0, false, nil)

	fixture := []string{normal, excludedOrConvicted, softDeleted, longAgo, twoPartitions, noEvents, postCut, allDeleted, tombstoneOnly, goneFromSites}
	t.Cleanup(func() {
		for _, id := range fixture {
			_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, id)
			_ = ch.Exec(context.Background(), `DELETE FROM pulse.events WHERE site_id = ?`, uuid.MustParse(id))
		}
		_, _ = c.DB().Exec(`DELETE FROM cerberus_verdicts WHERE id = $1`, verdict)
	})

	reader, err := chdash.NewClient(ctx, chdash.Config{PreCutWatermark: precut.Watermark, Addr: []string{addr}, Database: "pulse",
		Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD"),
		MaxOpenConns: 2, MaxIdleConns: 2, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	reader.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !reader.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	database.SetEventSitesCHArm(reader.EventSitesCHArm(10 * time.Second))
	t.Cleanup(func() { database.SetEventSitesCHArm(nil) })
	route := func(mode config.CHReadMode) {
		database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: reader,
			Surfaces: map[string]config.CHReadMode{database.CHJourneysSurface: mode}}))
	}
	t.Cleanup(func() { database.SetCHReadModeResolver(nil) })
	discover := func() (map[string]bool, error) {
		got, err := activeSiteIDsEver(ctx, c)
		set := map[string]bool{}
		for _, id := range got {
			set[id] = true
		}
		return set, err
	}

	route(config.CHReadOff)
	onPG, err := discover()
	if err != nil {
		t.Fatalf("Postgres discovery: %v", err)
	}
	route(config.CHReadOn)
	onCH, err := discover()
	if err != nil {
		t.Fatalf("ClickHouse discovery: %v", err)
	}
	for _, id := range []string{normal, excludedOrConvicted, softDeleted, longAgo, twoPartitions, noEvents} {
		if onPG[id] != onCH[id] {
			t.Errorf("site %s: Postgres scheduled=%v, ClickHouse scheduled=%v on the same traffic", id, onPG[id], onCH[id])
		}
	}
	for _, id := range []string{normal, excludedOrConvicted, softDeleted, longAgo, twoPartitions} {
		if !onCH[id] {
			t.Errorf("site %s with events not scheduled by ClickHouse", id)
		}
	}
	if onCH[noEvents] {
		t.Error("a site with no event was scheduled")
	}
	if !onCH[postCut] {
		t.Error("a site whose rows were written after the cut was not scheduled: its flows would never be computed")
	}
	if onPG[postCut] {
		t.Error("the Postgres probe found the post-cut site; the fixture is wrong")
	}
	if onCH[allDeleted] || onCH[tombstoneOnly] {
		t.Errorf("deleted rows scheduled a site: lightweight-deleted %v, tombstone-only %v", onCH[allDeleted], onCH[tombstoneOnly])
	}
	if onCH[goneFromSites] {
		t.Error("a site no longer in `sites` was scheduled")
	}

	// After the cut: ClickHouse with the surface on, refused (never Postgres) with it off.
	database.SetPostgresEventsRetired(true)
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })
	if got, err := discover(); err != nil || !got[postCut] {
		t.Fatalf("after the cut, surface on: %v (post-cut site scheduled %v); want ClickHouse's answer", err, got[postCut])
	}
	route(config.CHReadOff)
	if _, err := discover(); !errors.Is(err, database.ErrPostgresEventsRetired) {
		t.Fatalf("after the cut, surface off: %v; want the Postgres leaf refused", err)
	}
}
