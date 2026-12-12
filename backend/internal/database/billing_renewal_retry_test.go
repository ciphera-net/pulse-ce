//go:build !community

package database

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// Pulse's tries of a failed renewal (migration 308). The first test needs no database; the rest are DB-backed
// (TEST_DATABASE_URL), named TestBillingRenewalRetry* and selected by
// ci/selectors/test/integration/internal/database/billing-renewal-retries-308.txt.

// TestEveryFailureEndResetsTheRenewalRetries: a try must never charge a team whose failed payment is over or which is
// leaving, so every statement that ends the failure resets the tries in the same statement: the one clearing of
// payment_failed_at (a paid renewal, try or open amount, a new first payment), and in billing_tx.go every statement that
// clears the pending change (the cancellations, the resume, the chargeback and the moves to the free plan). This reads
// the package's SQL to hold it so.
//
// MUTATION CHECK: drop renewalRetryResetSet from clearPaymentFailedAtTx or from ExpireDunning's SET list, and this fails.
func TestEveryFailureEndResetsTheRenewalRetries(t *testing.T) {
	for _, col := range []string{"renewal_retries = 0", "renewal_retry_at = NULL", "renewal_retry_payment_id = ''", "renewal_retry_claimed_at = NULL",
		"renewal_takeover_at = NULL", "renewal_retries_ended_at = NULL", "renewal_retries_ended_notified_at = NULL"} {
		if !strings.Contains(renewalRetryResetSet, col) {
			t.Errorf("renewalRetryResetSet does not reset %q", col)
		}
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 20 {
		t.Fatalf("read %d files: the glob is not looking at the package, and the test would pass vacuously", len(files))
	}
	clearsFailure := regexp.MustCompile(`payment_failed_at\s*=\s*NULL`)
	var clearAt, missing []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			where := f + ":" + strconv.Itoa(i+1)
			if clearsFailure.MatchString(line) {
				clearAt = append(clearAt, where)
				if !strings.Contains(line, "renewalRetryResetSet") {
					missing = append(missing, where)
				}
			}
			if f == "billing_tx.go" && strings.Contains(line, "+ clearPendingChangeSet +") && !strings.Contains(line, "renewalRetryResetSet") {
				missing = append(missing, where)
			}
		}
	}
	if len(clearAt) != 1 {
		t.Errorf("payment_failed_at is cleared at %v; want once, in clearPaymentFailedAtTx, which resets the renewal tries with it", clearAt)
	}
	if len(missing) > 0 {
		t.Errorf("statements that end a failed payment without resetting the renewal tries (add renewalRetryResetSet): %v", missing)
	}
}

// funcSource is the source of the function named by decl ("func (c *Client) ClaimRenewalRetry(") in file, up to the
// next top-level func: what a static check of one statement reads.
func funcSource(t *testing.T, file, decl string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	i := strings.Index(src, decl)
	if i < 0 {
		t.Fatalf("%s: %q not found", file, decl)
	}
	body := src[i+len(decl):]
	if j := strings.Index(body, "\nfunc "); j >= 0 {
		body = body[:j]
	}
	return body
}

// funcSQL is the first SQL statement (the first back-quoted string) in the function named by decl in file.
func funcSQL(t *testing.T, file, decl string) string {
	t.Helper()
	body := funcSource(t, file, decl)
	i := strings.Index(body, "`")
	if i < 0 {
		t.Fatalf("%s: %q holds no statement", file, decl)
	}
	j := strings.Index(body[i+1:], "`")
	if j < 0 {
		t.Fatalf("%s: %q's statement is not closed", file, decl)
	}
	return body[i+1 : i+1+j]
}

// TestEveryRenewalRetryWriteSettlesTheClaim (no database, the SQL read as text): the billing pass's claim opens
// renewal_retry_claimed_at, and every write that settles a claim (the payment named, the claim given back, the next try
// scheduled, the tries ended) closes it. A write that forgot would leave the claim open for good, and with it the
// card-change checkout a plain card change while nothing is at Mollie (billing.RenewalTryInFlight). The behaviour is
// tested against Postgres in TestBillingRenewalRetryClaimIsACompareAndSet.
//
// MUTATION CHECK: drop "renewal_retry_claimed_at = NULL" from any of the four writes, or the claim's set, and this
// fails.
func TestEveryRenewalRetryWriteSettlesTheClaim(t *testing.T) {
	if got := funcSource(t, "billing_renewal_retry.go", "func (c *Client) ClaimRenewalRetry("); !strings.Contains(got, "renewal_retry_claimed_at = $2") {
		t.Error("ClaimRenewalRetry does not open the claim (renewal_retry_claimed_at = $2, the claim's moment)")
	}
	for _, decl := range []string{
		"func (c *Client) RecordRenewalRetryPayment(",
		"func (c *Client) ReleaseRenewalRetry(",
		"func (c *Client) ScheduleNextRenewalRetry(",
		"func (c *Client) EndRenewalRetries(",
	} {
		if !strings.Contains(funcSource(t, "billing_renewal_retry.go", decl), "renewal_retry_claimed_at = NULL") {
			t.Errorf("%s does not close the claim (renewal_retry_claimed_at = NULL)", strings.TrimSuffix(decl, "("))
		}
	}
}

