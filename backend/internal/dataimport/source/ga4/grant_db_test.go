package ga4

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/dataimporttest"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/googleoauth"
)

// 🔑 Ruling 29-09-2026: REFERENCE COUNTING. Google revokes the whole (account, GA4 client) grant
// by any of its tokens, so the revocation queue asks Google to revoke a GA4 token only when no import —
// any site, any organization — still HOLDS a credential of the same Google account; otherwise it drops
// its own token and skips the call. Self-skips without TEST_DATABASE_URL.
func TestDataImportGA4GrantIsRevokedByItsLastHolderOnly(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	f := newFakeGoogle(t)
	registry := dataimport.NewRegistry(f.adapter(db))
	revoker := dataimport.NewRevoker(db, dataimporttest.Key, registry)

	// hold creates a GA4 import on its own site (a new organization each) holding refresh token rt of
	// the Google account sub.
	hold := func(t *testing.T, rt, sub string) *database.DataImport {
		t.Helper()
		org := dbtesting.SeedOrg(t, db)
		site := dbtesting.SeedSite(t, db, org)
		plain, err := EncodeCredential(&googleoauth.Token{RefreshToken: rt, AccessToken: "ya29.x", Expiry: testNow.Add(time.Hour)}, sub)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := dataimport.SealCredential(dataimporttest.Key, plain)
		if err != nil {
			t.Fatal(err)
		}
		opts, _ := json.Marshal(Options{GoogleSub: sub})
		imp, err := db.CreateDataImport(ctx, database.NewDataImport{SiteID: site.ID, Source: sourceid.GA4, EncryptedCredential: sealed, SourceOptions: opts})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id = $1`, imp.ID)
			_, _ = db.DB().Exec(`UPDATE data_imports SET encrypted_credential = NULL WHERE id = $1`, imp.ID)
			_, _ = db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id = $1`, imp.ID)
		})
		return imp
	}
	forget := func(t *testing.T, imp *database.DataImport) {
		t.Helper()
		if err := db.FailDataImport(ctx, imp.ID, dataimport.CodeReconnectRequired); err != nil {
			t.Fatal(err)
		}
	}
	revokedAtGoogle := func(tokens ...string) map[string]int {
		out := map[string]int{}
		for _, rv := range f.calls("/oauth/revoke") {
			for _, tok := range tokens {
				if rv.Form["token"][0] == tok {
					out[tok]++
				}
			}
		}
		return out
	}
	drain := func() { revoker.Drain(ctx, time.Now().Add(time.Minute)) }

	t.Run("the first to finish keeps the grant, the last revokes it", func(t *testing.T) {
		var buf bytes.Buffer
		prev := log.Writer()
		log.SetOutput(&buf)
		t.Cleanup(func() { log.SetOutput(prev) })
		a, b := hold(t, "1//A1", "sub-shared-1"), hold(t, "1//B1", "sub-shared-1")
		forget(t, a)
		drain()
		if got := revokedAtGoogle("1//A1", "1//B1"); len(got) != 0 {
			t.Fatalf("a grant another import still holds was revoked: %v", got)
		}
		if q := dataimporttest.Queued(t, db, a.ID); len(q) != 0 {
			t.Fatalf("the skipped revocation stayed queued: %d", len(q))
		}
		// * The skip is logged as an outcome with the import id, never the account.
		out := buf.String()
		if !strings.Contains(out, a.ID) || !strings.Contains(out, "kept") || strings.Contains(out, "sub-shared-1") {
			t.Fatalf("the skip was logged as %q", out)
		}
		forget(t, b)
		drain()
		if got := revokedAtGoogle("1//A1", "1//B1"); got["1//B1"] != 1 || got["1//A1"] != 0 {
			t.Fatalf("the last holder's drain revoked %v, want 1//B1 once", got)
		}
	})

	t.Run("another account's import does not keep a grant", func(t *testing.T) {
		a, _ := hold(t, "1//A2", "sub-alone-2"), hold(t, "1//B2", "sub-other-2")
		forget(t, a)
		drain()
		if got := revokedAtGoogle("1//A2", "1//B2"); got["1//A2"] != 1 || got["1//B2"] != 0 {
			t.Fatalf("revoked %v, want 1//A2 once", got)
		}
	})

	t.Run("a row reconnected to the same account keeps the grant its old token shared", func(t *testing.T) {
		a := hold(t, "1//A3", "sub-reconnect-3")
		forget(t, a)
		plain, _ := EncodeCredential(&googleoauth.Token{RefreshToken: "1//A3-new", AccessToken: "ya29.y", Expiry: testNow.Add(time.Hour)}, "sub-reconnect-3")
		sealed, _ := dataimport.SealCredential(dataimporttest.Key, plain)
		if _, err := db.ReconnectDataImport(ctx, a.ID, a.SiteID, sealed, nil, nil); err != nil {
			t.Fatal(err)
		}
		drain()
		if got := revokedAtGoogle("1//A3", "1//A3-new"); len(got) != 0 {
			t.Fatalf("the reconnected row's grant was revoked: %v", got)
		}
	})
}
