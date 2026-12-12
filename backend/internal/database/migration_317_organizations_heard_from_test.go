package database_test

// Migration 317 adds organizations.heard_from, heard_from_other and heard_from_at ("How did you hear about Pulse?",
// rulings R166 to R169) and stamps every team that exists when it runs not_asked, so no team created before the deploy
// is ever asked. The first test reads the two files (no database: it runs in the unit step too); the others need a test
// database (ci/selectors/test/integration/internal/database/heard-from-317.txt).

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

const (
	migration317File = "../../migrations/317_organizations_heard_from.sql"
	rollback317File  = "../../migrations/rollback/317_rollback_organizations_heard_from.sql"
)

// TestMigration317FilesAreTheColumnsTheBackfillTheChecksAndTheirInverse: the migration bounds its lock first, adds three
// nullable columns with no default (a team created after it starts with an open question), stamps not_asked on every
// team with no outcome and never on one that has one, then puts the three CHECKs in place, each after a drop of the same
// name; its list of outcomes is the code's. The rollback drops the CHECKs and the three columns and nothing else.
//
// MUST FAIL ON: the backfill missing, or one that overwrites an outcome (no IS NULL guard); a DEFAULT on a column; the
// lock bound after the ALTER; a CHECK that lets an answer the code does not know in, or keeps one out; a rollback that
// drops anything else.
func TestMigration317FilesAreTheColumnsTheBackfillTheChecksAndTheirInverse(t *testing.T) {
	quoted := make([]string, 0, len(database.HeardFromOutcomes()))
	for _, o := range database.HeardFromOutcomes() {
		quoted = append(quoted, "'"+o+"'")
	}
	for _, f := range []struct {
		path string
		want []string
	}{
		{migration317File, []string{
			"SET LOCAL lock_timeout = '5s'",
			"ALTER TABLE organizations ADD COLUMN IF NOT EXISTS heard_from TEXT, ADD COLUMN IF NOT EXISTS heard_from_other TEXT, ADD COLUMN IF NOT EXISTS heard_from_at TIMESTAMPTZ",
			"UPDATE organizations SET heard_from = 'not_asked', heard_from_at = now() WHERE heard_from_at IS NULL",
			"ALTER TABLE organizations DROP CONSTRAINT IF EXISTS organizations_heard_from_check",
			"ALTER TABLE organizations ADD CONSTRAINT organizations_heard_from_check CHECK (heard_from IN (" + strings.Join(quoted, ", ") + "))",
			"ALTER TABLE organizations DROP CONSTRAINT IF EXISTS organizations_heard_from_at_check",
			"ALTER TABLE organizations ADD CONSTRAINT organizations_heard_from_at_check CHECK ((heard_from IS NULL) = (heard_from_at IS NULL))",
			"ALTER TABLE organizations DROP CONSTRAINT IF EXISTS organizations_heard_from_other_check",
			"ALTER TABLE organizations ADD CONSTRAINT organizations_heard_from_other_check CHECK (heard_from_other IS NULL OR (heard_from IS NOT DISTINCT FROM 'other' AND char_length(heard_from_other) BETWEEN 1 AND 200))",
		}},
		{rollback317File, []string{
			"SET LOCAL lock_timeout = '5s'",
			"ALTER TABLE organizations DROP CONSTRAINT IF EXISTS organizations_heard_from_other_check",
			"ALTER TABLE organizations DROP CONSTRAINT IF EXISTS organizations_heard_from_at_check",
			"ALTER TABLE organizations DROP CONSTRAINT IF EXISTS organizations_heard_from_check",
			"ALTER TABLE organizations DROP COLUMN IF EXISTS heard_from_at, DROP COLUMN IF EXISTS heard_from_other, DROP COLUMN IF EXISTS heard_from",
		}},
	} {
		if got, want := strings.Join(sqlStatements(t, f.path), ";\n"), strings.Join(f.want, ";\n"); got != want {
			t.Errorf("%s holds:\n%s\nwant:\n%s", f.path, got, want)
		}
	}
	if database.HeardFromOtherMaxChars != 200 {
		t.Errorf("HeardFromOtherMaxChars = %d, want the CHECK's 200", database.HeardFromOtherMaxChars)
	}
}

// heardFromRow is a team's three columns.
type heardFromRow struct {
	answer, other sql.NullString
	at            sql.NullTime
}

