package plans

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
)

// The Community Edition's entitlements (an internal note, Phase 1).
//
// There is no billing in the Community Edition, so every team has the same entitlements, whatever its
// organization_billing row says (there is none). Each exported function in plans.go answers for the Community
// Edition first:
//
//   - SiteLimit: no cap.
//   - SiteRetentionMonths and MaxRetentionMonths: the operator's RETENTION_MONTHS, ten years when unset.
//   - APIUnitsPerMonth, BarryQuestionsPerMonth, MaxAPIKeys: Business's numbers (CommunityMirrorsPlan), through the
//     same quota code and the same API headers as Cloud.
//
// "community" is deliberately NOT in planOrder: that map is Cloud's list of billing plans, and a member there would
// change longestRetentionMonths, the retention every unknown Cloud plan id gets.

// CommunityMirrorsPlan is the Cloud plan whose budgets the Community Edition uses.
const CommunityMirrorsPlan = "business"

// DefaultCommunityRetentionMonths is how long a Community Edition install keeps data when RETENTION_MONTHS is unset:
// ten years.
const DefaultCommunityRetentionMonths = 120

// MaxCommunityRetentionMonths bounds RETENTION_MONTHS: a hundred years.
const MaxCommunityRetentionMonths = 1200

// CommunityRetentionMonths reads RETENTION_MONTHS: a whole number of months from 1 to MaxCommunityRetentionMonths, or
// DefaultCommunityRetentionMonths when unset. config.Load and config.LoadDatabase call it at boot in the Community
// Edition, so a bad value stops the process before any retention is applied.
func CommunityRetentionMonths() (int, error) {
	raw := strings.TrimSpace(os.Getenv("RETENTION_MONTHS"))
	if raw == "" {
		return DefaultCommunityRetentionMonths, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > MaxCommunityRetentionMonths {
		return 0, fmt.Errorf("RETENTION_MONTHS must be a whole number of months from 1 to %d, got %q",
			MaxCommunityRetentionMonths, raw)
	}
	return n, nil
}

// communityRetentionMonths is the value every retention reader uses, read once. config refuses a bad value at boot,
// so the fallback below is never taken by a binary that loaded its config; it logs loudly if it ever is.
var communityRetentionMonths = sync.OnceValue(func() int {
	n, err := CommunityRetentionMonths()
	if err != nil {
		slog.Error("plans: unusable RETENTION_MONTHS, keeping ten years", "error", err)
		return DefaultCommunityRetentionMonths
	}
	return n
})
