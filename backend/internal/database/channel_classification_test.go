package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestChannelClassificationCaseInsensitive pins the F7 classifier half against
// real SQL: channelCaseExpr's referrer rules were case-SENSITIVE (`LIKE
// '%chatgpt.%'`, `IN ('ChatGPT', …)`), while ingest historically wrote spellings
// like `Chatgpt.com` (the capitalise-default) — so those rows fell through to the
// `Referral` catch-all. Measured on production: the AI channel showed 4 pageviews
// where 12 was true, and at 3 visitors the row fell under the n>=5 floor that shared
// dashboards had until 21-10-2026 (D8) and vanished from them entirely.
//
// The historical rows are NOT rewritten; the classifier is what must accept every
// case variant, so history and future traffic both classify correctly.
//
// MUTATION CHECK: drop any LOWER() from channelCaseExpr's referrer branches and
// the mixed-case rows here reclassify as Referral — red.
func TestChannelClassificationCaseInsensitive(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	insert := func(referrer string) {
		t.Helper()
		_, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, referrer)
			VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4, $5)`,
			uuid.New().String(), site.ID, uuid.New().String()[:32], time.Now().Add(-time.Hour), referrer)
		if err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	// The exact production damage shapes: capitalised hostname (utm default
	// branch), lowercase hostname (document referrer), display token.
	insert("Chatgpt.com")
	insert("chatgpt.com")
	insert("ChatGPT")
	// Bare lowercase token, NO dot: only the IN-list's own LOWER() can classify
	// this one — the hostname rows above all satisfy the LIKE branches, so
	// without this row a half-revert of just the IN-list survives the test
	// (proven by the 18-08 review round's surviving mutant).
	insert("chatgpt")
	insert("Linkedin.com")         // social, capitalised hostname
	insert("DIRECT")               // Direct written in another case must stay Direct, not Referral
	insert("blog.partner-site.io") // a genuine referral stays Referral

	rows, err := db.GetChannelStats(context.Background(), site.ID, time.Now().Add(-24*time.Hour), time.Now(), nil)
	if err != nil {
		t.Fatalf("GetChannelStats: %v", err)
	}

	got := map[string]int{}
	for _, r := range rows {
		got[r.Channel] = r.Pageviews
	}

	if got["AI"] != 4 {
		t.Errorf("AI channel pageviews = %d, want 4 (Chatgpt.com + chatgpt.com + ChatGPT + chatgpt); rows: %v", got["AI"], got)
	}
	if got["Organic Social"] != 1 {
		t.Errorf("Organic Social pageviews = %d, want 1 (Linkedin.com); rows: %v", got["Organic Social"], got)
	}
	if got["Direct"] != 1 {
		t.Errorf("Direct pageviews = %d, want 1 (DIRECT); rows: %v", got["Direct"], got)
	}
	if got["Referral"] != 1 {
		t.Errorf("Referral pageviews = %d, want exactly 1 (blog.partner-site.io only); rows: %v", got["Referral"], got)
	}
}