func readHeardFrom(t *testing.T, q rowQuerier, id string) heardFromRow {
	t.Helper()
	var r heardFromRow
	if err := q.QueryRowContext(context.Background(),
		`SELECT heard_from, heard_from_other, heard_from_at FROM organizations WHERE id = $1`, id,
	).Scan(&r.answer, &r.other, &r.at); err != nil {
		t.Fatalf("read the answer of %s: %v", id, err)
	}
	return r
}

// TestMigration317StampsEveryTeamNotAskedAndLeavesNewTeamsOpen replays the deploy in transactions that are rolled back,
// so the shared database keeps what it had. From the schema before 317 (the rollback file run first, which must leave
// no column and no CHECK), the migration stamps every team not_asked with its own now(), the columns are nullable and
// have no default, and a team inserted after it the way insertOrganizationWithOwnerTx inserts one starts with an open
// question. Run again over the columns, it keeps every recorded outcome, words included.
//
// MUST FAIL ON: the backfill missing (a team from before the deploy would be asked); a DEFAULT on a column (a new team
// would never be asked); a backfill that overwrites an answer; a rollback that leaves a column or a CHECK.
func TestMigration317StampsEveryTeamNotAskedAndLeavesNewTeamsOpen(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	migration, err := os.ReadFile(migration317File)
	if err != nil {
		t.Fatal(err)
	}
	rollback, err := os.ReadFile(rollback317File)
	if err != nil {
		t.Fatal(err)
	}
	// begin opens a transaction that is rolled back when t (a subtest) ends, so the next one does not wait on its lock.
	begin := func(t *testing.T) *sql.Tx {
		t.Helper()
		tx, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		return tx
	}

	answered := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	open, withWords := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
	if _, err := c.DB().ExecContext(ctx, `
		UPDATE organizations SET heard_from = 'other', heard_from_other = 'A newsletter', heard_from_at = $2 WHERE id = $1`,
		withWords, answered); err != nil {
		t.Fatalf("record an answer: %v", err)
	}
	// SeedOrg inserts without the columns, as a team is created after the deploy.
	if got := readHeardFrom(t, c.DB(), open); got.answer.Valid || got.at.Valid {
		t.Fatalf("a team created after migration 317 reads (%q, %v), want an open question: a column has a default", got.answer.String, got.at.Time)
	}

	t.Run("from the schema before 317", func(t *testing.T) {
		tx := begin(t)
		if _, err := tx.ExecContext(ctx, string(rollback)); err != nil {
			t.Fatalf("rollback 317: %v", err)
		}
		var columns, checks int
		if err := tx.QueryRowContext(ctx, `
			SELECT (SELECT count(*) FROM information_schema.columns
			         WHERE table_schema = current_schema() AND table_name = 'organizations' AND column_name LIKE 'heard_from%'),
			       (SELECT count(*) FROM pg_constraint WHERE conrelid = 'organizations'::regclass AND conname LIKE 'organizations_heard_from%')`,
		).Scan(&columns, &checks); err != nil {
			t.Fatal(err)
		}
		if columns != 0 || checks != 0 {
			t.Fatalf("after the rollback %d column(s) and %d CHECK(s) are still there", columns, checks)
		}
		if _, err := tx.ExecContext(ctx, string(migration)); err != nil {
			t.Fatalf("migration 317: %v", err)
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT column_name, is_nullable, data_type, column_default FROM information_schema.columns
			 WHERE table_schema = current_schema() AND table_name = 'organizations' AND column_name LIKE 'heard_from%'
			 ORDER BY column_name`)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var name, nullable, dataType string
			var def sql.NullString
			if err := rows.Scan(&name, &nullable, &dataType, &def); err != nil {
				t.Fatal(err)
			}
			if nullable != "YES" || def.Valid {
				t.Errorf("%s is (nullable %s, default %q), want nullable with no default", name, nullable, def.String)
			}
			got = append(got, name+" "+dataType)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if strings.Join(got, ", ") != "heard_from text, heard_from_at timestamp with time zone, heard_from_other text" {
			t.Errorf("columns = %v", got)
		}
		var now time.Time
		var teams, notStamped int
		if err := tx.QueryRowContext(ctx, `
			SELECT now(), count(*), count(*) FILTER (WHERE heard_from IS DISTINCT FROM 'not_asked' OR heard_from_other IS NOT NULL
			                                           OR heard_from_at IS DISTINCT FROM now())
			  FROM organizations`,
		).Scan(&now, &teams, &notStamped); err != nil {
			t.Fatalf("count the stamps: %v", err)
		}
		if teams < 2 || notStamped != 0 {
			t.Errorf("after the migration %d of %d teams are not stamped not_asked at the migration's now() %v, want none", notStamped, teams, now)
		}
		after := uuid.New().String()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO organizations (id, name, slug, created_at, updated_at) VALUES ($1, 'After 317', $2, NOW(), NOW())`,
			after, after); err != nil {
			t.Fatalf("create a team after the migration: %v", err)
		}
		if got := readHeardFrom(t, tx, after); got.answer.Valid || got.other.Valid || got.at.Valid {
			t.Errorf("a team created after the migration reads (%q, %q, %v), want an open question", got.answer.String, got.other.String, got.at.Time)
		}
	})

	t.Run("run again", func(t *testing.T) {
		tx := begin(t)
		if _, err := tx.ExecContext(ctx, string(migration)); err != nil {
			t.Fatalf("migration 317 again: %v", err)
		}
		got := readHeardFrom(t, tx, withWords)
		if got.answer.String != "other" || got.other.String != "A newsletter" || !got.at.Time.Equal(answered) {
			t.Errorf("a second run changed a recorded answer: (%q, %q, %v), want (other, A newsletter, %v)", got.answer.String, got.other.String, got.at.Time, answered)
		}
	})

	// Both transactions are rolled back: the shared database's teams read what they did before.
	if got := readHeardFrom(t, c.DB(), withWords); got.answer.String != "other" || !got.at.Time.Equal(answered) {
		t.Errorf("after the test the answered team reads (%q, %v), want (other, %v)", got.answer.String, got.at.Time, answered)
	}
	if got := readHeardFrom(t, c.DB(), open); got.answer.Valid || got.at.Valid {
		t.Errorf("after the test the open team reads (%q, %v), want an open question", got.answer.String, got.at.Time)
	}
}

