//go:build !community

package database

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/lib/pq"
)

// Integration test — requires TEST_DATABASE_URL pointing at a writable test DB
// with pulse migrations applied. Use docker-compose.local.yml:
//     postgres://postgres:postgres@localhost:5434/pulse?sslmode=disable

func anonymizeTestDB(t *testing.T) *Client {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	return NewClientFromDB(db)
}

func TestAnonymizeInvoicesForOrganization(t *testing.T) {
	c := anonymizeTestDB(t)
	ctx := context.Background()

	orgID := "00000000-0000-0000-0000-00000000b001"

	// Cleanup first in case prior test run left residue.
	_, _ = c.getDB().ExecContext(ctx, `DELETE FROM invoices WHERE org_id=$1`, orgID)

	// Seed two invoices for the same org with PII present.
	_, err := c.getDB().ExecContext(ctx,
		`INSERT INTO invoices
		   (org_id, provider_payment_id, amount_cents, vat_cents, total_cents,
		    description, pdf_key, status)
		 VALUES
		   ($1, 'tr_test_anon_1', 1000, 210, 1210, 'Subscription May 2026 — Acme NV',
		    'invoices/tr_test_anon_1.pdf', 'paid'),
		   ($1, 'tr_test_anon_2', 2000, 420, 2420, 'Setup fee — Acme NV',
		    '', 'paid')`, orgID)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.getDB().ExecContext(ctx, `DELETE FROM invoices WHERE org_id=$1`, orgID)
	})

	// Act
	n, err := c.AnonymizeInvoicesForOrganization(ctx, orgID)
	if err != nil {
		t.Fatalf("anonymize: %v", err)
	}
	if n != 2 {
		t.Errorf("expected 2 rows anonymized, got %d", n)
	}

	// Assert: PII columns are NULL, transactional columns preserved.
	rows, err := c.getDB().QueryContext(ctx,
		`SELECT provider_payment_id, amount_cents, vat_cents, total_cents, status,
		        description, pdf_key, customer_anonymized_at
		 FROM invoices WHERE org_id = $1 ORDER BY provider_payment_id`, orgID)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()

	seen := 0
	for rows.Next() {
		var (
			mp     string
			amount int
			vat    int
			total  int
			status string
			desc   sql.NullString
			pdfKey string
			anonAt sql.NullTime
		)
		if err := rows.Scan(&mp, &amount, &vat, &total, &status,
			&desc, &pdfKey, &anonAt); err != nil {
			t.Fatalf("scan: %v", err)
		}
		seen++
		// transactional fields preserved
		if amount == 0 || vat == 0 || total == 0 {
			t.Errorf("%s: transactional column wiped (amount=%d vat=%d total=%d)", mp, amount, vat, total)
		}
		if status != "paid" {
			t.Errorf("%s: status mutated to %q", mp, status)
		}
		// PII fields NULL
		if desc.Valid {
			t.Errorf("%s: description not NULL after anonymize: %s", mp, desc.String)
		}
		// ⚠️ RECORDED, NOT ENDORSED, AND MEASURED — see
		// an internal note, where it is
		// ACCEPTED as a known limitation.
		//
		// `pdf_key` is NOT cleared, and the object it names is a rendered invoice PDF carrying the
		// name, address and email printed on it. Erasure that stops at the database row is partial
		// erasure.
		//
		// 🔴 BUT DO NOT "FIX" THIS BY CLEARING THE COLUMN. Measured on production 11-08-2026:
		// s3://pulse-invoices/ holds 19 rendered PDFs across 8 organisations, and exactly ONE of
		// them has a matching row in `invoices`. Six of those organisations are entirely gone from
		// Pulse. Following `pdf_key` reaches 1 of 19 objects; the erasure has to be a PREFIX
		// delete on `invoices/<org_id>/`. And the SOS object is only a CACHE — the PDF is rendered
		// by and stored in Odoo, so a deletion that does not also handle Odoo is refilled by the
		// next request for that invoice and silently undoes itself.
		//
		// Asserted as it behaves TODAY so that changing it is deliberate and whoever changes it
		// comes and reads that document first.
		if mp == "tr_test_anon_1" && pdfKey == "" {
			t.Errorf("%s: pdf_key was cleared. If that is now intended, read "+
				"an internal note: the "+
				"column reaches 1 of 19 stored objects and the store is a refillable cache, so "+
				"clearing it deletes nothing and looks like it did", mp)
		}
		if !anonAt.Valid {
			t.Errorf("%s: customer_anonymized_at not set", mp)
		}
	}
	if seen != 2 {
		t.Errorf("expected 2 rows in readback, got %d", seen)
	}

	// Idempotency: second call returns 0 rows affected.
	n2, err := c.AnonymizeInvoicesForOrganization(ctx, orgID)
	if err != nil {
		t.Fatalf("second anonymize: %v", err)
	}
	if n2 != 0 {
		t.Errorf("expected 0 rows on second call (idempotent), got %d", n2)
	}
}
