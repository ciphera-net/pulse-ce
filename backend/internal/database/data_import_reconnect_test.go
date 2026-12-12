package database_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// A connect stores the source's non-secret options with the row (PULSE-117: a Matomo import's base
// URL), and one that names none stores the column's default.
func TestDataImportConnectKeepsSourceOptions(t *testing.T) {
	f := newImportFixture(t, 2)
	ctx := context.Background()
	imp, err := f.db.CreateDataImport(ctx, database.NewDataImport{SiteID: f.sites[0].ID, Source: "matomo",
		EncryptedCredential: []byte("sealed"), SourceOptions: json.RawMessage(`{"base_url":"https://m.example.test","matomo_version":"5.14.0"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if imp.Kind != "api_key" || string(imp.SourceOptions) != `{"base_url": "https://m.example.test", "matomo_version": "5.14.0"}` {
		t.Fatalf("kind %s, options %s", imp.Kind, imp.SourceOptions)
	}
	bare := f.connect(t, f.sites[1].ID, nil)
	if string(bare.SourceOptions) != `{}` {
		t.Fatalf("no options stored %s", bare.SourceOptions)
	}
	_, _ = f.db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id IN ($1, $2)`, imp.ID, bare.ID)
}

// ReconnectDataImport, state by state: the new credential in place, a failed import back where it
// stopped, and nothing queued for revocation (a replaced credential is not a forgotten one).
func TestDataImportReconnect(t *testing.T) {
	ctx := context.Background()
	opts := json.RawMessage(`{"base_url":"https://new.example.test"}`)
	reload := func(t *testing.T, f *importFixture, id string) *database.DataImport {
		t.Helper()
		got, err := f.db.GetDataImport(ctx, id)
		if err != nil || got == nil {
			t.Fatal(err)
		}
		return got
	}

	t.Run("awaiting_property takes the credential, the options and a fresh window", func(t *testing.T) {
		f := newImportFixture(t, 1)
		imp := f.connect(t, f.sites[0].ID, nil)
		_, _ = f.db.DB().Exec(`UPDATE data_imports SET expires_at = now() + interval '1 minute' WHERE id = $1`, imp.ID)
		user := "11111111-1111-1111-1111-111111111111"
		got, err := f.db.ReconnectDataImport(ctx, imp.ID, f.sites[0].ID, []byte("sealed-new"), opts, &user)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != database.DataImportAwaitingProperty || string(got.EncryptedCredential) != "sealed-new" ||
			string(got.SourceOptions) != `{"base_url": "https://new.example.test"}` || got.ExpiresAt == nil ||
			time.Until(*got.ExpiresAt) < 50*time.Minute || got.ConnectedByUserID == nil || *got.ConnectedByUserID != user {
			t.Fatalf("%+v", got)
		}
		if q := queued(t, f.db, imp.ID); len(q) != 0 {
			t.Fatalf("a replaced credential was queued: %v", q)
		}
	})

	t.Run("a running import takes the credential and is due now; its options stay", func(t *testing.T) {
		f := newImportFixture(t, 1)
		imp := f.pending(t, f.sites[0].ID, nil, "bulk")
		_, _ = f.db.DB().Exec(`UPDATE data_imports SET status = 'running', started_at = now(), attempts = 4,
			next_attempt_at = now() + interval '9 minutes', source_options = '{"base_url":"https://old.example.test"}' WHERE id = $1`, imp.ID)
		got, err := f.db.ReconnectDataImport(ctx, imp.ID, f.sites[0].ID, []byte("sealed-new"), opts, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != database.DataImportRunning || string(got.EncryptedCredential) != "sealed-new" || got.Attempts != 0 ||
			got.NextAttemptAt == nil || time.Until(*got.NextAttemptAt) > time.Minute || string(got.SourceOptions) != `{"base_url": "https://old.example.test"}` {
			t.Fatalf("%+v", got)
		}
	})

	// * GA4 (PULSE-140, M5-b): the connected ACCOUNT is part of a reconnect whatever the state — a planned
	// * import keeps its options (its streams and hostnames) but takes the new account's, merged in, and
	// * the label the customer sees.
	t.Run("an account patch merges into a planned import's options and relabels it", func(t *testing.T) {
		f := newImportFixture(t, 1)
		imp := f.pending(t, f.sites[0].ID, nil, "bulk")
		_, _ = f.db.DB().Exec(`UPDATE data_imports SET source_options = '{"google_sub":"1","stream_ids":["9"]}', source_account_label = 'old@example.test' WHERE id = $1`, imp.ID)
		label := "new@example.test"
		got, err := f.db.ReconnectDataImportAccount(ctx, imp.ID, f.sites[0].ID, []byte("sealed-new"), json.RawMessage(`{"google_sub":"x"}`),
			json.RawMessage(`{"google_sub":"2","google_email":"new@example.test"}`), &label, nil)
		if err != nil {
			t.Fatal(err)
		}
		var opts map[string]any
		_ = json.Unmarshal(got.SourceOptions, &opts)
		if opts["google_sub"] != "2" || opts["google_email"] != "new@example.test" || opts["stream_ids"] == nil ||
			got.SourceAccountLabel == nil || *got.SourceAccountLabel != label || string(got.EncryptedCredential) != "sealed-new" {
			t.Fatalf("%s %v", got.SourceOptions, got.SourceAccountLabel)
		}
	})

	t.Run("a quota wait is not cut short", func(t *testing.T) {
		f := newImportFixture(t, 1)
		imp := f.pending(t, f.sites[0].ID, nil, "bulk")
		until := time.Now().Add(3 * time.Hour)
		if err := f.db.MarkDataImportWaiting(ctx, imp.ID, until, "quota_waiting"); err != nil {
			t.Fatal(err)
		}
		got, err := f.db.ReconnectDataImport(ctx, imp.ID, f.sites[0].ID, []byte("sealed-new"), nil, nil)
		if err != nil || got.Status != database.DataImportWaiting || got.NextAttemptAt == nil || time.Until(*got.NextAttemptAt) < 2*time.Hour {
			t.Fatalf("%+v %v", got, err)
		}
	})

	t.Run("a failed import resumes where it stopped", func(t *testing.T) {
		f := newImportFixture(t, 3)
		started := f.pending(t, f.sites[0].ID, nil, "bulk", "bulk")
		_, _ = f.db.DB().Exec(`UPDATE data_imports SET status = 'running', started_at = now(), cursor_step = 1 WHERE id = $1`, started.ID)
		never := f.pending(t, f.sites[1].ID, nil, "bulk")
		unplanned := f.connect(t, f.sites[2].ID, nil)
		for _, id := range []string{started.ID, never.ID, unplanned.ID} {
			if err := f.db.FailDataImport(ctx, id, "reconnect_required"); err != nil {
				t.Fatal(err)
			}
		}
		for id, want := range map[string]string{started.ID: database.DataImportRunning, never.ID: database.DataImportPending,
			unplanned.ID: database.DataImportAwaitingProperty} {
			site := reload(t, f, id).SiteID
			got, err := f.db.ReconnectDataImport(ctx, id, site, []byte("sealed-new"), opts, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != want || got.ErrorCode != nil || got.FinishedAt != nil || string(got.EncryptedCredential) != "sealed-new" {
				t.Errorf("%s: %s %v %v", want, got.Status, got.ErrorCode, got.FinishedAt)
			}
			if want == database.DataImportRunning && got.CursorStep != 1 {
				t.Errorf("the cursor moved to %d", got.CursorStep)
			}
			if want == database.DataImportAwaitingProperty && (got.ExpiresAt == nil || got.NextAttemptAt != nil) {
				t.Errorf("an unplanned import revived without a connect window: %+v", got)
			}
			if want != database.DataImportAwaitingProperty && (got.NextAttemptAt == nil || got.ExpiresAt != nil) {
				t.Errorf("a planned import revived not due: %+v", got)
			}
			// * The failure queued the old credential when it forgot it; the reconnect queues nothing more.
			if q := queued(t, f.db, id); len(q) != 1 {
				t.Errorf("%s: %d queued", want, len(q))
			}
			_, _ = f.db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id = $1`, id)
		}
	})

	t.Run("a finished, cancelled or foreign import is not reconnected", func(t *testing.T) {
		f := newImportFixture(t, 3)
		done := f.pending(t, f.sites[0].ID, nil, "bulk")
		_, _ = f.db.DB().Exec(`UPDATE data_imports SET cursor_step = 1 WHERE id = $1`, done.ID)
		if err := f.db.CompleteDataImport(ctx, done.ID); err != nil {
			t.Fatal(err)
		}
		cancelled := f.connect(t, f.sites[1].ID, nil)
		if _, err := f.db.CancelDataImport(ctx, cancelled.ID, ""); err != nil {
			t.Fatal(err)
		}
		live := f.connect(t, f.sites[2].ID, nil)
		for name, c := range map[string][2]string{
			"completed": {done.ID, f.sites[0].ID}, "cancelled": {cancelled.ID, f.sites[1].ID}, "another site's": {live.ID, f.sites[0].ID},
		} {
			if _, err := f.db.ReconnectDataImport(ctx, c[0], c[1], []byte("sealed-new"), nil, nil); !errors.Is(err, database.ErrDataImportStale) {
				t.Errorf("%s: %v, want ErrDataImportStale", name, err)
			}
		}
		if got := reload(t, f, live.ID); string(got.EncryptedCredential) == "sealed-new" {
			t.Fatal("another site's import took the credential")
		}
		for _, id := range []string{done.ID, cancelled.ID, live.ID} {
			_, _ = f.db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id = $1`, id)
		}
	})
}

// CountDataImportCredentialHolders (PULSE-140, ruling 29-09-2026): how many imports of a source,
// on ANY site of ANY organization, still HOLD a credential whose account is the given one — the
// reference count the revocation queue and the GA4 callback read before revoking a grant Google shares
// across every token of one (account, client) pair. A forgotten credential (NULL) holds nothing.
func TestDataImportCredentialHolders(t *testing.T) {
	ctx := context.Background()
	a := newImportFixture(t, 2)
	b := newImportFixture(t, 1) // another organization
	holding := []*database.DataImport{a.connect(t, a.sites[0].ID, nil), b.connect(t, b.sites[0].ID, nil)}
	forgotten := a.connect(t, a.sites[1].ID, nil)
	for _, imp := range append(holding, forgotten) {
		if _, err := a.db.DB().Exec(`UPDATE data_imports SET source_options = '{"google_sub":"S1"}' WHERE id = $1`, imp.ID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = a.db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id = $1`, imp.ID) })
	}
	if err := a.db.FailDataImport(ctx, forgotten.ID, "reconnect_required"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		source, value string
		want          int
	}{{"fake", "S1", 2}, {"fake", "S2", 0}, {"ga4", "S1", 0}} {
		n, err := a.db.CountDataImportCredentialHolders(ctx, c.source, "google_sub", c.value)
		if err != nil || n != c.want {
			t.Errorf("%s/%s: %d (%v), want %d", c.source, c.value, n, err, c.want)
		}
	}
	if _, err := a.db.CountDataImportCredentialHolders(ctx, "fake", "google_sub", ""); err == nil {
		t.Error("an empty account counted")
	}
}
