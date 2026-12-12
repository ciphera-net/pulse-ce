// Package dataimporttest provides a recording fake adapter and seeding helpers for tests that
// exercise the analytics-import core from other packages (the delete and erasure hooks). Like
// database/dbtesting, it is imported only from *_test.go files.
package dataimporttest

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/encryption"
)

// Key is a 32-byte ENCRYPTION_KEY for tests.
const Key = "0123456789abcdef0123456789abcdef"

// Call is one FetchStep the fake served.
type Call struct {
	Report string
	Offset int64
}

// Fake is an adapter that records every fetch and revoke. Fetch decides what a step returns;
// nil means every step is empty and exhausted. RevokeErr, when set, answers each revoke; the
// revoke is recorded only when it returns nil.
type Fake struct {
	Name      string          // default "fake"
	K         dataimport.Kind // default KindOAuth
	Fetch     func(ctx context.Context, job dataimport.Job, step dataimport.Step, offset int64) (*dataimport.StepResult, error)
	RevokeErr func(ctx context.Context, credential []byte) error

	mu      sync.Mutex
	revoked [][]byte
	fetches []Call
}

// Source implements dataimport.Adapter.
func (f *Fake) Source() string {
	if f.Name == "" {
		return "fake"
	}
	return f.Name
}

// Kind implements dataimport.Adapter.
func (f *Fake) Kind() dataimport.Kind {
	if f.K == "" {
		return dataimport.KindOAuth
	}
	return f.K
}

// Plan implements dataimport.Adapter; the core's tests store plans directly.
func (f *Fake) Plan(context.Context, dataimport.PlanRequest) (*dataimport.Plan, error) {
	return nil, errors.New("dataimporttest: Plan is not implemented")
}

// FetchStep implements dataimport.Adapter.
func (f *Fake) FetchStep(ctx context.Context, job dataimport.Job, step dataimport.Step, offset int64) (*dataimport.StepResult, error) {
	f.mu.Lock()
	f.fetches = append(f.fetches, Call{Report: step.Report, Offset: offset})
	f.mu.Unlock()
	if f.Fetch == nil {
		return &dataimport.StepResult{Exhausted: true}, nil
	}
	return f.Fetch(ctx, job, step, offset)
}

// Revoke implements dataimport.Adapter.
func (f *Fake) Revoke(ctx context.Context, credential []byte) error {
	if f.RevokeErr != nil {
		if err := f.RevokeErr(ctx, credential); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, append([]byte(nil), credential...))
	return nil
}

// Revoked returns every credential revoked so far, in order.
func (f *Fake) Revoked() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.revoked...)
}

// Fetches returns every fetch served so far, in order.
func (f *Fake) Fetches() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.fetches...)
}

// Revoker returns a Revoker whose registry holds only this fake, so it claims only this fake's
// revocations and never another test's in a shared database.
func (f *Fake) Revoker(db *database.Client) *dataimport.Revoker {
	return dataimport.NewRevoker(db, Key, dataimport.NewRegistry(f))
}

// Drain runs this fake's revoker over the queue once, as the worker's tick would.
func (f *Fake) Drain(db *database.Client) int {
	return f.Revoker(db).Drain(context.Background(), time.Now().Add(time.Minute))
}

// Queued returns the decrypted credentials queued for revocation for one import, oldest first.
func Queued(t *testing.T, db *database.Client, importID string) []string {
	t.Helper()
	rows, err := db.DB().Query(`SELECT encrypted_credential FROM data_import_revocations
		WHERE import_id = $1 ORDER BY created_at, id`, importID)
	if err != nil {
		t.Fatalf("dataimporttest: read the revocation queue: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var sealed []byte
		if err := rows.Scan(&sealed); err != nil {
			t.Fatalf("dataimporttest: scan the revocation queue: %v", err)
		}
		plain, err := encryption.Decrypt(sealed, []byte(Key))
		if err != nil {
			// * Tests that queue bytes sealed under another key (or not sealed at all) see them as-is.
			plain = sealed
		}
		out = append(out, string(plain))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("dataimporttest: iterate the revocation queue: %v", err)
	}
	return out
}

// SeedLiveImport creates an import for siteID connected by user (may be nil) whose credential
// is `credential` sealed under Key, and confirms a plan of the named reports, so it is pending.
func SeedLiveImport(t *testing.T, db *database.Client, source, siteID string, user *string, credential string, reports ...string) *database.DataImport {
	t.Helper()
	ctx := context.Background()
	sealed, err := dataimport.SealCredential(Key, []byte(credential))
	if err != nil {
		t.Fatalf("dataimporttest: seal: %v", err)
	}
	label := "connector@example.com"
	imp, err := db.CreateDataImport(ctx, database.NewDataImport{
		SiteID: siteID, Source: source, Kind: sourceid.KindOAuth, ConnectedByUserID: user, SourceAccountLabel: &label,
		EncryptedCredential: sealed,
	})
	if err != nil {
		t.Fatalf("dataimporttest: create import: %v", err)
	}
	if len(reports) == 0 {
		reports = []string{"daily"}
	}
	steps := make([]dataimport.Step, len(reports))
	for i, r := range reports {
		steps[i] = dataimport.Step{Report: r, Start: "2025-01-01", End: "2025-01-31"}
	}
	encoded, err := dataimport.EncodeSteps(steps)
	if err != nil {
		t.Fatalf("dataimporttest: encode steps: %v", err)
	}
	if err := db.StoreDataImportPlan(ctx, imp.ID, database.DataImportPlan{
		PropertyID: "properties/1", PropertyName: "Example", SourceTimezone: "Europe/Brussels",
		SourceOptions: json.RawMessage(`{}`), RangeStart: "2025-01-01", RangeEnd: "2025-01-31", Steps: encoded,
	}); err != nil {
		t.Fatalf("dataimporttest: store plan: %v", err)
	}
	got, err := db.GetDataImport(ctx, imp.ID)
	if err != nil || got == nil {
		t.Fatalf("dataimporttest: reload import: %v", err)
	}
	return got
}
