//go:build !community

package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// These tests exercise MollieBalanceSyncWorker.run against a mocked MollieOrgAPI,
// an httptest JSON-RPC Odoo double, and DB-backed mirror rows in a fully-migrated
// database (TEST_DATABASE_URL, same pattern as internal/database/billing_tx_test.go
// — the notification dbtesting.OpenDB stubs do NOT include mollie_balance_transactions,
// so the migrated DSN is required). Self-skips when TEST_DATABASE_URL is unset.
//
//   docker run -d --name balsync-test-pg -p 55432:5432 \
//     -e POSTGRES_USER=pulse -e POSTGRES_PASSWORD=pulse_test -e POSTGRES_DB=pulse_test postgres:16-alpine
//   DATABASE_URL=postgres://pulse:pulse_test@localhost:55432/pulse_test?sslmode=disable go run ./cmd/migrate
//   TEST_DATABASE_URL=postgres://pulse:pulse_test@localhost:55432/pulse_test?sslmode=disable go test ./internal/jobs/ -run MollieBalanceSync

// ---------- test DB ----------

func balanceSyncTestDB(t *testing.T) *database.Client {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping mollie balance sync integration test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM mollie_balance_transactions WHERE id LIKE 'baltr_test_%'`)
		_ = db.Close()
	})
	// Start each test from a clean slate for the ids it uses.
	if _, err := db.Exec(`DELETE FROM mollie_balance_transactions WHERE id LIKE 'baltr_test_%'`); err != nil {
		t.Fatalf("clean mirror table: %v", err)
	}
	return database.NewClientFromDB(db)
}

// ---------- mock MollieOrgAPI ----------

type mockMollieOrg struct {
	balances []billing.MollieBalance
	// pages maps a balanceID to an ordered list of pages; each call to
	// ListBalanceTransactions returns the next page and the next-cursor (page index
	// as a synthetic id, "" on the last page).
	pages    map[string][][]billing.MollieBalanceTransaction
	pageIdx  map[string]int
	invoices []billing.MollieOrgInvoice

	mu             sync.Mutex
	listInvCalls   int
	fetchPDFCalls  int
	listBalTxCalls int
}

func (m *mockMollieOrg) ListBalances(ctx context.Context) ([]billing.MollieBalance, error) {
	return m.balances, nil
}

func (m *mockMollieOrg) ListBalanceTransactions(ctx context.Context, balanceID, fromID string) ([]billing.MollieBalanceTransaction, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listBalTxCalls++
	pages := m.pages[balanceID]
	idx := m.pageIdx[balanceID]
	if idx >= len(pages) {
		return nil, "", nil
	}
	page := pages[idx]
	m.pageIdx[balanceID] = idx + 1
	next := ""
	if idx+1 < len(pages) {
		next = "cursor" // non-empty → caller requests another page
	}
	return page, next, nil
}

func (m *mockMollieOrg) ListInvoices(ctx context.Context) ([]billing.MollieOrgInvoice, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listInvCalls++
	return m.invoices, nil
}

func (m *mockMollieOrg) FetchInvoicePDF(ctx context.Context, pdfURL string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fetchPDFCalls++
	return []byte("%PDF-1.4 fake"), nil
}

// ---------- Odoo JSON-RPC double ----------

// odooDouble is an httptest JSON-RPC server that routes on (model, op) and lets a
// test program the result per (model, op). It records every create call so tests
// can assert how many statement lines / vendor bills were minted. journalIDs maps
// a journal search to its result (empty slice → journal missing).
type odooDouble struct {
	t      *testing.T
	server *httptest.Server

	mu           sync.Mutex
	createCalls  map[string]int                      // model → count of create calls
	createVals   map[string][]map[string]interface{} // model → each create's vals map
	nextID       int
	journalFound bool // account.journal search returns [21] when true, [] when false
	moveExists   bool // account.move search returns [999] when true (dedup hit)
}

func newOdooDouble(t *testing.T) *odooDouble {
	d := &odooDouble{t: t, createCalls: map[string]int{}, createVals: map[string][]map[string]interface{}{}, nextID: 1000, journalFound: true}
	d.server = httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(d.server.Close)
	return d
}

// install points the package-level Odoo singleton at this double.
func (d *odooDouble) install() {
	billing.InitOdoo(d.server.URL, "pulse_test", "test-key", 2)
}

func (d *odooDouble) creates(model string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.createCalls[model]
}

// stmtLineAmounts returns the `amount` field (euros) of every statement-line
// create, in call order.
func (d *odooDouble) stmtLineAmounts() []float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []float64
	for _, v := range d.createVals["account.bank.statement.line"] {
		if amt, ok := v["amount"].(float64); ok {
			out = append(out, amt)
		}
	}
	return out
}

func (d *odooDouble) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Params struct {
			Method string        `json:"method"`
			Args   []interface{} `json:"args"`
		} `json:"params"`
	}
	_ = json.Unmarshal(body, &req)

	var model, op string
	if req.Params.Method == "execute_kw" && len(req.Params.Args) >= 6 {
		model, _ = req.Params.Args[3].(string)
		op, _ = req.Params.Args[4].(string)
	}

	d.mu.Lock()
	var result interface{}
	switch {
	case op == "search" && model == "account.journal":
		if d.journalFound {
			result = []int{21}
		} else {
			result = []int{}
		}
	case op == "search" && model == "account.move":
		if d.moveExists {
			result = []int{999}
		} else {
			result = []int{}
		}
	case op == "search":
		// statement-line dedup, partner/country lookups, capability probes: no hit.
		result = []int{}
	case op == "fields_get":
		// capability probe (not used on this path, but answer safely).
		result = map[string]interface{}{}
	case op == "create":
		d.createCalls[model]++
		// create positional args: [[vals]] — record the first vals map.
		if len(req.Params.Args) >= 6 {
			if outer, ok := req.Params.Args[5].([]interface{}); ok && len(outer) > 0 {
				if vals, ok := outer[0].(map[string]interface{}); ok {
					d.createVals[model] = append(d.createVals[model], vals)
				}
			}
		}
		d.nextID++
		result = d.nextID
	default:
		result = []int{}
	}
	d.mu.Unlock()

	resp := map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": result}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// ---------- helpers ----------

func newTestWorker(db *database.Client, cfg *config.Config) *MollieBalanceSyncWorker {
	// lock nil (single-instance), alerter nil (Fire is nil-safe).
	return NewMollieBalanceSyncWorker(db, cfg, nil, nil, 6*time.Hour)
}

func testCfg() *config.Config {
	// Must start with the "access_" org-token prefix or the worker treats it as
	// unconfigured and no-ops (see run()).
	return &config.Config{MollieOrgToken: "access_test_token", OdooMollieJournalCode: "MOL1"}
}

func mustGetRow(t *testing.T, db *database.Client, id string) database.MollieBalanceTransaction {
	t.Helper()
	rows, err := db.ListBalanceTxDueOdooSync(context.Background(), time.Now().Add(365*24*time.Hour), 100)
	if err != nil {
		t.Fatalf("list due: %v", err)
	}
	for _, r := range rows {
		if r.ID == id {
			return r
		}
	}
	// Not due (synced/skipped) — read directly.
	var m database.MollieBalanceTransaction
	err = db.DB().QueryRow(`SELECT id, type, amount_cents, initial_cents, odoo_sync_status, odoo_sync_attempts, odoo_statement_line_ids FROM mollie_balance_transactions WHERE id=$1`, id).
		Scan(&m.ID, &m.Type, &m.AmountCents, &m.InitialCents, &m.OdooSyncStatus, &m.OdooSyncAttempts, &m.OdooStatementLineIDs)
	if err != nil {
		t.Fatalf("read row %s: %v", id, err)
	}
	return m
}

// ---------- tests ----------

// TestMollieBalanceSyncPullIdempotent: pulling the same transactions twice
// mirrors each id exactly once (ON CONFLICT DO NOTHING). The worker re-walks the
// full ledger every pass (no watermark cursor); the dedup keeps the second walk a
// no-op, and the already-synced rows are not re-booked.
func TestMollieBalanceSyncPullIdempotent(t *testing.T) {
	db := balanceSyncTestDB(t)
	cfg := testCfg()
	od := newOdooDouble(t)
	od.install()
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })

	now := time.Now().UTC()
	mock := &mockMollieOrg{
		balances: []billing.MollieBalance{{ID: "bal_test", Currency: "EUR"}},
		pages: map[string][][]billing.MollieBalanceTransaction{
			"bal_test": {{
				{ID: "baltr_test_1", BalanceID: "bal_test", Type: "outgoing-transfer", ResultCents: -5000, CreatedAt: now},
				{ID: "baltr_test_2", BalanceID: "bal_test", Type: "movement", ResultCents: 100, CreatedAt: now.Add(-time.Hour)},
			}},
		},
		pageIdx: map[string]int{},
	}
	billing.SetMollieOrgClientForTest(mock)

	w := newTestWorker(db, cfg)
	w.run(context.Background())

	// Second run: the worker re-walks the whole ledger; re-listing the same page
	// must insert nothing new (ON CONFLICT DO NOTHING). Reset the page index so the
	// mock re-serves the same page.
	mock.pageIdx["bal_test"] = 0
	w.run(context.Background())

	var count int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM mollie_balance_transactions WHERE id LIKE 'baltr_test_%'`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2 {
		t.Fatalf("expected 2 mirrored rows after dup pull, got %d", count)
	}
	// Both booked as single statement lines.
	if got := od.creates("account.bank.statement.line"); got != 2 {
		t.Fatalf("expected 2 statement lines, got %d", got)
	}
}

