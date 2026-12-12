package database_test

// Migration 288 removes the Bing API key from any stored Bing error message: until the client was fixed, a request
// that got no answer stored Go's error text, which quotes the whole request URL and so the key in its query string
// (an internal note). This proves the file sets its lock_timeout before the
// UPDATE, removes the key in the shape Go wrote it while keeping the rest of the message, leaves other messages alone,
// and changes nothing on a second run.

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestMigration288RemovesTheBingKeyFromStoredErrors(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	b, err := os.ReadFile("../../migrations/288_bing_error_without_key.sql")
	if err != nil {
		t.Fatal(err)
	}
	migration := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if strings.Count(migration, want) != 1 || strings.Index(migration, want) > strings.Index(migration, "UPDATE bing_connections") {
		t.Fatalf("288: %q must appear once, before the UPDATE", want)
	}

	org := dbtesting.SeedOrg(t, c)
	leaked, other, clean := dbtesting.SeedSite(t, c, org), dbtesting.SeedSite(t, c, org), dbtesting.SeedSite(t, c, org)
	const key = "S3cret%2BKey%2Fwith%3Dchars"
	leakedMsg := `Failed to fetch Bing search data: bing: request failed: Get "https://ssl.bing.com/webmaster/api.svc/json/GetRankAndTrafficStats?siteUrl=https%3A%2F%2Fa.example%2F&apikey=` + key + `": dial tcp 1.2.3.4:443: connect: connection refused. Retrying in 1h.`
	otherMsg := "Failed to fetch Bing search data: bing: unexpected status 503: Service Unavailable."
	for _, s := range []struct {
		id  string
		msg any
	}{{leaked.ID, leakedMsg}, {other.ID, otherMsg}, {clean.ID, nil}} {
		if _, err := c.DB().ExecContext(ctx,
			`INSERT INTO bing_connections (site_id, org_id, site_url, encrypted_api_key, status, error_message) VALUES ($1, $2, 'https://a.example/', '\x00', 'error', $3)`,
			s.id, org, s.msg); err != nil {
			t.Fatal(err)
		}
	}

	apply := func(run string) {
		t.Helper()
		tx, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, migration); err != nil {
			_ = tx.Rollback()
			t.Fatalf("%s run: %v", run, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("%s run: commit: %v", run, err)
		}
	}
	read := func(siteID string) sql.NullString {
		t.Helper()
		var msg sql.NullString
		if err := c.DB().QueryRowContext(ctx, `SELECT error_message FROM bing_connections WHERE site_id = $1`, siteID).Scan(&msg); err != nil {
			t.Fatal(err)
		}
		return msg
	}

	wantLeaked := strings.Replace(leakedMsg, "apikey="+key, "apikey=[removed]", 1)
	for _, run := range []string{"first", "second"} {
		apply(run)
		if got := read(leaked.ID); !got.Valid || got.String != wantLeaked {
			t.Fatalf("%s run: the leaked message reads %q, want %q", run, got.String, wantLeaked)
		}
		if got := read(other.ID); got.String != otherMsg {
			t.Fatalf("%s run: a message without a key changed to %q", run, got.String)
		}
		if got := read(clean.ID); got.Valid {
			t.Fatalf("%s run: a connection with no error now reads %q", run, got.String)
		}
	}
}