// TestRenewalRetryTryAtMollieIsReadBackNeverTriedOver (no database, the SQL read as text): a try whose payment Mollie
// named keeps the claim's lease in renewal_retry_at (the record does not clear it), so the billing pass reads it back at
// Mollie when its webhook has not come; the claim never matches a row that names a payment, however due, so that read
// can never become a second try; and the wait for a try Mollie still holds open moves only that try's time. The
// behaviour is tested against Postgres in TestBillingRenewalRetryATryAtMollieIsReadBackAfterItsLease.
//
// MUTATION CHECK: set renewal_retry_at = NULL in RecordRenewalRetryPayment (as the first version did), or drop
// the claim's condition that no payment is named, or the payment from the wait's WHERE, and this fails.
func TestRenewalRetryTryAtMollieIsReadBackNeverTriedOver(t *testing.T) {
	if got := funcSQL(t, "billing_renewal_retry.go", "func (c *Client) RecordRenewalRetryPayment("); !strings.Contains(got, "renewal_retry_payment_id = $3") ||
		strings.Contains(got, "renewal_retry_at") {
		t.Errorf("RecordRenewalRetryPayment's statement %q names the payment without keeping renewal_retry_at: a try whose webhook never comes would never be read back", got)
	}
	if got := funcSource(t, "billing_renewal_retry.go", "func (c *Client) ClaimRenewalRetry("); !strings.Contains(got, "AND renewal_retry_payment_id = ''") {
		t.Error("ClaimRenewalRetry matches a row that names a try at Mollie: a try read back could be tried over")
	}
	if got := funcSource(t, "billing_renewal_retry.go", "func (c *Client) WaitOnRenewalRetryPayment("); !strings.Contains(got, "AND renewal_retry_payment_id = $3") ||
		!strings.Contains(got, "AND renewal_retries = $2") {
		t.Error("WaitOnRenewalRetryPayment does not require the row to be at that try, waiting on that payment")
	}
}

// TestApplyDunningCureRestoresNothingForACancellingTeam (no database, the SQL read as text): the cure's statement only
// matches a team that is past due and not cancelling at the period's end, so a try or a checkout paid after the team
// chose to cancel restores nothing and is alerted for a refund. The behaviour is tested against Postgres in
// TestBillingApplyDunningCure and, through the webhook, TestBillingWebhookRenewalRetry_PaidForACancellingTeamStartsNothing.
//
// MUTATION CHECK: drop the cancel_at_period_end condition from ApplyDunningCure, and this fails.
func TestApplyDunningCureRestoresNothingForACancellingTeam(t *testing.T) {
	if got := funcSource(t, "billing_tx.go", "func (c *Client) ApplyDunningCure("); !strings.Contains(got, "AND NOT COALESCE(cancel_at_period_end, FALSE)") {
		t.Error("ApplyDunningCure cures a team cancelling at the period's end (its statement does not require NOT cancel_at_period_end)")
	}
}

// seedRenewalFailure puts a seeded row into a failed payment at failedAt (past due), with the given try state.
func seedRenewalFailure(t *testing.T, c *Client, orgID string, failedAt time.Time, retries int, retryAt *time.Time, paymentID string) {
	t.Helper()
	if _, err := c.getDB().ExecContext(context.Background(), `
		UPDATE organization_billing
		   SET subscription_status = 'past_due', payment_failed_at = $2,
		       renewal_retries = $3, renewal_retry_at = $4, renewal_retry_payment_id = $5
		 WHERE organization_id = $1`, orgID, failedAt, retries, retryAt, paymentID); err != nil {
		t.Fatalf("seed renewal failure: %v", err)
	}
}

func setBilling(t *testing.T, c *Client, orgID, set string) {
	t.Helper()
	if _, err := c.getDB().ExecContext(context.Background(), `UPDATE organization_billing SET `+set+` WHERE organization_id = $1`, orgID); err != nil {
		t.Fatalf("set %q: %v", set, err)
	}
}

// TestBillingRenewalRetryStartIsOncePerFailure: a past-due team joins the tries once per failure, only with the failure
// read, and never while cancelling or with tries already held.
func TestBillingRenewalRetryStartIsOncePerFailure(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	failedAt := now.Add(-2 * time.Hour)
	next := billingstate.ChargeDateFromTime(now)
	start := func(orgID string) RenewalRetryStart {
		return RenewalRetryStart{OrgID: orgID, FailedAt: failedAt, Retries: 0, DueAt: failedAt.Add(24 * time.Hour)}
	}

	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, next)
	seedRenewalFailure(t, c, orgID, failedAt, 0, nil, "")
	if ok, err := c.StartRenewalRetries(ctx, start(orgID)); err != nil || !ok {
		t.Fatalf("start = %v (%v), want joined", ok, err)
	}
	ob := mustGetBilling(t, c, orgID)
	if ob.RenewalRetries != 0 || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(failedAt.Add(24*time.Hour)) || ob.RenewalRetryPaymentID != "" {
		t.Fatalf("after the start: %d, %v, %q; want none used, the first a day after the failure, none in flight",
			ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID)
	}
	if ok, err := c.StartRenewalRetries(ctx, start(orgID)); err != nil || ok {
		t.Fatalf("a second start = %v (%v), want refused: once per failure", ok, err)
	}
	late := RenewalRetryStart{OrgID: orgID, FailedAt: failedAt, Retries: 2, DueAt: now}
	if ok, err := c.StartRenewalRetries(ctx, late); err != nil || ok {
		t.Fatalf("a late start over the first = %v (%v), want refused", ok, err)
	}

	for _, tc := range []struct{ name, set string }{
		{"not past due", "subscription_status = 'active'"},
		{"cancelling", "cancel_at_period_end = TRUE"},
		{"another failure", "payment_failed_at = NOW() - interval '3 days'"},
		{"tries already used", "renewal_retries = 5"},
		{"a try in flight", "renewal_retry_payment_id = 'tr_try'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := uniqueOrgID(t)
			seedBilling(t, c, o, "business", billingstate.StatusActive, 100000, next)
			seedRenewalFailure(t, c, o, failedAt, 0, nil, "")
			setBilling(t, c, o, tc.set)
			if ok, err := c.StartRenewalRetries(ctx, start(o)); err != nil || ok {
				t.Errorf("start = %v (%v), want refused", ok, err)
			}
		})
	}
}