// TestMollieBalanceSyncFeeSplit: a payment-type transaction whose gross differs
// from its net books TWO statement lines (gross + negative fee).
func TestMollieBalanceSyncFeeSplit(t *testing.T) {
	db := balanceSyncTestDB(t)
	cfg := testCfg()
	od := newOdooDouble(t)
	od.install()
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })

	now := time.Now().UTC()
	mock := &mockMollieOrg{
		balances: []billing.MollieBalance{{ID: "bal_test", Currency: "EUR"}},
		pages: map[string][][]billing.MollieBalanceTransaction{
			// gross 1210, net 1181 → fee 29 deducted.
			"bal_test": {{
				{ID: "baltr_test_pay", BalanceID: "bal_test", Type: "payment",
					ResultCents: 1181, InitialCents: 1210, CreatedAt: now,
					ContextJSON: `{"paymentId":"tr_ABC"}`},
			}},
		},
		pageIdx: map[string]int{},
	}
	billing.SetMollieOrgClientForTest(mock)

	newTestWorker(db, cfg).run(context.Background())

	if got := od.creates("account.bank.statement.line"); got != 2 {
		t.Fatalf("fee-split payment should book 2 lines, got %d", got)
	}
	// gross line = +€12.10 (initial), fee line = €11.81-€12.10 = -€0.29.
	amounts := od.stmtLineAmounts()
	if len(amounts) != 2 || amounts[0] != 12.10 || amounts[1] != -0.29 {
		t.Fatalf("fee-split amounts wrong: got %v, want [12.10 -0.29]", amounts)
	}
	row := mustGetRow(t, db, "baltr_test_pay")
	if row.OdooSyncStatus != "synced" {
		t.Fatalf("expected synced, got %q", row.OdooSyncStatus)
	}
	// two csv line ids recorded.
	if row.OdooStatementLineIDs == "" || len(splitCSV(row.OdooStatementLineIDs)) != 2 {
		t.Fatalf("expected 2 statement-line ids, got %q", row.OdooStatementLineIDs)
	}
}

