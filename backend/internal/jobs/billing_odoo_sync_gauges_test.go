//go:build !community

package jobs

import (
	"os"
	"strings"
	"testing"
)

// publishBacklogGauges reads three independent things and sets a gauge group for each.
// Until 03-11-2026 it had a bare `return` between the groups, so a failure counting the
// INVOICE backlog silently stopped the REFUND gauges being published that tick — and
// because they are plain gauges they held their previous values rather than dropping out,
// so the symptom was a refund age frozen at a healthy number for an unrelated reason.
// run() returns RunSuccess regardless, so the worker heartbeat kept advancing and
// PulseBillingOdooSyncWorkerStale stayed green throughout.
//
// The function takes a concrete *database.Client, so making one query fail on demand would
// need a real database and an injected fault. This guards the property statically instead,
// in the idiom the migration tests use: the regression is somebody restoring the sequential
// `return` shape, and that is visible in the source.
func TestPublishBacklogGaugesHasNoEarlyReturn(t *testing.T) {
	b, err := os.ReadFile("billing_odoo_sync.go")
	if err != nil {
		t.Fatalf("read billing_odoo_sync.go: %v", err)
	}
	src := string(b)

	const marker = "func (w *BillingOdooSyncWorker) publishBacklogGauges(ctx context.Context) {"
	i := strings.Index(src, marker)
	if i < 0 {
		t.Fatalf("publishBacklogGauges not found — was it renamed? Update this guard rather than deleting it.")
	}
	rest := src[i+len(marker):]
	// The function body ends at the first line that is exactly "}" at column 0.
	j := strings.Index(rest, "\n}")
	if j < 0 {
		t.Fatalf("could not find the end of publishBacklogGauges")
	}
	body := rest[:j]

	// 1. No early exit. The function returns nothing, so ANY return in it is an early exit
	//    that skips a later gauge group.
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == "return" {
			t.Errorf("publishBacklogGauges contains a bare `return`:\n\t%s\n"+
				"Every gauge group must be independent: an error reading one must not leave the "+
				"others stale, because they are plain gauges that then hold their previous values "+
				"while the worker heartbeat keeps advancing. Use `if x, err := …; err != nil { log } "+
				"else { set }` per group.", strings.TrimSpace(line))
		}
	}

	// 2. All three groups are still here, so (1) cannot pass vacuously by someone deleting a group.
	for _, want := range []string{
		"CountInvoicesByOdooSyncStatus",
		"OldestPendingOdooSyncAge",
		"CountInFlightRefundIntents",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("publishBacklogGauges no longer reads %s — if a gauge group was removed on "+
				"purpose, drop it from this list too; otherwise the no-early-return check above "+
				"passes while a gauge has simply stopped being published.", want)
		}
	}

	// 3. Each group logs its own failure. A silently swallowed error is the other way this
	//    becomes invisible.
	if n := strings.Count(body, "slog.Error("); n != 3 {
		t.Errorf("publishBacklogGauges has %d slog.Error calls, want 3 — one per gauge group", n)
	}
}