// TestBillingRenewalRetrySkipIsOncePerFailure: a team whose ended subscription was fixed to a mandate Mollie revoked is
// recorded with no try, under the start's conditions and once per failure: no try left, none due, none in flight, the
// claim closed, so the pass lists nothing, no next try is shown, and neither a start nor a second skip writes after it.
// The plan and the failure stay (Pay now and day 14 as before).
//
// MUTATION CHECK: drop "renewal_retries = 0" from the statement, and the tries-already-used case is written over; set
// renewal_retry_at to the due time, and the pass lists the team.
func TestBillingRenewalRetrySkipIsOncePerFailure(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	failedAt := now.Add(-2 * time.Hour)
	next := billingstate.ChargeDateFromTime(now)
	skip := func(orgID string) RenewalRetrySkip {
		return RenewalRetrySkip{OrgID: orgID, FailedAt: failedAt, MaxRetries: 5}
	}

	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, next)
	seedRenewalFailure(t, c, orgID, failedAt, 0, nil, "")
	if ok, err := c.SkipRenewalRetries(ctx, skip(orgID)); err != nil || !ok {
		t.Fatalf("skip = %v (%v), want recorded", ok, err)
	}
	ob := mustGetBilling(t, c, orgID)
	if ob.RenewalRetries != 5 || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" || ob.RenewalRetryClaimedAt != nil {
		t.Fatalf("after the skip: %d, %v, %q, claimed %v; want no try left, none due, none in flight, no claim",
			ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt)
	}
	if ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil || !ob.PaymentFailedAt.Equal(failedAt) {
		t.Errorf("status %s, failed %v; want still past due with its failure", ob.SubscriptionStatus, ob.PaymentFailedAt)
	}
	due, err := c.ListRenewalRetriesDue(ctx, now.Add(48*time.Hour), 100)
	if err != nil {
		t.Fatalf("list due: %v", err)
	}
	for _, id := range due {
		if id == orgID {
			t.Errorf("the pass lists a team recorded with no try")
		}
	}
	if ok, err := c.SkipRenewalRetries(ctx, skip(orgID)); err != nil || ok {
		t.Errorf("a second skip = %v (%v), want refused: once per failure", ok, err)
	}
	if ok, err := c.StartRenewalRetries(ctx, RenewalRetryStart{OrgID: orgID, FailedAt: failedAt, DueAt: now}); err != nil || ok {
		t.Errorf("a start after the skip = %v (%v), want refused", ok, err)
	}
	if ok, err := c.SkipRenewalRetries(ctx, RenewalRetrySkip{OrgID: orgID, FailedAt: failedAt}); err == nil || ok {
		t.Errorf("a skip with no try limit = %v (%v), want an error", ok, err)
	}

	for _, tc := range []struct{ name, set string }{
		{"not past due", "subscription_status = 'active'"},
		{"cancelling", "cancel_at_period_end = TRUE"},
		{"another failure", "payment_failed_at = NOW() - interval '3 days'"},
		{"tries already used", "renewal_retries = 2"},
		{"a try due", "renewal_retry_at = NOW()"},
		{"a try in flight", "renewal_retry_payment_id = 'tr_try'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := uniqueOrgID(t)
			seedBilling(t, c, o, "business", billingstate.StatusActive, 100000, next)
			seedRenewalFailure(t, c, o, failedAt, 0, nil, "")
			setBilling(t, c, o, tc.set)
			before := mustGetBilling(t, c, o)
			if ok, err := c.SkipRenewalRetries(ctx, skip(o)); err != nil || ok {
				t.Errorf("skip = %v (%v), want refused", ok, err)
			}
			if after := mustGetBilling(t, c, o); after.RenewalRetries != before.RenewalRetries || after.RenewalRetryPaymentID != before.RenewalRetryPaymentID {
				t.Errorf("a refused skip changed the tries: %d %q -> %d %q", before.RenewalRetries, before.RenewalRetryPaymentID,
					after.RenewalRetries, after.RenewalRetryPaymentID)
			}
		})
	}
}

func renewalClaim(orgID string, retries int, now time.Time) RenewalRetryClaim {
	return RenewalRetryClaim{OrgID: orgID, Retries: retries, MaxRetries: 5, Now: now, LeaseUntil: now.Add(time.Hour)}
}