// TestMigration317ChecksHoldTheOutcome writes to one team in a transaction that is rolled back, each refused write
// inside its own savepoint: every outcome the code knows is accepted, with its time; anything else is refused by the
// CHECKs: an unknown outcome, an outcome without its time or a time without an outcome, words with another answer or
// with none, empty words, 201 characters. 200 two-byte characters (400 bytes) are accepted: the limit counts characters.
//
// MUST FAIL ON: a CHECK missing or looser than the code's rules; a limit in bytes; the code's list of outcomes and the
// CHECK's apart.
func TestMigration317ChecksHoldTheOutcome(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	team := dbtesting.SeedOrg(t, c)
	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	set := func(answer, other, at any) error {
		if _, err := tx.ExecContext(ctx, `SAVEPOINT heard_from_check`); err != nil {
			t.Fatal(err)
		}
		_, err := tx.ExecContext(ctx, `UPDATE organizations SET heard_from = $2, heard_from_other = $3, heard_from_at = $4 WHERE id = $1`,
			team, answer, other, at)
		if err != nil {
			if _, rb := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT heard_from_check`); rb != nil {
				t.Fatal(rb)
			}
		}
		return err
	}
	now := time.Now()
	for _, o := range database.HeardFromOutcomes() {
		if err := set(o, nil, now); err != nil {
			t.Errorf("the outcome %q is refused: %v", o, err)
		}
	}
	if err := set(database.HeardFromOther, strings.Repeat("é", 200), now); err != nil {
		t.Errorf("200 two-byte characters under Other are refused: %v", err)
	}
	if err := set(nil, nil, nil); err != nil {
		t.Errorf("an open question is refused: %v", err)
	}
	for name, w := range map[string][3]any{
		"an unknown outcome":           {"radio", nil, now},
		"an outcome without its time":  {"x", nil, nil},
		"a time without an outcome":    {nil, nil, now},
		"words with another answer":    {"x", "a friend", now},
		"words with no answer":         {nil, "a friend", nil},
		"empty words under Other":      {"other", "", now},
		"201 characters under Other":   {"other", strings.Repeat("é", 201), now},
		"the open-question column key": {"not_answered", nil, now},
	} {
		err := set(w[0], w[1], w[2])
		var pqErr interface{ SQLState() string }
		if err == nil {
			t.Errorf("%s is accepted", name)
		} else if !errors.As(err, &pqErr) || pqErr.SQLState() != "23514" {
			t.Errorf("%s is refused with %v, want a CHECK violation (23514)", name, err)
		}
	}
}

// TestRecordHeardFrom_TheFirstOutcomeStands: on a test database, eight answers sent at once for one team record exactly
// one, and the seven others are ErrHeardFromAlreadyRecorded; the stored answer is the one recorded, with its words and
// time. A team that does not exist is found false with no error; a team older than the question (not_asked) refuses an
// answer and keeps not_asked; a skip is recorded with no words.
//
// MUST FAIL ON: a write without the compare-and-set (a later answer replaces the first); two answers both recorded; a
// missing team reported as recorded or as already answered.
func TestRecordHeardFrom_TheFirstOutcomeStands(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	team := dbtesting.SeedOrg(t, c)

	answers := []string{database.HeardFromGoogleSearch, database.HeardFromGoogleAd, database.HeardFromX, database.HeardFromLinkedIn,
		database.HeardFromFriend, database.HeardFromDirectory, database.HeardFromAIAssistant, database.HeardFromOther}
	var wg sync.WaitGroup
	results := make([]error, len(answers))
	found := make([]bool, len(answers))
	words := "From a newsletter"
	for i, a := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var other *string
			if a == database.HeardFromOther {
				other = &words
			}
			found[i], results[i] = c.RecordHeardFrom(ctx, team, a, other)
		}()
	}
	wg.Wait()
	winner := -1
	for i, err := range results {
		switch {
		case !found[i]:
			t.Errorf("answer %q: the team was not found", answers[i])
		case err == nil && winner >= 0:
			t.Errorf("both %q and %q were recorded", answers[winner], answers[i])
		case err == nil:
			winner = i
		case !errors.Is(err, database.ErrHeardFromAlreadyRecorded):
			t.Errorf("answer %q: %v, want ErrHeardFromAlreadyRecorded", answers[i], err)
		}
	}
	if winner < 0 {
		t.Fatalf("no answer was recorded: %v", results)
	}
	got := readHeardFrom(t, c.DB(), team)
	wantWords := answers[winner] == database.HeardFromOther
	if got.answer.String != answers[winner] || got.other.Valid != wantWords || (wantWords && got.other.String != words) || !got.at.Valid {
		t.Errorf("stored (%q, %q, at %v), want the recorded %q", got.answer.String, got.other.String, got.at.Valid, answers[winner])
	}

	if ok, err := c.RecordHeardFrom(ctx, uuid.New().String(), database.HeardFromX, nil); ok || err != nil {
		t.Errorf("a team that does not exist: (%v, %v), want (false, nil)", ok, err)
	}

	older := dbtesting.SeedOrg(t, c)
	if _, err := c.DB().ExecContext(ctx, `UPDATE organizations SET heard_from = 'not_asked', heard_from_at = NOW() WHERE id = $1`, older); err != nil {
		t.Fatal(err)
	}
	if ok, err := c.RecordHeardFrom(ctx, older, database.HeardFromX, nil); !ok || !errors.Is(err, database.ErrHeardFromAlreadyRecorded) {
		t.Errorf("a team older than the question: (%v, %v), want (true, ErrHeardFromAlreadyRecorded)", ok, err)
	}
	if got := readHeardFrom(t, c.DB(), older); got.answer.String != database.HeardFromNotAsked {
		t.Errorf("the older team reads %q, want not_asked", got.answer.String)
	}

	skipping := dbtesting.SeedOrg(t, c)
	if ok, err := c.RecordHeardFrom(ctx, skipping, database.HeardFromSkipped, nil); !ok || err != nil {
		t.Fatalf("a skip: (%v, %v), want (true, nil)", ok, err)
	}
	if got := readHeardFrom(t, c.DB(), skipping); got.answer.String != database.HeardFromSkipped || got.other.Valid || !got.at.Valid {
		t.Errorf("a skip stored (%q, words %v, at %v), want (skipped, none, a time)", got.answer.String, got.other.Valid, got.at.Valid)
	}
}
