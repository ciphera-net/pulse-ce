package ga4

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/googleoauth"
)

// The adapter against the REAL Google APIs and our own staging property (M5-l gate 2), opt-in:
//
//	GA4_LIVE_CREDENTIAL_FILE=/path/to/credential.json GA4_LIVE_CLIENT_ID=… GA4_LIVE_CLIENT_SECRET_FILE=/path \
//	GA4_LIVE_PROPERTY=properties/556606761 go test -run Live ./internal/dataimport/source/ga4/
//
// The credential file holds the JSON a GA4 import seals ({"refresh_token", "access_token", "expiry"}),
// read from a file and never printed. It lists the account's properties, plans the property and runs
// one day's daily step — enough to confirm every wire shape the fixtures assume, and the user-metrics
// 403's wording (classify's isUserMetricsDisabled) if the property has user metrics off.
func TestDataImportGA4LiveContract(t *testing.T) {
	credFile, secretFile := os.Getenv("GA4_LIVE_CREDENTIAL_FILE"), os.Getenv("GA4_LIVE_CLIENT_SECRET_FILE")
	property, clientID := os.Getenv("GA4_LIVE_PROPERTY"), os.Getenv("GA4_LIVE_CLIENT_ID")
	if credFile == "" || secretFile == "" || property == "" || clientID == "" {
		t.Skip("GA4_LIVE_CREDENTIAL_FILE, GA4_LIVE_CLIENT_SECRET_FILE, GA4_LIVE_CLIENT_ID and GA4_LIVE_PROPERTY are not set")
	}
	cred, err := os.ReadFile(credFile)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := os.ReadFile(secretFile)
	if err != nil {
		t.Fatal(err)
	}
	a := New(allCollecting(), googleoauth.New(clientID, strings.TrimSpace(string(secret))))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	job := dataimport.Job{SiteID: "site-1", PropertyID: property, Credential: cred}
	props, err := a.ListProperties(ctx, job)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	t.Logf("%d properties listed", len(props))
	plan, err := a.Plan(ctx, dataimport.PlanRequest{Job: job})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	t.Logf("plan %s → %s in %s, %d steps", plan.RangeStart, plan.RangeEnd, plan.SourceTimezone, len(plan.Steps))
	job.SourceTimezone = plan.SourceTimezone
	res, err := a.FetchStep(ctx, job, dataimport.Step{Report: ReportDaily, Start: plan.RangeEnd, End: plan.RangeEnd}, 0)
	if err != nil {
		t.Fatalf("daily step: %v", err)
	}
	t.Logf("daily step: %d rows, flags %v", len(res.Rows.Daily), res.Flags)
}