// TestMollieBalanceSyncJournalMissing: when the bank journal is absent, due rows
// stay pending (not failed, not skipped) and attempts are not bumped.
func TestMollieBalanceSyncJournalMissing(t *testing.T) {
	db := balanceSyncTestDB(t)
	cfg := testCfg()
	od := newOdooDouble(t)
	od.journalFound = false
	od.install()
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })

	now := time.Now().UTC()
	mock := &mockMollieOrg{
		balances: []billing.MollieBalance{{ID: "bal_test", Currency: "EUR"}},
		pages: map[string][][]billing.MollieBalanceTransaction{
			"bal_test": {{
				{ID: "baltr_test_a", BalanceID: "bal_test", Type: "movement", ResultCents: 500, CreatedAt: now},
				{ID: "baltr_test_b", BalanceID: "bal_test", Type: "movement", ResultCents: 600, CreatedAt: now.Add(-time.Hour)},
			}},
		},
		pageIdx: map[string]int{},
	}
	billing.SetMollieOrgClientForTest(mock)

	newTestWorker(db, cfg).run(context.Background())

	for _, id := range []string{"baltr_test_a", "baltr_test_b"} {
		row := mustGetRow(t, db, id)
		if row.OdooSyncStatus != "pending" {
			t.Fatalf("%s: expected pending on missing journal, got %q", id, row.OdooSyncStatus)
		}
		if row.OdooSyncAttempts != 0 {
			t.Fatalf("%s: attempts must not bump on config fault, got %d", id, row.OdooSyncAttempts)
		}
	}
	if got := od.creates("account.bank.statement.line"); got != 0 {
		t.Fatalf("no lines should be created when journal missing, got %d", got)
	}
}

