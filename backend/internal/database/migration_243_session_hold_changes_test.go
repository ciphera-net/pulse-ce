package database_test

// Migration 243 records every change to a session hold (Phase 4 §4A.15): a trigger on
// cerberus_session_holds writes one cerberus_session_hold_changes row per changed hold, in the writing
// transaction, with the range the hold had before the change, whichever path changed it — the
// session-holds carrier (internal/holdsmirror) copies the holds to ClickHouse from those records once
// pulse-cdc is retired. These tests prove the record follows every kind of change (the site's cascade
// included), never appears for a rolled-back change, and that the migration gives up on a busy holds
// table instead of queueing every conviction behind it.

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

type holdChange struct {
	session           string
	oldFirst, oldLast sql.NullTime
}

func holdChanges(t *testing.T, c *database.Client, siteID string) []holdChange {
	t.Helper()
	rows, err := c.DB().Query(`SELECT session_id, old_first_at, old_last_at FROM cerberus_session_hold_changes WHERE site_id = $1 ORDER BY id`, siteID)
	if err != nil {
		t.Fatalf("read cerberus_session_hold_changes: %v", err)
	}
	defer rows.Close()
	var out []holdChange
	for rows.Next() {
		var h holdChange
		if err := rows.Scan(&h.session, &h.oldFirst, &h.oldLast); err != nil {
			t.Fatal(err)
		}
		out = append(out, h)
	}
	return out
}

func TestHoldChangeIsRecordedByEveryWrite(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM cerberus_session_holds WHERE site_id = $1`, site.ID)
		_, _ = c.DB().Exec(`DELETE FROM cerberus_session_hold_changes WHERE site_id = $1`, site.ID)
	})
	t0 := time.Date(2026, 10, 11, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	verdict := uuid.NewString()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := c.DB().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	exec(`INSERT INTO cerberus_session_holds (site_id, session_id, verdict_id, first_at, last_at) VALUES ($1, 's1', $2, $3, $3)`, site.ID, verdict, t0)
	exec(`UPDATE cerberus_session_holds SET last_at = $2 WHERE site_id = $1 AND session_id = 's1'`, site.ID, t1)
	exec(`DELETE FROM cerberus_session_holds WHERE site_id = $1 AND session_id = 's1'`, site.ID)
	// A rolled-back change records nothing.
	tx, err := c.DB().Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO cerberus_session_holds (site_id, session_id, verdict_id, first_at, last_at) VALUES ($1, 'rolled', $2, $3, $3)`, site.ID, verdict, t0); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()

	got := holdChanges(t, c, site.ID)
	if len(got) != 3 {
		t.Fatalf("%d records, want 3 (insert, update, delete; nothing for the rolled-back insert): %+v", len(got), got)
	}
	if got[0].session != "s1" || got[0].oldFirst.Valid || got[0].oldLast.Valid {
		t.Errorf("insert: %+v, want s1 with no old range", got[0])
	}
	if !got[1].oldFirst.Valid || !got[1].oldFirst.Time.Equal(t0) || !got[1].oldLast.Time.Equal(t0) {
		t.Errorf("update: %+v, want the old range [%s, %s]", got[1], t0, t0)
	}
	if !got[2].oldFirst.Valid || !got[2].oldFirst.Time.Equal(t0) || !got[2].oldLast.Time.Equal(t1) {
		t.Errorf("delete: %+v, want the deleted hold's range [%s, %s]", got[2], t0, t1)
	}

	// The cascade from deleting the site records every hold it deletes, and outlives the site.
	exec(`INSERT INTO cerberus_session_holds (site_id, session_id, verdict_id, first_at, last_at) VALUES ($1, 's2', $2, $3, $4)`, site.ID, verdict, t0, t1)
	exec(`DELETE FROM cerberus_session_hold_changes WHERE site_id = $1`, site.ID)
	if err := c.DeleteSite(context.Background(), site.ID); err != nil {
		t.Fatalf("DeleteSite: %v", err)
	}
	got = holdChanges(t, c, site.ID)
	if len(got) != 1 || got[0].session != "s2" || !got[0].oldLast.Time.Equal(t1) {
		t.Fatalf("after the site's deletion: %+v, want one record of s2's deleted hold", got)
	}
}

