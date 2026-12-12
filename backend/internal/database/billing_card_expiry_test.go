//go:build !community

package database_test

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The card that expires before the next charge (copy round 8 N4, migration 259), against the real schema. Selected in
// CI by the baseline's TestBilling.
//
// MUST FAIL ON: a mandate change that keeps the old card's date, or a renewal re-setting the same mandate that drops
// it; a write landing on a mandate replaced during the read; a cancelling, past-due or grant workspace read at Mollie
// or warned; a card valid on the charge day answered as expiring.
func TestBillingCardExpiry(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	exec := func(t *testing.T, q string, args ...any) {
		t.Helper()
		if _, err := db.DB().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	billing := func(t *testing.T, org, set string, args ...any) {
		t.Helper()
		exec(t, `INSERT INTO organization_billing (organization_id, plan_id, subscription_status, created_at, updated_at)
			VALUES ($1, 'free', '', NOW(), NOW()) ON CONFLICT (organization_id) DO NOTHING`, org)
		exec(t, `UPDATE organization_billing SET `+set+` WHERE organization_id = $1`, append([]any{org}, args...)...)
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, org) })
	}
	card := func(t *testing.T, org string) (expires *time.Time, checked *time.Time) {
		t.Helper()
		if err := db.DB().QueryRow(`SELECT card_expires_on, card_expiry_checked_at FROM organization_billing WHERE organization_id = $1`, org).
			Scan(&expires, &checked); err != nil {
			t.Fatal(err)
		}
		return expires, checked
	}
	// renewing is a subscription that renews on 3 December, its columns overridden or added by pairs (column, value).
	renewing := func(over ...string) string {
		cols := map[string]string{"plan_id": "'business'", "subscription_status": "'active'", "billing_subscription_id": "'sub_1'",
			"billing_customer_id": "'cst_1'", "billing_mandate_id": "'mdt_1'", "next_charge_on": "'2026-12-03'"}
		for i := 0; i+1 < len(over); i += 2 {
			cols[over[i]] = over[i+1]
		}
		keys := make([]string, 0, len(cols))
		for k := range cols {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		set := make([]string, 0, len(keys))
		for _, k := range keys {
			set = append(set, k+" = "+cols[k])
		}
		return strings.Join(set, ", ")
	}
	now := time.Date(2026, 11, 7, 9, 0, 0, 0, time.UTC)
	nov := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

	t.Run("the read list: renewing subscriptions with a mandate, unread or read before the cutoff, never-read first", func(t *testing.T) {
		never := dbtesting.SeedOrg(t, db)
		billing(t, never, renewing())
		stale := dbtesting.SeedOrg(t, db)
		billing(t, stale, renewing("card_expiry_checked_at", "$2"), now.Add(-30*time.Hour))
		fresh := dbtesting.SeedOrg(t, db)
		billing(t, fresh, renewing("card_expiry_checked_at", "$2"), now.Add(-time.Hour))
		cancelling := dbtesting.SeedOrg(t, db)
		billing(t, cancelling, renewing("cancel_at_period_end", "TRUE"))
		pastDue := dbtesting.SeedOrg(t, db)
		billing(t, pastDue, renewing("subscription_status", "'past_due'"))
		grant := dbtesting.SeedOrg(t, db)
		billing(t, grant, renewing("billing_subscription_id", "''"))
		noMandate := dbtesting.SeedOrg(t, db)
		billing(t, noMandate, renewing("billing_mandate_id", "''"))

		due, err := db.ListCardExpiryChecksDue(ctx, now.Add(-24*time.Hour), 1000)
		if err != nil {
			t.Fatal(err)
		}
		at := map[string]int{}
		for i, ce := range due {
			at[ce.OrganizationID] = i
			if ce.OrganizationID == never && (ce.CustomerID != "cst_1" || ce.MandateID != "mdt_1") {
				t.Errorf("never-read row = %+v", ce)
			}
		}
		for name, org := range map[string]string{"never read": never, "read 30 hours ago": stale} {
			if _, ok := at[org]; !ok {
				t.Errorf("%s: missing from the read list", name)
			}
		}
		for name, org := range map[string]string{"read an hour ago": fresh, "cancelling": cancelling, "past due": pastDue,
			"a grant (no subscription)": grant, "no mandate": noMandate} {
			if _, ok := at[org]; ok {
				t.Errorf("%s: on the read list", name)
			}
		}
		if at[never] > at[stale] {
			t.Errorf("never-read at %d after a stale read at %d", at[never], at[stale])
		}
		if capped, err := db.ListCardExpiryChecksDue(ctx, now.Add(-24*time.Hour), 1); err != nil || len(capped) != 1 {
			t.Errorf("limit 1: %d rows, %v", len(capped), err)
		}
	})

	t.Run("a read is stored only while its mandate is the workspace's", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		billing(t, org, renewing())
		if ok, err := db.RecordCardExpiry(ctx, org, "mdt_1", &nov, now); err != nil || !ok {
			t.Fatalf("record: %v %v", ok, err)
		}
		if e, c := card(t, org); e == nil || !e.Equal(nov) || c == nil || !c.Equal(now) {
			t.Errorf("stored %v %v, want 2026-11-30 and the read's time", e, c)
		}
		if ok, err := db.RecordCardExpiry(ctx, org, "mdt_old", nil, now.Add(time.Hour)); err != nil || ok {
			t.Errorf("a read of a replaced mandate: written %v %v, want nothing written", ok, err)
		}
		if e, _ := card(t, org); e == nil || !e.Equal(nov) {
			t.Errorf("after a stale write: %v, want 2026-11-30 kept", e)
		}
		// * Not a card: read, so not read again for a day, and nothing to warn about.
		if ok, err := db.RecordCardExpiry(ctx, org, "mdt_1", nil, now.Add(time.Hour)); err != nil || !ok {
			t.Fatalf("record no card: %v %v", ok, err)
		}
		if e, c := card(t, org); e != nil || c == nil || !c.Equal(now.Add(time.Hour)) {
			t.Errorf("no card: stored %v %v, want NULL and the read's time", e, c)
		}
	})

	t.Run("a new mandate clears the card; the same mandate set again keeps it", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		billing(t, org, renewing("card_expires_on", "'2026-11-30'", "card_expiry_checked_at", "$2"), now)
		if err := db.UpdateBillingMandateID(ctx, org, "mdt_1"); err != nil {
			t.Fatal(err)
		}
		if e, c := card(t, org); e == nil || c == nil {
			t.Errorf("the same mandate again (every renewal payment carries it) cleared the card: %v %v", e, c)
		}
		if err := db.UpdateBillingMandateID(ctx, org, "mdt_2"); err != nil {
			t.Fatal(err)
		}
		if e, c := card(t, org); e != nil || c != nil {
			t.Errorf("a new mandate kept the old card: %v %v, want both cleared", e, c)
		}
		var mandate string
		if err := db.DB().QueryRow(`SELECT billing_mandate_id FROM organization_billing WHERE organization_id = $1`, org).Scan(&mandate); err != nil || mandate != "mdt_2" {
			t.Errorf("mandate = %q %v", mandate, err)
		}
	})

	t.Run("expiring: a card read for a renewing subscription whose last day is before the charge", func(t *testing.T) {
		if _, err := db.GetCardExpiring(ctx, uuid.NewString()); !errors.Is(err, database.ErrNoSuchWorkspace) {
			t.Errorf("an unknown workspace: %v", err)
		}
		expiring := dbtesting.SeedOrg(t, db)
		billing(t, expiring, renewing("card_expires_on", "'2026-11-30'"))
		ce, err := db.GetCardExpiring(ctx, expiring)
		if err != nil || ce == nil || !ce.CardExpiresOn.Equal(nov) || !ce.NextChargeOn.Equal(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)) ||
			ce.OrganizationID != expiring || ce.MandateID != "mdt_1" {
			t.Errorf("a card valid until 30 Nov, charge 3 Dec, read from mdt_1: %+v %v", ce, err)
		}
		nov30 := "'2026-11-30'"
		for name, set := range map[string]string{
			"valid on the charge day":   renewing("card_expires_on", "'2026-12-03'"),
			"valid after the charge":    renewing("card_expires_on", "'2027-01-31'"),
			"not read (or not a card)":  renewing(),
			"cancelling":                renewing("card_expires_on", nov30, "cancel_at_period_end", "TRUE"),
			"past due":                  renewing("card_expires_on", nov30, "subscription_status", "'past_due'"),
			"no subscription (a grant)": renewing("card_expires_on", nov30, "billing_subscription_id", "''"),
			"no charge date":            renewing("card_expires_on", nov30, "next_charge_on", "NULL"),
			"no mandate":                renewing("card_expires_on", nov30, "billing_mandate_id", "''"),
		} {
			org := dbtesting.SeedOrg(t, db)
			billing(t, org, set)
			if ce, err := db.GetCardExpiring(ctx, org); err != nil || ce != nil {
				t.Errorf("%s: %+v %v, want none", name, ce, err)
			}
		}
	})

	t.Run("the feed's fact: the card's last day only when it is before the renewal", func(t *testing.T) {
		expiring := dbtesting.SeedOrg(t, db)
		billing(t, expiring, renewing("card_expires_on", "'2026-11-30'"))
		later := dbtesting.SeedOrg(t, db)
		billing(t, later, renewing("card_expires_on", "'2027-01-31'"))
		cancelling := dbtesting.SeedOrg(t, db)
		billing(t, cancelling, renewing("card_expires_on", "'2026-11-30'", "cancel_at_period_end", "TRUE"))
		facts, err := db.ListSegmentFacts(ctx, now, 5)
		if err != nil {
			t.Fatal(err)
		}
		if f := facts[expiring]; f == nil || f.CardExpiresBeforeRenewal == nil || !f.CardExpiresBeforeRenewal.Equal(nov) {
			t.Errorf("expiring: %+v", f)
		}
		for name, org := range map[string]string{"valid after the charge": later, "cancelling (no renewal)": cancelling} {
			if f := facts[org]; f == nil || f.CardExpiresBeforeRenewal != nil {
				t.Errorf("%s: %+v, want no card fact", name, f)
			}
		}
	})
}
