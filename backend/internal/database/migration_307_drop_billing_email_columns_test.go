//go:build !community

package database_test

// Migration 307 drops the billing email's three columns, and the addresses stored in them with them (rulings R138
// and R144, 07-12-2026): organization_billing.billing_email and owner_email, and invoices.billing_email. The first two
// tests read files only (no database: they run in the unit step too): the migration and its rollback are exactly the
// drop and its empty inverse, and no code names a dropped column. The third runs the code's reads on the schema
// without the columns, then replays the deploy in a transaction that is rolled back.

import (
	"context"
	"database/sql"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

const (
	migration307File = "../../migrations/307_drop_billing_email_columns.sql"
	rollback307File  = "../../migrations/rollback/307_rollback_drop_billing_email_columns.sql"
)

// migration307Statements is a migration file's statements in order, comments removed, each on one line with single
// spaces.
func migration307Statements(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := sqlLineComment.ReplaceAllString(sqlBlockComment.ReplaceAllString(string(b), ""), "")
	var out []string
	for _, s := range strings.Split(text, ";") {
		if s = strings.Join(strings.Fields(s), " "); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// TestMigration307FilesAreTheDropAndItsEmptyInverse: the migration bounds its lock first and drops the three columns
// and nothing else; the rollback adds the three back as they were made (TEXT, nullable, no default) and puts no value
// in them, because the addresses are deleted with the columns (R144).
//
// MUST FAIL ON: the rollback file missing; the lock bound after an ALTER; a column left out, or anything else dropped;
// a rollback that writes a value, or gives a column a NOT NULL or a default.
func TestMigration307FilesAreTheDropAndItsEmptyInverse(t *testing.T) {
	for _, f := range []struct {
		path string
		want []string
	}{
		{migration307File, []string{
			"SET LOCAL lock_timeout = '5s'",
			"ALTER TABLE organization_billing DROP COLUMN IF EXISTS billing_email, DROP COLUMN IF EXISTS owner_email",
			"ALTER TABLE invoices DROP COLUMN IF EXISTS billing_email",
		}},
		{rollback307File, []string{
			"SET LOCAL lock_timeout = '5s'",
			"ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS billing_email TEXT, " +
				"ADD COLUMN IF NOT EXISTS owner_email TEXT",
			"ALTER TABLE invoices ADD COLUMN IF NOT EXISTS billing_email TEXT",
		}},
	} {
		if got, want := strings.Join(migration307Statements(t, f.path), ";\n"), strings.Join(f.want, ";\n"); got != want {
			t.Errorf("%s holds:\n%s\nwant:\n%s", f.path, got, want)
		}
	}
}

// migration307Dropped matches a column migration 307 drops, as a whole name.
var migration307Dropped = regexp.MustCompile(`\b(billing_email|owner_email)\b`)

// TestMigration307NoCodeNamesADroppedColumn: once 307 has run, a statement that names one of its columns fails on every
// call ("column does not exist"), and the change before it, deployed first, removed every one. Every SQL statement,
// JSON key and struct tag in the code is a Go string literal, so this parses every non-test Go file of the module
// (build tags ignored, so the Community Edition's files too) and fails on a string literal that names a dropped column.
// Comments are not literals: one may still explain the removal. Tests are not read: an older dashboard's request
// still carries the key, and tests send it on purpose.
//
// MUST FAIL ON: billingSelectColumns, ListOrganizationBilling, AnonymizeInvoicesForOrganization or the subscription
// response naming a dropped column again.
func TestMigration307NoCodeNamesADroppedColumn(t *testing.T) {
	// The matcher itself, so the walk below cannot pass by matching nothing: the list the code selected before the
	// change is caught, a longer name is not.
	for s, want := range map[string]bool{
		"business_name, last_payment_at,\n\tbilling_email, odoo_partner_id, owner_email,": true,
		`json:"billing_email"`:                 true,
		"SET billing_emails_sent = 0":          false,
		"odoo_partner_id, billing_postal_code": false,
	} {
		if got := migration307Dropped.MatchString(s); got != want {
			t.Fatalf("the matcher reads %q as naming a dropped column: %v, want %v", s, got, want)
		}
	}

	const root = "../.."
	fset := token.NewFileSet()
	parsed := 0
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			n := d.Name()
			if path != root && (n == "vendor" || n == "node_modules" || n == "testdata" || strings.HasPrefix(n, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		parsed++
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				s = lit.Value
			}
			if m := migration307Dropped.FindString(s); m != "" {
				found = append(found, fmt.Sprintf("%s names %s", fset.Position(lit.Pos()), m))
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if parsed < 500 {
		t.Fatalf("parsed %d Go files: the walk is not reading the module, and the test would pass on nothing", parsed)
	}
	for _, f := range found {
		t.Errorf("%s, a column migration 307 drops: the statement fails on every call once 307 has run", f)
	}
}

// migration307Querier is the pool or a transaction.
type migration307Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// TestMigration307DropsTheColumnsAndTheirAddresses: CI's database has run every migration, so the three columns are
// gone there, and the code's reads and the erasure's write run on that schema (a statement that still named a dropped
// column would fail with 42703). Then the deploy is replayed in a transaction that is rolled back, so the shared
// database keeps what it had: from the schema before 307 (the rollback file run first) every existing row reads no
// address, an address is stored as before the removal, and the migration drops the three columns with it while the
// rows stay. A second run changes nothing (IF EXISTS).
//
// MUST FAIL ON: a store read that still names a dropped column; a migration that leaves a column; a rollback that
// brings a value back or gives a column a NOT NULL or a default.
func TestMigration307DropsTheColumnsAndTheirAddresses(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	migration, err := os.ReadFile(migration307File)
	if err != nil {
		t.Fatal(err)
	}
	rollback, err := os.ReadFile(rollback307File)
	if err != nil {
		t.Fatal(err)
	}

	// columns reads which of the three columns q's schema holds, each as "table.column type nullable default".
	columns := func(t *testing.T, q migration307Querier) []string {
		t.Helper()
		rows, err := q.QueryContext(ctx, `
			SELECT table_name::text || '.' || column_name::text || ' ' || data_type::text || ' ' || is_nullable::text ||
			       ' ' || COALESCE(column_default::text, 'no-default')
			  FROM information_schema.columns
			 WHERE table_schema = current_schema()
			   AND (table_name::text, column_name::text) IN (('organization_billing', 'billing_email'),
			                                                 ('organization_billing', 'owner_email'),
			                                                 ('invoices', 'billing_email'))
			 ORDER BY 1`)
		if err != nil {
			t.Fatalf("read the columns: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}

	if got := columns(t, c.DB()); len(got) != 0 {
		t.Fatalf("after every migration the schema still holds %v", got)
	}

	org := dbtesting.SeedOrg(t, c)
	dbtesting.SetOrgPlan(t, c, org, "business")
	payment := "tr_m307_" + uuid.NewString()[:8]
	if _, err := c.DB().ExecContext(ctx, `
		INSERT INTO invoices (org_id, provider_payment_id, amount_cents, vat_cents, total_cents, description, status)
		VALUES ($1, $2, 1000, 210, 1210, 'Subscription, Example BV', 'paid')`, org, payment); err != nil {
		t.Fatalf("seed an invoice: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM invoices WHERE org_id = $1`, org) })

	// The code's reads and the erasure's write, on the schema without the columns.
	if b, err := c.GetOrganizationBilling(ctx, org); err != nil || b == nil || b.PlanID != "business" {
		t.Fatalf("GetOrganizationBilling = %+v, %v; want the team's business row", b, err)
	}
	list, err := c.ListOrganizationBilling(ctx)
	if err != nil {
		t.Fatalf("ListOrganizationBilling: %v", err)
	}
	listed := false
	for _, b := range list {
		listed = listed || b.OrganizationID == org
	}
	if !listed {
		t.Errorf("ListOrganizationBilling does not list the team")
	}
	if n, err := c.AnonymizeInvoicesForOrganization(ctx, org); err != nil || n != 1 {
		t.Fatalf("AnonymizeInvoicesForOrganization = %d, %v; want the team's one invoice", n, err)
	}

	t.Run("from the schema before 307", func(t *testing.T) {
		tx, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Rolled back when the subtest ends, before anything outside it reads the two tables.
		t.Cleanup(func() { _ = tx.Rollback() })

		if _, err := tx.ExecContext(ctx, string(rollback)); err != nil {
			t.Fatalf("rollback 307: %v", err)
		}
		want := []string{
			"invoices.billing_email text YES no-default",
			"organization_billing.billing_email text YES no-default",
			"organization_billing.owner_email text YES no-default",
		}
		if got := columns(t, tx); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("after the rollback the columns are:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		var addresses int
		if err := tx.QueryRowContext(ctx, `
			SELECT (SELECT count(*) FROM organization_billing WHERE billing_email IS NOT NULL OR owner_email IS NOT NULL) +
			       (SELECT count(*) FROM invoices WHERE billing_email IS NOT NULL)`).Scan(&addresses); err != nil {
			t.Fatalf("count the addresses: %v", err)
		}
		if addresses != 0 {
			t.Errorf("after the rollback %d rows hold an address, want none: the addresses cannot come back (R144)", addresses)
		}

		// An address stored as before the removal.
		if _, err := tx.ExecContext(ctx, `
			UPDATE organization_billing SET billing_email = 'billing@example.test', owner_email = 'owner@example.test'
			 WHERE organization_id = $1`, org); err != nil {
			t.Fatalf("store an address on the billing row: %v", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE invoices SET billing_email = 'billing@example.test' WHERE org_id = $1`, org); err != nil {
			t.Fatalf("store an address on the invoice: %v", err)
		}

		if _, err := tx.ExecContext(ctx, string(migration)); err != nil {
			t.Fatalf("migration 307: %v", err)
		}
		if got := columns(t, tx); len(got) != 0 {
			t.Errorf("after migration 307 the schema still holds %v", got)
		}
		var plan string
		var invoices int
		if err := tx.QueryRowContext(ctx, `
			SELECT (SELECT plan_id FROM organization_billing WHERE organization_id = $1),
			       (SELECT count(*) FROM invoices WHERE org_id = $1)`, org).Scan(&plan, &invoices); err != nil {
			t.Fatalf("read the team's rows: %v", err)
		}
		if plan != "business" || invoices != 1 {
			t.Errorf("after migration 307 the team's billing row reads plan %q and it has %d invoice(s), want business and 1: "+
				"only the columns go", plan, invoices)
		}

		if _, err := tx.ExecContext(ctx, string(migration)); err != nil {
			t.Fatalf("migration 307 again: %v", err)
		}
	})

	// The transaction is rolled back: the shared database still holds none of the three.
	if got := columns(t, c.DB()); len(got) != 0 {
		t.Errorf("after the test the schema holds %v", got)
	}
}