func migration243SQL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/243_session_hold_changes.sql")
	if err != nil {
		t.Fatalf("read migration 243: %v", err)
	}
	s := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if n := strings.Count(s, want); n != 1 {
		t.Fatalf("migration 243: expected exactly one %q, found %d", want, n)
	}
	if strings.Index(s, want) > strings.Index(s, "\nCREATE TRIGGER cerberus_session_holds_record_change") {
		t.Fatalf("migration 243: the lock_timeout must be set before the trigger is created")
	}
	return strings.Replace(s, want, "SET LOCAL lock_timeout = '1s';", 1)
}

// CREATE TRIGGER takes SHARE ROW EXCLUSIVE on cerberus_session_holds, which waits for any open
// transaction that wrote a hold. Behind one, the migration must give up after its lock_timeout,
// leaving nothing half-made; uncontended it applies, and the rollback file is its inverse.
func TestMigration243GivesUpOnABusyHoldsTableAndRollsBack(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	triggerExists := func() bool {
		var n int
		if err := c.DB().QueryRow(`SELECT count(*) FROM pg_trigger WHERE tgname = 'cerberus_session_holds_record_change' AND tgrelid = 'cerberus_session_holds'::regclass`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	sqlText := migration243SQL(t)
	// Whatever happens below, leave the migration applied: the other tests rely on it.
	t.Cleanup(func() {
		tx, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Errorf("re-apply after the rollback test: %v", err)
			return
		}
		if _, err := tx.ExecContext(ctx, sqlText); err != nil {
			_ = tx.Rollback()
			t.Errorf("re-apply after the rollback test: %v", err)
			return
		}
		_ = tx.Commit()
		_, _ = c.DB().Exec(`DELETE FROM cerberus_session_holds WHERE site_id = $1`, site.ID)
		_, _ = c.DB().Exec(`DELETE FROM cerberus_session_hold_changes WHERE site_id = $1`, site.ID)
	})

	rollback, err := os.ReadFile("../../migrations/rollback/243_rollback_session_hold_changes.sql")
	if err != nil {
		t.Fatalf("read rollback 243: %v", err)
	}
	conn, err := c.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, string(rollback)); err != nil {
		t.Fatalf("rollback 243: %v", err)
	}
	_, _ = conn.ExecContext(ctx, `RESET lock_timeout`)
	_ = conn.Close()
	var reg *string
	if err := c.DB().QueryRow(`SELECT to_regclass('cerberus_session_hold_changes')::text`).Scan(&reg); err != nil || reg != nil || triggerExists() {
		t.Fatalf("after the rollback: table %v, trigger %v; want neither", reg, triggerExists())
	}

	// A writer holds the holds table (ROW EXCLUSIVE, what any open conviction holds).
	writer, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if _, err := writer.ExecContext(ctx, `INSERT INTO cerberus_session_holds (site_id, session_id, verdict_id, first_at, last_at) VALUES ($1, 'busy', $2, now(), now())`, site.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, sqlText)
	_ = tx.Rollback()
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "55P03" {
		t.Fatalf("migration 243 behind a hold writer: err %v; want lock_not_available (55P03) after its lock_timeout", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("gave up after %v; want about its 1 s lock_timeout", took)
	}
	if triggerExists() {
		t.Fatal("the timed-out migration left the trigger behind")
	}
	_ = writer.Rollback()

	tx, err = c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, sqlText); err != nil {
		_ = tx.Rollback()
		t.Fatalf("uncontended migration 243: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !triggerExists() {
		t.Fatal("migration 243 applied without its trigger")
	}
}
