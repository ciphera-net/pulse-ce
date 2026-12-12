package retention

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// * TestAPIKeyUsageRetentionWindow pins BOTH halves of the retention contract:
// * rows older than the window are deleted, and rows inside it are NOT.
// *
// * The second half is the one that matters. A purge test that only asserts "old
// * rows are gone" passes just as happily against a DELETE with no WHERE clause at
// * all, and the failure mode that costs a customer their breach-scoping trail is
// * exactly that: deleting too much, silently, on a table nobody reads until an
// * incident. So the fixture straddles the cutoff — two rows just inside, two well
// * outside, one an hour either side of the boundary — and every surviving row is
// * identified, not merely counted.
// *
// * DB-backed on purpose: the cutoff is compared by Postgres against a TIMESTAMPTZ
// * column, and the batching loop's termination condition is a real RowsAffected.
// * Neither is reproducible against a mocked store.
func TestAPIKeyUsageRetentionWindow(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	const retentionDays = 90

	orgID := dbtesting.SeedOrg(t, c)
	keyID := seedAPIKey(t, c, orgID)

	now := time.Now().UTC()
	cutoff := now.AddDate(0, 0, -retentionDays)

	// * age is relative to the cutoff: negative = older than the window (must be
	// * deleted), positive = inside the window (must survive).
	rows := []struct {
		name     string
		occurred time.Time
		survives bool
	}{
		{"a year old", now.AddDate(-1, 0, 0), false},
		{"a day past the cutoff", cutoff.Add(-24 * time.Hour), false},
		{"an hour past the cutoff", cutoff.Add(-time.Hour), false},
		{"an hour inside the cutoff", cutoff.Add(time.Hour), true},
		{"a day inside the cutoff", cutoff.Add(24 * time.Hour), true},
		{"recorded just now", now, true},
	}

	type seeded struct {
		id       int64
		name     string
		survives bool
	}
	var fixture []seeded
	wantSurvivors := 0
	for _, r := range rows {
		id := insertUsage(t, c, keyID, orgID, r.occurred)
		fixture = append(fixture, seeded{id: id, name: r.name, survives: r.survives})
		if r.survives {
			wantSurvivors++
		}
	}

	p := NewAPIKeyUsagePurger(c, time.Hour, retentionDays, nil)
	// * Force a batch size below the number of expired rows so the multi-batch loop
	// * is actually exercised — with the default 1000 this fixture would always be a
	// * single batch and the loop's termination condition would go untested.
	p.batchSize = 2

	p.purge(ctx)

	got := usageIDs(t, c, keyID)

	for _, f := range fixture {
		_, alive := got[f.id]
		switch {
		case f.survives && !alive:
			t.Errorf("row INSIDE the retention window was deleted: %q (id=%d, cutoff %s)",
				f.name, f.id, cutoff.Format(time.RFC3339))
		case !f.survives && alive:
			t.Errorf("row OLDER than the retention window survived: %q (id=%d, cutoff %s)",
				f.name, f.id, cutoff.Format(time.RFC3339))
		}
	}

	if len(got) != wantSurvivors {
		t.Errorf("surviving row count = %d, want %d", len(got), wantSurvivors)
	}
}

// * TestAPIKeyUsageRetentionDisabled: a non-positive window must keep everything.
// * The alternative reading of 0 — "retain for zero days" — would empty the table,
// * which is why the guard exists and why it is pinned.
func TestAPIKeyUsageRetentionDisabled(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	orgID := dbtesting.SeedOrg(t, c)
	keyID := seedAPIKey(t, c, orgID)

	old := insertUsage(t, c, keyID, orgID, time.Now().UTC().AddDate(-2, 0, 0))

	p := NewAPIKeyUsagePurger(c, time.Hour, 0, nil)
	p.purge(ctx)

	if got := usageIDs(t, c, keyID); len(got) != 1 {
		t.Fatalf("retention disabled: got %d rows, want 1 (id=%d)", len(got), old)
	}
}

// * seedAPIKey inserts the organization_roles + api_keys rows api_key_usage needs
// * for its FK, and returns the key ID. Cleanup order is deliberate: the key is
// * removed before the role, because api_keys.role_id is ON DELETE RESTRICT.
func seedAPIKey(t *testing.T, c *database.Client, orgID string) string {
	t.Helper()

	roleID := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO organization_roles (id, organization_id, name, slug, permissions)
		VALUES ($1, $2, 'Retention Test', $3, '{}')`,
		roleID, orgID, "retention-test-"+roleID,
	); err != nil {
		t.Fatalf("seed organization_roles: %v", err)
	}

	keyID := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO api_keys (
			id, organization_id, created_by_user_id, name, key_hash,
			key_prefix, key_last4, role_id, scope_all_sites, site_ids, expires_at
		) VALUES ($1, $2, $3, 'retention test key', $4, 'pulse_sk_test', 'abcd', $5, TRUE, '{}', NOW() + INTERVAL '30 days')`,
		keyID, orgID, uuid.New().String(), []byte(keyID), roleID,
	); err != nil {
		t.Fatalf("seed api_keys: %v", err)
	}

	t.Cleanup(func() {
		// * api_key_usage rows cascade from the key.
		_, _ = c.DB().Exec(`DELETE FROM api_keys WHERE id = $1`, keyID)
		_, _ = c.DB().Exec(`DELETE FROM organization_roles WHERE id = $1`, roleID)
	})

	return keyID
}

// * insertUsage writes one usage row at an explicit occurred_at (the production
// * insert path defaults it to NOW(), which cannot express an aged row).
func insertUsage(t *testing.T, c *database.Client, keyID, orgID string, occurredAt time.Time) int64 {
	t.Helper()

	var id int64
	err := c.DB().QueryRow(`
		INSERT INTO api_key_usage (api_key_id, organization_id, endpoint, status, occurred_at)
		VALUES ($1, $2, '/api/public/v1/sites', 200, $3)
		RETURNING id`,
		keyID, orgID, occurredAt,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert api_key_usage at %s: %v", occurredAt.Format(time.RFC3339), err)
	}
	return id
}

// * usageIDs returns the surviving usage row IDs for one key. Scoped to the key so
// * the assertions cannot be perturbed by anything else in a shared test database.
func usageIDs(t *testing.T, c *database.Client, keyID string) map[int64]struct{} {
	t.Helper()

	rows, err := c.DB().Query(`SELECT id FROM api_key_usage WHERE api_key_id = $1`, keyID)
	if err != nil {
		t.Fatalf("select api_key_usage: %v", err)
	}
	defer rows.Close()

	out := map[int64]struct{}{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan api_key_usage id: %v", err)
		}
		out[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate api_key_usage: %v", err)
	}
	return out
}