// TestBillingRenewalRetryClaimIsACompareAndSet: the billing pass's claim matches only a due try with tries left, for a
// team still past due with its failure recorded and not cancelling, and only once; the record, the release, the next
// try after a failure and the end each match only the state they were decided on.
func TestBillingRenewalRetryClaimIsACompareAndSet(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	due := now.Add(-time.Hour)
	failedAt := now.Add(-25 * time.Hour)
	next := billingstate.ChargeDateFromTime(now.Add(-25 * time.Hour))

	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, next)
	seedRenewalFailure(t, c, orgID, failedAt, 0, &due, "")

	if ok, err := c.ClaimRenewalRetry(ctx, renewalClaim(orgID, 0, now)); err != nil || !ok {
		t.Fatalf("first claim = %v (%v), want claimed", ok, err)
	}
	ob := mustGetBilling(t, c, orgID)
	if ob.RenewalRetries != 1 || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(now.Add(time.Hour)) || ob.RenewalRetryPaymentID != "" ||
		ob.RenewalRetryClaimedAt == nil || !ob.RenewalRetryClaimedAt.Equal(now) {
		t.Fatalf("after the claim: %d, %v, %q, claimed %v; want 1, the lease's end, no payment, the claim open since %s",
			ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt, now)
	}
	if ok, err := c.ClaimRenewalRetry(ctx, renewalClaim(orgID, 0, now)); err != nil || ok {
		t.Fatalf("a second claim on the same read = %v (%v), want refused", ok, err)
	}
	if ok, err := c.ClaimRenewalRetry(ctx, renewalClaim(orgID, 1, now)); err != nil || ok {
		t.Fatalf("a claim inside the lease = %v (%v), want refused: the try is not due", ok, err)
	}

	// Given back (Mollie down): not counted, due at dueAt, claimable again.
	if ok, err := c.ReleaseRenewalRetry(ctx, orgID, 1, due); err != nil || !ok {
		t.Fatalf("release = %v (%v)", ok, err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.RenewalRetries != 0 || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(due) || ob.RenewalRetryClaimedAt != nil {
		t.Fatalf("after the release: %d, %v, claimed %v; want 0, due again, the claim closed", ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryClaimedAt)
	}

	// Each condition of the claim, one at a time, on the row as it is now.
	for _, tc := range []struct {
		name, set string
		claim     RenewalRetryClaim
	}{
		{"another try count", "", renewalClaim(orgID, 3, now)},
		{"not due", "", renewalClaim(orgID, 0, due.Add(-time.Minute))},
		{"active again", "subscription_status = 'active'", renewalClaim(orgID, 0, now)},
		{"moved to the free plan", "subscription_status = 'canceled'", renewalClaim(orgID, 0, now)},
		{"no failure recorded", "payment_failed_at = NULL", renewalClaim(orgID, 0, now)},
		{"cancelling", "cancel_at_period_end = TRUE", renewalClaim(orgID, 0, now)},
		{"no tries left", "renewal_retries = 5", renewalClaim(orgID, 5, now)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set != "" {
				setBilling(t, c, orgID, tc.set)
				t.Cleanup(func() {
					_, _ = c.getDB().ExecContext(ctx, `UPDATE organization_billing SET subscription_status = 'past_due', cancel_at_period_end = FALSE,
						payment_failed_at = $2, renewal_retries = 0 WHERE organization_id = $1`, orgID, failedAt)
				})
			}
			if ok, err := c.ClaimRenewalRetry(ctx, tc.claim); err != nil || ok {
				t.Errorf("claim = %v (%v), want refused", ok, err)
			}
		})
	}

	// Claimed again, the try named, its failure scheduling the next a day later with the webhook claim in the same
	// transaction.
	if ok, err := c.ClaimRenewalRetry(ctx, renewalClaim(orgID, 0, now)); err != nil || !ok {
		t.Fatalf("claim again = %v (%v)", ok, err)
	}
	tryID := "tr_try1_" + orgID
	if ok, err := c.RecordRenewalRetryPayment(ctx, orgID, 1, tryID); err != nil || !ok {
		t.Fatalf("record = %v (%v)", ok, err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.RenewalRetryPaymentID != tryID || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(now.Add(time.Hour)) ||
		ob.RenewalRetryClaimedAt != nil {
		t.Fatalf("after the record: payment %q, retry_at %v, claimed %v; want named, read back at the claim's lease (%s), the claim closed",
			ob.RenewalRetryPaymentID, ob.RenewalRetryAt, ob.RenewalRetryClaimedAt, now.Add(time.Hour))
	}
	if ok, err := c.ScheduleNextRenewalRetry(ctx, RenewalRetryNext{OrgID: orgID, Retries: 1, PaymentID: "tr_other", DueAt: now.Add(24 * time.Hour)}); err != nil || ok {
		t.Fatalf("a failure of another payment scheduled = %v (%v), want refused", ok, err)
	}
	if claimed, err := c.ClaimWebhookEvent(ctx, tryID, billingstate.EventFailure, orgID); err != nil || !claimed {
		t.Fatalf("webhook claim: %v %v", claimed, err)
	}
	if ok, err := c.ScheduleNextRenewalRetry(ctx, RenewalRetryNext{OrgID: orgID, Retries: 1, PaymentID: tryID, DueAt: now.Add(24 * time.Hour),
		ClaimPaymentID: tryID, ClaimEventType: billingstate.EventFailure}); err != nil || !ok {
		t.Fatalf("schedule next = %v (%v)", ok, err)
	}
	if done, err := c.HasCompletedClaim(ctx, tryID); err != nil || !done {
		t.Errorf("the webhook claim completed = %v (%v), want true, in the schedule's transaction", done, err)
	}
	ob = mustGetBilling(t, c, orgID)
	if ob.RenewalRetries != 1 || ob.RenewalRetryPaymentID != "" || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(now.Add(24*time.Hour)) || ob.RenewalRetryClaimedAt != nil {
		t.Errorf("after the schedule: %d, %q, %v, claimed %v; want 1, no payment, due a day later, no claim",
			ob.RenewalRetries, ob.RenewalRetryPaymentID, ob.RenewalRetryAt, ob.RenewalRetryClaimedAt)
	}

	// A claim left open (its payment never named: a create Mollie answered unclearly) is closed by the next try's
	// schedule as well: the webhook of the try it made settles it.
	setBilling(t, c, orgID, "renewal_retries = 2, renewal_retry_at = NOW() + interval '1 hour', renewal_retry_claimed_at = NOW()")
	if ok, err := c.ScheduleNextRenewalRetry(ctx, RenewalRetryNext{OrgID: orgID, Retries: 2, PaymentID: "tr_try2_unrecorded", DueAt: now.Add(24 * time.Hour)}); err != nil || !ok {
		t.Fatalf("schedule after an open claim = %v (%v)", ok, err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.RenewalRetryClaimedAt != nil || ob.RenewalRetries != 2 {
		t.Errorf("after the schedule of an open claim's try: claimed %v, tries %d; want the claim closed, 2", ob.RenewalRetryClaimedAt, ob.RenewalRetries)
	}

	// The last try's failure ends the tries: none left, none due, none in flight; and only once.
	setBilling(t, c, orgID, "renewal_retries = 5, renewal_retry_at = NULL, renewal_retry_payment_id = 'tr_try5', renewal_retry_claimed_at = NOW()")
	if ok, err := c.EndRenewalRetries(ctx, RenewalRetryEnd{OrgID: orgID, Retries: 5, PaymentID: "tr_other", MaxRetries: 5}); err != nil || ok {
		t.Fatalf("an end for another payment = %v (%v), want refused", ok, err)
	}
	if ok, err := c.EndRenewalRetries(ctx, RenewalRetryEnd{OrgID: orgID, Retries: 5, PaymentID: "tr_try5", MaxRetries: 5}); err != nil || !ok {
		t.Fatalf("end = %v (%v)", ok, err)
	}
	ob = mustGetBilling(t, c, orgID)
	if ob.RenewalRetries != 5 || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" || ob.RenewalRetryClaimedAt != nil ||
		ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil {
		t.Errorf("after the end: %d, %v, %q, claimed %v, %s, failure %v; want 5, nothing due or in flight, no claim, still past due",
			ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt, ob.SubscriptionStatus, ob.PaymentFailedAt)
	}
	if ok, err := c.EndRenewalRetries(ctx, RenewalRetryEnd{OrgID: orgID, Retries: 5, MaxRetries: 5}); err != nil || ok {
		t.Errorf("a second end = %v (%v), want refused: an ending is counted once", ok, err)
	}

	// The clear leaves a past-due team's tries alone, and resets a team whose failure is over.
	if err := c.ClearRenewalRetries(ctx, orgID); err != nil {
		t.Fatal(err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.RenewalRetries != 5 {
		t.Errorf("a past-due team's tries cleared: %d", ob.RenewalRetries)
	}
	setBilling(t, c, orgID, "subscription_status = 'active'")
	if err := c.ClearRenewalRetries(ctx, orgID); err != nil {
		t.Fatal(err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.RenewalRetries != 0 {
		t.Errorf("an active team's leftover tries kept: %d", ob.RenewalRetries)
	}
}

// TestBillingRenewalRetryATryAtMollieIsReadBackAfterItsLease: a try whose payment Mollie named is left alone through the
// claim's lease, then listed for the billing pass to read it back (its webhook has not come); the claim never matches it,
// however due; the wait for a try Mollie still holds open moves its time only for that try and that payment; and its
// failure, settled by the webhook's code, schedules the next try as for any try.
func TestBillingRenewalRetryATryAtMollieIsReadBackAfterItsLease(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	due := now.Add(-time.Hour)
	failedAt := now.Add(-25 * time.Hour)
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, billingstate.ChargeDateFromTime(failedAt))
	seedRenewalFailure(t, c, orgID, failedAt, 0, &due, "")
	listed := func(at time.Time) bool {
		t.Helper()
		ids, err := c.ListRenewalRetriesDue(ctx, at, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if id == orgID {
				return true
			}
		}
		return false
	}

	if ok, err := c.ClaimRenewalRetry(ctx, renewalClaim(orgID, 0, now)); err != nil || !ok {
		t.Fatalf("claim = %v (%v)", ok, err)
	}
	tryID := "tr_try1_" + orgID
	if ok, err := c.RecordRenewalRetryPayment(ctx, orgID, 1, tryID); err != nil || !ok {
		t.Fatalf("record = %v (%v)", ok, err)
	}
	lease := now.Add(time.Hour)
	if listed(lease.Add(-time.Minute)) {
		t.Error("listed inside the claim's lease: its webhook may still come")
	}
	if !listed(lease.Add(time.Minute)) {
		t.Fatal("not listed after the claim's lease: a try whose webhook never comes would hold the tries until day 14")
	}
	if ok, err := c.ClaimRenewalRetry(ctx, renewalClaim(orgID, 1, lease.Add(time.Minute))); err != nil || ok {
		t.Fatalf("a claim over the try at Mollie = %v (%v), want refused: it is read back, never tried over", ok, err)
	}

	again := lease.Add(time.Hour)
	if ok, err := c.WaitOnRenewalRetryPayment(ctx, orgID, 1, "tr_other", again); err != nil || ok {
		t.Errorf("a wait on another payment = %v (%v), want refused", ok, err)
	}
	if ok, err := c.WaitOnRenewalRetryPayment(ctx, orgID, 2, tryID, again); err != nil || ok {
		t.Errorf("a wait at another try = %v (%v), want refused", ok, err)
	}
	if ok, err := c.WaitOnRenewalRetryPayment(ctx, orgID, 1, tryID, again); err != nil || !ok {
		t.Fatalf("wait = %v (%v)", ok, err)
	}
	ob := mustGetBilling(t, c, orgID)
	if ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(again) || ob.RenewalRetryPaymentID != tryID || ob.RenewalRetries != 1 || ob.RenewalRetryClaimedAt != nil {
		t.Fatalf("after the wait: retry_at %v, payment %q, tries %d, claimed %v; want read back at %s, the try kept",
			ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.RenewalRetries, ob.RenewalRetryClaimedAt, again)
	}
	if listed(again.Add(-time.Minute)) || !listed(again.Add(time.Minute)) {
		t.Error("the wait's time is not when the try is listed again")
	}

	// Its failure, applied by the webhook's code (as the webhook would), schedules the next try.
	next := now.Add(24 * time.Hour)
	if ok, err := c.ScheduleNextRenewalRetry(ctx, RenewalRetryNext{OrgID: orgID, Retries: 1, PaymentID: tryID, DueAt: next}); err != nil || !ok {
		t.Fatalf("schedule next = %v (%v)", ok, err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.RenewalRetryPaymentID != "" || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(next) {
		t.Errorf("after the failure: payment %q, retry_at %v; want none in flight, the next try due %s", ob.RenewalRetryPaymentID, ob.RenewalRetryAt, next)
	}
	if ok, err := c.WaitOnRenewalRetryPayment(ctx, orgID, 1, tryID, again); err != nil || ok {
		t.Errorf("a wait after the try was settled = %v (%v), want refused", ok, err)
	}
}

// TestBillingRenewalRetryListOnlyPastDue: the pass reads due tries only, and only past-due teams'.
func TestBillingRenewalRetryListOnlyPastDue(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	due, later := now.Add(-time.Hour), now.Add(time.Hour)
	failedAt := now.Add(-25 * time.Hour)
	next := billingstate.ChargeDateFromTime(now)
	pastDue, notDue, active := uniqueOrgID(t), uniqueOrgID(t), uniqueOrgID(t)
	for _, o := range []string{pastDue, notDue, active} {
		seedBilling(t, c, o, "business", billingstate.StatusActive, 100000, next)
	}
	seedRenewalFailure(t, c, pastDue, failedAt, 0, &due, "")
	seedRenewalFailure(t, c, notDue, failedAt, 0, &later, "")
	seedRenewalFailure(t, c, active, failedAt, 0, &due, "")
	setBilling(t, c, active, "subscription_status = 'active'")

	ids, err := c.ListRenewalRetriesDue(ctx, now, 1000)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		seen[id] = true
	}
	if !seen[pastDue] || seen[notDue] || seen[active] {
		t.Errorf("listed past due %v, not due %v, active %v; want only the past-due team's due try", seen[pastDue], seen[notDue], seen[active])
	}
}

// TestBillingRenewalRetryEveryEndResetsIt: every write that ends a failed payment resets the tries with it, so a try
// never charges a team whose failure is over or which is leaving: a paid renewal, a paid open amount (the cure or a
// try), a new first payment, the clearing of the failure, the dunning expiry, the cancellations, the resume, a
// chargeback and the end of a cancellation.
func TestBillingRenewalRetryEveryEndResetsIt(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	due := now.Add(-time.Hour)
	free := FreeEntitlements{PlanID: "free", PageviewLimit: 10000}
	next := billingstate.ChargeDateFromTime(now.Add(30 * 24 * time.Hour))
	invoice := func(id string) InvoiceMirrorInput {
		return InvoiceMirrorInput{ProviderPaymentID: id, AmountCents: 1240, VATCents: 260, TotalCents: 1500, Currency: "EUR",
			Status: "paid", DocumentType: "invoice", BillingCountry: "BE", OdooSyncStatus: billingstate.OdooPending}
	}
	claim := func(id, eventType, orgID string) error {
		_, err := c.ClaimWebhookEvent(ctx, id, eventType, orgID)
		return err
	}

	cases := []struct {
		name  string
		setup string // a column change the write needs to match
		apply func(orgID string) error
	}{
		{"ApplyRenewal (Mollie's own retry paid)", "", func(o string) error {
			id := "tr_ren_" + o
			if err := claim(id, billingstate.EventRenewal, o); err != nil {
				return err
			}
			return c.ApplyRenewal(ctx, RenewalInput{OrgID: o, CustomerID: "cst_seed", SubscriptionID: "sub_seed", NextChargeOn: next,
				LastPaymentAt: now, LastPaymentID: id, Invoice: invoice(id), WebhookPaymentID: id, WebhookEventType: billingstate.EventRenewal})
		}},
		{"ApplyDunningCure (a paid try or card change)", "", func(o string) error {
			id := "tr_try_" + o
			if err := claim(id, billingstate.EventRenewalRetry, o); err != nil {
				return err
			}
			_, err := c.ApplyDunningCure(ctx, DunningCureInput{RenewalInput: RenewalInput{OrgID: o, CustomerID: "cst_seed", SubscriptionID: "sub_new",
				NextChargeOn: next, LastPaymentAt: now, LastPaymentID: id, Invoice: invoice(id), WebhookPaymentID: id,
				WebhookEventType: billingstate.EventRenewalRetry}, MandateID: "mdt_try", SubscriptionReplaced: true})
			return err
		}},
		{"ApplySubscriptionActivation", "", func(o string) error {
			id := "tr_first_" + o
			if err := claim(id, billingstate.EventFirstPayment, o); err != nil {
				return err
			}
			return c.ApplySubscriptionActivation(ctx, SubscriptionActivationInput{OrgID: o, CustomerID: "cst_seed", SubscriptionID: "sub_act",
				PlanID: "business", Interval: "month", PageviewLimit: 100000, NextChargeOn: next, MandateID: "mdt_act", LastPaymentAt: now,
				LastPaymentID: id, Invoice: invoice(id), WebhookPaymentID: id, WebhookEventType: billingstate.EventFirstPayment})
		}},
		{"ClearPaymentFailedAt", "", func(o string) error { return c.ClearPaymentFailedAt(ctx, o) }},
		{"ExpireDunning", "payment_failed_at = NOW() - interval '30 days'", func(o string) error {
			_, err := c.ExpireDunning(ctx, now.Add(-14*24*time.Hour), free)
			return err
		}},
		{"ApplyCancelAtPeriodEnd", "", func(o string) error { return c.ApplyCancelAtPeriodEnd(ctx, o, now.Add(24*time.Hour)) }},
		{"ApplyImmediateCancel", "", func(o string) error { return c.ApplyImmediateCancel(ctx, o, free) }},
		{"ApplyResume", "", func(o string) error { return c.ApplyResume(ctx, o, "sub_resumed") }},
		{"ApplyChargeback", "", func(o string) error {
			id := "tr_cb_" + o
			if err := claim(id, billingstate.EventChargeback, o); err != nil {
				return err
			}
			return c.ApplyChargeback(ctx, ChargebackInput{OrgID: o, Free: free, WebhookPaymentID: id, WebhookEventType: billingstate.EventChargeback})
		}},
		{"FinalizeCanceledSubscriptions", "cancel_at_period_end = TRUE, cancel_effective_at = NOW() - interval '1 hour'", func(o string) error {
			_, err := c.FinalizeCanceledSubscriptions(ctx, now, free)
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orgID := uniqueOrgID(t)
			seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, next)
			seedRenewalFailure(t, c, orgID, now.Add(-2*24*time.Hour), 3, &due, "")
			setBilling(t, c, orgID, "renewal_retry_claimed_at = NOW() - interval '2 hours'")
			// A takeover from Mollie (migration 330) ends with it too.
			setBilling(t, c, orgID, "renewal_takeover_at = NOW() - interval '1 day'")
			// The end of the tries and its email (migration 331): a failure that ends owes no retries-ended email.
			setBilling(t, c, orgID, "renewal_retries_ended_at = NOW() - interval '3 hours', renewal_retries_ended_notified_at = NOW() - interval '2 hours'")
			// The failure's open amount and a Pay now of it (migration 321) end with it too.
			setBilling(t, c, orgID, "open_amount_cents = 2420, open_amount_currency = 'EUR', pay_now_payment_id = 'tr_paynow', "+
				"pay_now_started_at = NOW() - interval '2 hours', mollie_retry_payment_id = 'tr_mollie_retry'")
			if tc.setup != "" {
				setBilling(t, c, orgID, tc.setup)
			}
			if err := tc.apply(orgID); err != nil {
				t.Fatalf("apply: %v", err)
			}
			ob := mustGetBilling(t, c, orgID)
			if ob.RenewalRetries != 0 || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" || ob.RenewalRetryClaimedAt != nil {
				t.Errorf("tries after %s: %d, retry_at %v, payment %q, claimed %v; want reset", tc.name, ob.RenewalRetries, ob.RenewalRetryAt,
					ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt)
			}
			if ob.OpenAmountCents != nil || ob.OpenAmountCurrency != "" || ob.PayNowPaymentID != "" || ob.PayNowStartedAt != nil {
				t.Errorf("open amount and Pay now after %s: %v %q, payment %q, started %v; want reset", tc.name, ob.OpenAmountCents,
					ob.OpenAmountCurrency, ob.PayNowPaymentID, ob.PayNowStartedAt)
			}
			if ob.MollieRetryPaymentID != "" {
				t.Errorf("Mollie's own retry after %s: %q; want reset (migration 322)", tc.name, ob.MollieRetryPaymentID)
			}
			if ob.RenewalTakeoverAt != nil {
				t.Errorf("the takeover after %s: %v; want reset (migration 330)", tc.name, ob.RenewalTakeoverAt)
			}
			if ob.RenewalRetriesEndedAt != nil || ob.RenewalRetriesEndedNotifiedAt != nil {
				t.Errorf("the end of the tries after %s: %v, notified %v; want reset (migration 331)", tc.name,
					ob.RenewalRetriesEndedAt, ob.RenewalRetriesEndedNotifiedAt)
			}
		})
	}
}

// TestBillingRenewalRetryTakeoverClaimIsACompareAndSet: the reconciler's claim on taking a failed renewal over from
// Mollie (migration 330) matches only a past-due team with the failure read, on the subscription read, not cancelling
// and holding no tries, and is read back on the row; a claim left behind is moved by the next. The give-back matches
// only the claim it was given and only while the team holds no tries, and the tries joined after a takeover keep it.
//
// MUTATION CHECK: drop "renewal_retry_at IS NULL" from the claim, and a team already on the tries is claimed; drop
// "renewal_takeover_at = $2" from the give-back, and another claim's moment is given back.
func TestBillingRenewalRetryTakeoverClaimIsACompareAndSet(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	failedAt := now.Add(-49 * time.Hour)
	next := billingstate.ChargeDateFromTime(now)
	claim := func(orgID string, at time.Time) RenewalTakeoverClaim {
		return RenewalTakeoverClaim{OrgID: orgID, FailedAt: failedAt, SubscriptionID: "sub_seed", At: at}
	}

	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, next)
	seedRenewalFailure(t, c, orgID, failedAt, 0, nil, "")
	if ok, err := c.ClaimRenewalTakeover(ctx, claim(orgID, now.Add(-time.Hour))); err != nil || !ok {
		t.Fatalf("claim = %v (%v), want claimed", ok, err)
	}
	if ok, err := c.ClaimRenewalTakeover(ctx, claim(orgID, now)); err != nil || !ok {
		t.Fatalf("a claim over one left behind = %v (%v), want it moved", ok, err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.RenewalTakeoverAt == nil || !ob.RenewalTakeoverAt.Equal(now) {
		t.Fatalf("takeover read back %v, want %v", ob.RenewalTakeoverAt, now)
	}
	if ok, err := c.ReleaseRenewalTakeover(ctx, orgID, now.Add(-time.Hour)); err != nil || ok {
		t.Errorf("a give-back of another claim's moment = %v (%v), want refused", ok, err)
	}
	if ok, err := c.ReleaseRenewalTakeover(ctx, orgID, now); err != nil || !ok {
		t.Fatalf("give-back = %v (%v), want given back", ok, err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.RenewalTakeoverAt != nil {
		t.Fatalf("after the give-back: %v, want none", ob.RenewalTakeoverAt)
	}

	// Joined after the takeover: the tries keep it, and no give-back takes it from them.
	if ok, err := c.ClaimRenewalTakeover(ctx, claim(orgID, now)); err != nil || !ok {
		t.Fatalf("claim again = %v (%v)", ok, err)
	}
	if ok, err := c.StartRenewalRetries(ctx, RenewalRetryStart{OrgID: orgID, FailedAt: failedAt, Retries: 0, DueAt: now}); err != nil || !ok {
		t.Fatalf("join after the takeover = %v (%v)", ok, err)
	}
	if ok, err := c.ReleaseRenewalTakeover(ctx, orgID, now); err != nil || ok {
		t.Errorf("a give-back after the team joined = %v (%v), want refused", ok, err)
	}
	if ok, err := c.ClaimRenewalTakeover(ctx, claim(orgID, now.Add(time.Hour))); err != nil || ok {
		t.Errorf("a claim on a team on the tries = %v (%v), want refused", ok, err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.RenewalTakeoverAt == nil || !ob.RenewalTakeoverAt.Equal(now) || ob.RenewalRetryAt == nil {
		t.Errorf("after the join: takeover %v, due %v; want the takeover kept with the tries", ob.RenewalTakeoverAt, ob.RenewalRetryAt)
	}

	for _, tc := range []struct{ name, set string }{
		{"not past due", "subscription_status = 'active'"},
		{"cancelling", "cancel_at_period_end = TRUE"},
		{"another failure", "payment_failed_at = NOW() - interval '3 days'"},
		{"another subscription", "billing_subscription_id = 'sub_other'"},
		{"tries already used", "renewal_retries = 5"},
		{"a try due", "renewal_retry_at = NOW()"},
		{"a try in flight", "renewal_retry_payment_id = 'tr_try'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := uniqueOrgID(t)
			seedBilling(t, c, o, "business", billingstate.StatusActive, 100000, next)
			seedRenewalFailure(t, c, o, failedAt, 0, nil, "")
			setBilling(t, c, o, tc.set)
			if ok, err := c.ClaimRenewalTakeover(ctx, claim(o, now)); err != nil || ok {
				t.Errorf("claim = %v (%v), want refused", ok, err)
			}
			if ob := mustGetBilling(t, c, o); ob.RenewalTakeoverAt != nil {
				t.Errorf("takeover written: %v", ob.RenewalTakeoverAt)
			}
		})
	}
}