// TestMollieBalanceSyncBackoffAndAttempts: a transaction whose Odoo booking fails
// is marked failed with attempts incrementing across runs; the row remains on the
// failure ladder (this proves the 5-attempt alert boundary is reachable — the
// alerter is nil here, so we assert the attempt count that would trip it).
func TestMollieBalanceSyncBackoffAndAttempts(t *testing.T) {
	db := balanceSyncTestDB(t)
	cfg := testCfg()
	// Odoo double that errors on statement-line create (journal resolves, create fails).
	od := &odooDouble{t: t, createCalls: map[string]int{}, nextID: 1000, journalFound: true}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Params struct {
				Method string        `json:"method"`
				Args   []interface{} `json:"args"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		var model, op string
		if len(req.Params.Args) >= 6 {
			model, _ = req.Params.Args[3].(string)
			op, _ = req.Params.Args[4].(string)
		}
		resp := map[string]interface{}{"jsonrpc": "2.0", "id": 1}
		switch {
		case op == "search" && model == "account.journal":
			resp["result"] = []int{21}
		case op == "search":
			resp["result"] = []int{}
		case op == "create" && model == "account.bank.statement.line":
			resp["error"] = map[string]interface{}{"code": 200, "message": "boom", "data": map[string]interface{}{"message": "odoo down"}}
		default:
			resp["result"] = []int{}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	billing.InitOdoo(srv.URL, "pulse_test", "test-key", 2)
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })
	_ = od

	now := time.Now().UTC()
	// Seed one due row directly so we control attempts across runs without re-pulling.
	if _, err := db.UpsertMollieBalanceTransactions(context.Background(), []database.MollieBalanceTransaction{
		{ID: "baltr_test_fail", BalanceID: "bal_test", Type: "movement", AmountCents: 700, Currency: "EUR", TransactionAt: now},
	}); err != nil {
		t.Fatalf("seed row: %v", err)
	}
	// No pull: empty Mollie mock so run() only does phase B/C.
	billing.SetMollieOrgClientForTest(&mockMollieOrg{pages: map[string][][]billing.MollieBalanceTransaction{}, pageIdx: map[string]int{}})

	w := newTestWorker(db, cfg)
	// Drive five attempts. Each run books the one due row; because create fails the
	// row is marked failed and its next_attempt_at pushed into the future, so we
	// clear next_attempt_at between runs to keep it due (backoff itself is tested in
	// the database package).
	for i := 1; i <= mollieBalanceSyncAlertAttempts; i++ {
		w.pushDueTransactions(context.Background(), billing.GlobalOdooClient())
		row := mustGetRow(t, db, "baltr_test_fail")
		if row.OdooSyncStatus != "failed" {
			t.Fatalf("attempt %d: expected failed, got %q", i, row.OdooSyncStatus)
		}
		if row.OdooSyncAttempts != i {
			t.Fatalf("expected attempts=%d, got %d", i, row.OdooSyncAttempts)
		}
		// Make it due again for the next iteration.
		//
		// NULL, not NOW(). NOW() is the DATABASE's clock, and pushDueTransactions
		// reads the due list with the WORKER PROCESS's clock — so on the Kubernetes
		// CI backend, where postgres and the test are separate pods with independent
		// clocks, a postgres node a few ms ahead excluded this row and the next
		// iteration silently made no attempt ("expected attempts=2, got 1").
		// ListBalanceTxDueOdooSync already treats a NULL next-attempt as due, which
		// is true under any clock. Same invariant the production upserts now hold.
		if _, err := db.DB().Exec(`UPDATE mollie_balance_transactions SET odoo_next_attempt_at = NULL WHERE id = 'baltr_test_fail'`); err != nil {
			t.Fatalf("reset next_attempt: %v", err)
		}
	}
}

// TestMollieBalanceSyncFeeInvoiceDedup: a Mollie fee invoice is booked once; a
// second run where Odoo already has the move (dedup hit) creates no new bill.
func TestMollieBalanceSyncFeeInvoiceDedup(t *testing.T) {
	db := balanceSyncTestDB(t)
	cfg := testCfg()
	od := newOdooDouble(t)
	od.install()
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })

	mock := &mockMollieOrg{
		balances: []billing.MollieBalance{}, // no balances → skip phase A/B
		pages:    map[string][][]billing.MollieBalanceTransaction{},
		pageIdx:  map[string]int{},
		invoices: []billing.MollieOrgInvoice{
			{ID: "inv_1", Reference: "2026.08.0001", Status: "paid", NetCents: 1500, IssuedAt: time.Now().UTC(), PDFURL: "https://mollie.test/inv.pdf"},
		},
	}
	billing.SetMollieOrgClientForTest(mock)

	w := newTestWorker(db, cfg)
	w.run(context.Background())
	if got := od.creates("account.move"); got != 1 {
		t.Fatalf("first run should book 1 vendor bill, got %d", got)
	}

	// Second run: Odoo now reports the move exists (dedup hit) → no new create.
	od.mu.Lock()
	od.moveExists = true
	od.mu.Unlock()
	w.run(context.Background())
	if got := od.creates("account.move"); got != 1 {
		t.Fatalf("dedup: vendor bill should not be re-created, got %d creates", got)
	}
}

// TestMollieBalanceSyncDisabled: with no org token the worker no-ops (no Mollie
// or Odoo calls).
func TestMollieBalanceSyncDisabled(t *testing.T) {
	db := balanceSyncTestDB(t)
	cfg := &config.Config{MollieOrgToken: "", OdooMollieJournalCode: "MOL1"}
	od := newOdooDouble(t)
	od.install()
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })
	mock := &mockMollieOrg{pages: map[string][][]billing.MollieBalanceTransaction{}, pageIdx: map[string]int{}}
	billing.SetMollieOrgClientForTest(mock)

	newTestWorker(db, cfg).run(context.Background())

	if mock.listInvCalls != 0 || mock.listBalTxCalls != 0 {
		t.Fatalf("disabled worker must not call Mollie (inv=%d baltx=%d)", mock.listInvCalls, mock.listBalTxCalls)
	}
}

// TestMollieBalanceSyncNonAccessTokenDisabled: a token set but NOT prefixed
// "access_" (e.g. a payment API key pasted by mistake) is treated as unconfigured —
// the worker no-ops rather than 401ing every pass.
func TestMollieBalanceSyncNonAccessTokenDisabled(t *testing.T) {
	db := balanceSyncTestDB(t)
	cfg := &config.Config{MollieOrgToken: "live_not_an_org_token", OdooMollieJournalCode: "MOL1"}
	od := newOdooDouble(t)
	od.install()
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })
	mock := &mockMollieOrg{pages: map[string][][]billing.MollieBalanceTransaction{}, pageIdx: map[string]int{}}
	billing.SetMollieOrgClientForTest(mock)

	newTestWorker(db, cfg).run(context.Background())

	if mock.listInvCalls != 0 || mock.listBalTxCalls != 0 {
		t.Fatalf("non-access token must disable the worker (inv=%d baltx=%d)", mock.listInvCalls, mock.listBalTxCalls)
	}
}

// TestMollieBalanceSyncPaymentZeroInitialSingleLine: a payment with initial_cents==0
// (Mollie omitted initialAmount) books a SINGLE line of amount_cents — it must not
// split into a gross+fee pair inventing a fee equal to the whole amount.
func TestMollieBalanceSyncPaymentZeroInitialSingleLine(t *testing.T) {
	db := balanceSyncTestDB(t)
	cfg := testCfg()
	od := newOdooDouble(t)
	od.install()
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })

	now := time.Now().UTC()
	mock := &mockMollieOrg{
		balances: []billing.MollieBalance{{ID: "bal_test", Currency: "EUR"}},
		pages: map[string][][]billing.MollieBalanceTransaction{
			"bal_test": {{
				{ID: "baltr_test_zero", BalanceID: "bal_test", Type: "payment",
					ResultCents: 1000, InitialCents: 0, CreatedAt: now},
			}},
		},
		pageIdx: map[string]int{},
	}
	billing.SetMollieOrgClientForTest(mock)

	newTestWorker(db, cfg).run(context.Background())

	if got := od.creates("account.bank.statement.line"); got != 1 {
		t.Fatalf("payment with initial_cents==0 should book 1 line, got %d", got)
	}
	amounts := od.stmtLineAmounts()
	if len(amounts) != 1 || amounts[0] != 10.00 {
		t.Fatalf("single-line amount wrong: got %v, want [10.00]", amounts)
	}
	row := mustGetRow(t, db, "baltr_test_zero")
	if row.OdooSyncStatus != "synced" {
		t.Fatalf("expected synced, got %q", row.OdooSyncStatus)
	}
}

// TestMollieBalanceSyncFullWalkMultiPage: the worker paginates every balance to
// exhaustion (empty next cursor), mirroring rows from all pages — no early stop.
func TestMollieBalanceSyncFullWalkMultiPage(t *testing.T) {
	db := balanceSyncTestDB(t)
	cfg := testCfg()
	od := newOdooDouble(t)
	od.install()
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })

	now := time.Now().UTC()
	mock := &mockMollieOrg{
		balances: []billing.MollieBalance{{ID: "bal_test", Currency: "EUR"}},
		pages: map[string][][]billing.MollieBalanceTransaction{
			"bal_test": {
				{{ID: "baltr_test_p1a", BalanceID: "bal_test", Type: "movement", ResultCents: 100, CreatedAt: now}},
				{{ID: "baltr_test_p2a", BalanceID: "bal_test", Type: "movement", ResultCents: 200, CreatedAt: now.Add(-time.Hour)}},
				{{ID: "baltr_test_p3a", BalanceID: "bal_test", Type: "movement", ResultCents: 300, CreatedAt: now.Add(-2 * time.Hour)}},
			},
		},
		pageIdx: map[string]int{},
	}
	billing.SetMollieOrgClientForTest(mock)

	newTestWorker(db, cfg).run(context.Background())

	var count int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM mollie_balance_transactions WHERE id LIKE 'baltr_test_p%'`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 3 {
		t.Fatalf("full walk should mirror all 3 pages' rows, got %d", count)
	}
}

// TestMollieBalanceSyncGenericNotFoundIsFailed: an Odoo error that merely contains
// "not found" (e.g. an account lookup miss) is a DATA failure — it must take the
// MarkBalanceTxFailed path (attempts++), NOT be mistaken for the journal-missing
// config fault and park the whole batch pending.
func TestMollieBalanceSyncGenericNotFoundIsFailed(t *testing.T) {
	db := balanceSyncTestDB(t)
	cfg := testCfg()
	// Odoo double: journal resolves fine, but statement-line create fails with an
	// error whose text contains "not found" — a generic data error, not the typed
	// ErrJournalNotFound sentinel.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Params struct {
				Method string        `json:"method"`
				Args   []interface{} `json:"args"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		var model, op string
		if len(req.Params.Args) >= 6 {
			model, _ = req.Params.Args[3].(string)
			op, _ = req.Params.Args[4].(string)
		}
		resp := map[string]interface{}{"jsonrpc": "2.0", "id": 1}
		switch {
		case op == "search" && model == "account.journal":
			resp["result"] = []int{21}
		case op == "search":
			resp["result"] = []int{}
		case op == "create" && model == "account.bank.statement.line":
			resp["error"] = map[string]interface{}{"code": 200, "message": "MissingError", "data": map[string]interface{}{"message": "record not found"}}
		default:
			resp["result"] = []int{}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	billing.InitOdoo(srv.URL, "pulse_test", "test-key", 2)
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })

	now := time.Now().UTC()
	if _, err := db.UpsertMollieBalanceTransactions(context.Background(), []database.MollieBalanceTransaction{
		{ID: "baltr_test_nf", BalanceID: "bal_test", Type: "movement", AmountCents: 700, Currency: "EUR", TransactionAt: now},
	}); err != nil {
		t.Fatalf("seed row: %v", err)
	}
	billing.SetMollieOrgClientForTest(&mockMollieOrg{pages: map[string][][]billing.MollieBalanceTransaction{}, pageIdx: map[string]int{}})

	newTestWorker(db, cfg).pushDueTransactions(context.Background(), billing.GlobalOdooClient())

	row := mustGetRow(t, db, "baltr_test_nf")
	if row.OdooSyncStatus != "failed" {
		t.Fatalf("generic 'not found' must mark the row failed (data error), got %q", row.OdooSyncStatus)
	}
	if row.OdooSyncAttempts != 1 {
		t.Fatalf("generic 'not found' must bump attempts, got %d", row.OdooSyncAttempts)
	}
}

// TestMollieBalanceSyncFeeInvoiceFailureCounter: a fee-invoice create that fails
// bumps the in-memory consecutive-failure counter; a subsequent success clears it.
func TestMollieBalanceSyncFeeInvoiceFailureCounter(t *testing.T) {
	db := balanceSyncTestDB(t)
	cfg := testCfg()

	// Toggle: when failCreate is set, account.move create errors.
	var failCreate bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Params struct {
				Args []interface{} `json:"args"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		var model, op string
		if len(req.Params.Args) >= 6 {
			model, _ = req.Params.Args[3].(string)
			op, _ = req.Params.Args[4].(string)
		}
		resp := map[string]interface{}{"jsonrpc": "2.0", "id": 1}
		switch {
		case op == "search" && model == "account.journal":
			resp["result"] = []int{31} // purchase journal
		case op == "search":
			resp["result"] = []int{} // no dedup hit, no existing partner
		case op == "create" && model == "account.move" && failCreate:
			resp["error"] = map[string]interface{}{"code": 200, "message": "boom", "data": map[string]interface{}{"message": "odoo down"}}
		case op == "create":
			resp["result"] = 900
		default:
			resp["result"] = []int{}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	billing.InitOdoo(srv.URL, "pulse_test", "test-key", 2)
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })

	mock := &mockMollieOrg{
		balances: []billing.MollieBalance{},
		pages:    map[string][][]billing.MollieBalanceTransaction{},
		pageIdx:  map[string]int{},
		invoices: []billing.MollieOrgInvoice{
			{ID: "inv_ctr", Reference: "2026.09.0001", Status: "paid", NetCents: 1500, IssuedAt: time.Now().UTC()},
		},
	}
	billing.SetMollieOrgClientForTest(mock)

	w := newTestWorker(db, cfg)

	// Two failing passes: the counter climbs to 2 (below the 3-pass alert boundary).
	failCreate = true
	w.run(context.Background())
	w.run(context.Background())
	if got := w.feeInvoiceFailures["2026.09.0001"]; got != 2 {
		t.Fatalf("consecutive-failure counter = %d, want 2 after two failed passes", got)
	}

	// A successful pass clears the counter.
	failCreate = false
	w.run(context.Background())
	if _, ok := w.feeInvoiceFailures["2026.09.0001"]; ok {
		t.Fatalf("counter must clear on success, still present: %d", w.feeInvoiceFailures["2026.09.0001"])
	}
}

// TestMollieBalanceSyncFeeInvoiceAttachFailedClearsCounter: when the draft is
// created but the PDF attach fails (EnsureDraftVendorBill returns created=true with
// an error), the worker treats it as a success for counting purposes — the bill
// exists and the alert fires — so the failure counter is NOT bumped.
func TestMollieBalanceSyncFeeInvoiceAttachFailedClearsCounter(t *testing.T) {
	db := balanceSyncTestDB(t)
	cfg := testCfg()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Params struct {
				Args []interface{} `json:"args"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		var model, op string
		if len(req.Params.Args) >= 6 {
			model, _ = req.Params.Args[3].(string)
			op, _ = req.Params.Args[4].(string)
		}
		resp := map[string]interface{}{"jsonrpc": "2.0", "id": 1}
		switch {
		case op == "search" && model == "account.journal":
			resp["result"] = []int{31}
		case op == "search" && model == "res.partner":
			resp["result"] = []int{55} // existing vendor partner (no create)
		case op == "search":
			resp["result"] = []int{} // no dedup hit, no move attachment
		case op == "create" && model == "account.move":
			resp["result"] = 903 // draft created
		case op == "create" && model == "ir.attachment":
			resp["error"] = map[string]interface{}{"code": 200, "message": "AccessError", "data": map[string]interface{}{"message": "attach failed"}}
		default:
			resp["result"] = []int{}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	billing.InitOdoo(srv.URL, "pulse_test", "test-key", 2)
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })

	mock := &mockMollieOrg{
		balances: []billing.MollieBalance{},
		pages:    map[string][][]billing.MollieBalanceTransaction{},
		pageIdx:  map[string]int{},
		invoices: []billing.MollieOrgInvoice{
			{ID: "inv_att", Reference: "2026.10.0001", Status: "paid", NetCents: 1500, IssuedAt: time.Now().UTC(), PDFURL: "https://mollie.test/inv.pdf"},
		},
	}
	billing.SetMollieOrgClientForTest(mock)

	w := newTestWorker(db, cfg)
	w.run(context.Background())

	// created=true (attach failed) is a success for counting: no failure recorded.
	if _, ok := w.feeInvoiceFailures["2026.10.0001"]; ok {
		t.Fatalf("attach-failed-but-created must NOT record a failure, got %d", w.feeInvoiceFailures["2026.10.0001"])
	}
}

// TestMollieBalanceSyncRunOutcome checks the run-status mapping the observability
// accounting depends on: an unconfigured worker reports disabled, and a configured
// pass reports success. (RunSafely turns these into runs_total{status} + the
// heartbeat; that wiring is unit-tested in worker_metrics_test.go.)
func TestMollieBalanceSyncRunOutcome(t *testing.T) {
	db := balanceSyncTestDB(t)
	od := newOdooDouble(t)
	od.install()
	t.Cleanup(func() { billing.SetMollieOrgClientForTest(nil) })
	billing.SetMollieOrgClientForTest(&mockMollieOrg{pages: map[string][][]billing.MollieBalanceTransaction{}, pageIdx: map[string]int{}})

	// No org token → disabled.
	if got := newTestWorker(db, &config.Config{MollieOrgToken: "", OdooMollieJournalCode: "MOL1"}).run(context.Background()); got != RunDisabled {
		t.Errorf("empty token run outcome = %q, want disabled", got)
	}
	// Non-access token → disabled.
	if got := newTestWorker(db, &config.Config{MollieOrgToken: "live_key", OdooMollieJournalCode: "MOL1"}).run(context.Background()); got != RunDisabled {
		t.Errorf("non-access token run outcome = %q, want disabled", got)
	}
	// Configured (Odoo installed, access token) → success.
	if got := newTestWorker(db, testCfg()).run(context.Background()); got != RunSuccess {
		t.Errorf("configured run outcome = %q, want success", got)
	}
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	cur := ""
	for _, r := range s {
		if r == ',' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(r)
	}
	out = append(out, cur)
	return out
}
