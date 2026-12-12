//go:build community && !paid

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The free Community Edition has no email (rulings of 10-12-2026, the pre-launch batch), and no Search Console
// or Bing. Its boot test proves it on the running install, once every other step of TestCommunityBoot is done:
//
//   - every email setting, and Search Console's Google client, stops the server at boot and is named;
//   - no route of email (the reset by email, the change's link, the notification settings, the setup link by email) or
//     of Search Console and Bing answers: each is the router's own 404, asked with a session that a mounted route of
//     the same team answers;
//   - a person changes their own address at once, after their password: no link; the session that asked stays
//     signed in, and every other session of the person ends;
//   - the server's admin sets a new password for another account after giving their own password again, shown once;
//     the person's sessions end;
//   - nothing was sent or kept for a sender: the outbox and every email table are empty after every step above.

// ceBootTags are the free edition's build tags (CI's .woodpecker/ce-boot.yml runs this edition).
const ceBootTags = "community"

// ceBootAuditStatus is what GET /api/audit answers the team's owner: the free edition has no audit log (plan D12).
const ceBootAuditStatus = http.StatusNotFound

// ceBootMailStart: nothing to connect, and ceBootNoEmail to check once the other steps are done.
func ceBootMailStart(*testing.T) ceBootEdition { return ceBootEdition{check: ceBootNoEmail} }

func ceBootNoEmail(t *testing.T, s ceBootState) {
	t.Helper()
	tool := filepath.Join(s.bin, "pulse-admin")
	auth := s.base + "/api/v1/auth"

	// * The boot said so, and connected nothing.
	if !strings.Contains(s.out.String(), "email: none in the free Community Edition") ||
		strings.Contains(s.out.String(), "email connected") {
		t.Errorf("the boot log does not say the free edition has no email:\n%s", s.out.String())
	}

	// * Every email setting, and Search Console's Google client, stops the boot and is named. The refusal comes from the
	// * configuration, before the server opens a store or a port.
	for _, kv := range []string{"EMAIL_PROVIDER=smtp", "EMAIL_FROM=pulse@ce-boot.example", "SMTP_HOST=smtp.ce-boot.example",
		"LETTERMINT_API_TOKEN=lm", "RESEND_API_KEY=re_key", "WEEKLY_SUMMARY_NOT_BEFORE=2026-12-01T00:00:00Z",
		"GOOGLE_CLIENT_ID=id.apps.googleusercontent.com"} {
		name, _, _ := strings.Cut(kv, "=")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, filepath.Join(s.bin, "server"))
		cmd.Dir = t.TempDir()
		cmd.Env = append(append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}, s.env...), kv)
		b, err := cmd.CombinedOutput()
		cancel()
		if err == nil || !strings.Contains(string(b), name) || !strings.Contains(string(b), "paid self-hosted edition") {
			t.Errorf("the server with %s: %v\n%s\nwant it to stop at boot, naming %s and the paid self-hosted edition",
				kv, err, b, name)
		}
	}

	// nextSecond waits for the clock's next whole second (see the change of address below).
	nextSecond := func() { time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1100 * time.Millisecond))) }
	pulseAdmin := func(stdin string, args ...string) {
		t.Helper()
		cmd := exec.Command(tool, args...)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}, s.env...)
		cmd.Stdin = strings.NewReader(stdin)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("pulse-admin %s: %v\n%s", strings.Join(args, " "), err, b)
		}
	}
	signIn := func(email, password string, want int) ceBootTokens {
		t.Helper()
		var tok ceBootTokens
		var into any
		if want == http.StatusOK {
			into = &tok
		}
		ceBootCall(t, s.out, http.MethodPost, auth+"/login", "", map[string]string{"email": email, "password": password},
			want, into)
		return tok
	}
	member := func(userID string) {
		t.Helper()
		if _, err := s.pg.Exec(`INSERT INTO organization_members (user_id, organization_id, role_id, joined_at)
			VALUES ($1, $2, $3, NOW())`, userID, s.org, s.ownerRole); err != nil {
			t.Fatalf("membership: %v", err)
		}
	}
	// * Two accounts of this check's own: the server's admin (pulse-admin --admin) and a team owner who is not.
	pulseAdmin("the reset admin's password\n", "create-user", "--email", "reset-admin@ce-boot.example", "--name",
		"Reset admin", "--admin", "--password-stdin")
	pulseAdmin("the mover's first password\n", "create-user", "--email", "mover@ce-boot.example", "--name", "Mover",
		"--password-stdin")
	admin := signIn("reset-admin@ce-boot.example", "the reset admin's password", http.StatusOK)
	mover := signIn("mover@ce-boot.example", "the mover's first password", http.StatusOK)
	member(admin.User.ID)
	member(mover.User.ID)

	// * No route of email or of Search Console and Bing: each answers the router's own 404 to the admin's session,
	// * which a mounted route of the same team and site answers (the control).
	ceBootCallInTeam(t, s.out, http.MethodGet, s.base+"/api/v1/sites/"+s.site+"/goals", admin.AccessToken, s.org, nil,
		http.StatusOK, nil)
	site := "/api/v1/sites/" + s.site
	for _, r := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/auth/password/forgot"},
		{http.MethodPost, "/api/v1/auth/password/reset"},
		{http.MethodPost, "/api/v1/auth/user/email/confirm"},
		{http.MethodGet, "/api/v1/auth/user/email/pending"},
		{http.MethodPost, "/api/v1/auth/user/email/cancel"},
		{http.MethodPost, "/api/v1/auth/user/email/resend"},
		{http.MethodGet, "/api/v1/notifications/preferences"},
		{http.MethodPut, "/api/v1/notifications/preferences"},
		{http.MethodPost, site + "/setup-link"},
		{http.MethodGet, site + "/integrations/gsc/auth-url"},
		{http.MethodGet, site + "/integrations/gsc/status"},
		{http.MethodDelete, site + "/integrations/gsc"},
		{http.MethodGet, site + "/gsc/overview"},
		{http.MethodGet, site + "/gsc/top-queries"},
		{http.MethodGet, site + "/gsc/v2/overview"},
		{http.MethodGet, site + "/gsc/v2/index"},
		{http.MethodPost, site + "/integrations/bing/sites"},
		{http.MethodPost, site + "/integrations/bing"},
		{http.MethodGet, site + "/integrations/bing/status"},
		{http.MethodGet, site + "/bing/overview"},
		{http.MethodGet, site + "/bing/daily-totals"},
		{http.MethodGet, "/api/v1/integrations/gsc/callback?state=x&code=y"},
		{http.MethodGet, "/api/v1/public/sites/" + s.site + "/gsc/overview"},
		{http.MethodGet, "/api/v1/public/sites/" + s.site + "/integrations/bing/status"},
	} {
		req, err := http.NewRequest(r.method, s.base+r.path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+admin.AccessToken)
		req.Header.Set("X-Pulse-Team", s.org)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || string(body) != "404 page not found" {
			t.Errorf("%s %s: %d %.120q; want the router's 404: the free edition has no such route",
				r.method, r.path, resp.StatusCode, body)
		}
	}

	// * A person's own address, at once (ruled 10-12-2026: themselves, with their password).
	reauth := func(tok ceBootTokens, password, purpose string) string {
		t.Helper()
		var r struct {
			Token string `json:"reauth_token"`
		}
		ceBootCall(t, s.out, http.MethodPost, auth+"/reauth", tok.AccessToken,
			map[string]string{"password": password, "purpose": purpose}, http.StatusOK, &r)
		return r.Token
	}
	change := func(tok ceBootTokens, newEmail, reauthToken string, want int, into any) {
		t.Helper()
		ceBootCall(t, s.out, http.MethodPost, auth+"/user/email/request", tok.AccessToken,
			map[string]string{"new_email": newEmail, "reauth_token": reauthToken}, want, into)
	}
	const moverPassword = "the mover's first password"
	change(mover, "moved@ce-boot.example", "", http.StatusUnauthorized, nil)
	change(mover, "reset-admin@ce-boot.example", reauth(mover, moverPassword, "eml"), http.StatusConflict, nil)
	change(mover, "MOVER@ce-boot.example", reauth(mover, moverPassword, "eml"), http.StatusBadRequest, nil)
	change(mover, "not an address", reauth(mover, moverPassword, "eml"), http.StatusBadRequest, nil)
	// * A re-check token made for another change is refused: it changes nothing.
	change(mover, "moved@ce-boot.example", reauth(mover, moverPassword, "apw"), http.StatusUnauthorized, nil)
	// * A second session of the same person, on another browser: the change ends it, and keeps the one that asked.
	elsewhere := signIn("mover@ce-boot.example", moverPassword, http.StatusOK)
	var changed struct {
		Status string `json:"status"`
		Email  string `json:"email"`
	}
	change(mover, "moved@ce-boot.example", reauth(mover, moverPassword, "eml"), http.StatusOK, &changed)
	if changed.Status != "changed" || changed.Email != "moved@ce-boot.example" {
		t.Fatalf("POST /user/email/request: %+v; want status changed and the new address", changed)
	}
	var me struct {
		Email string `json:"email"`
	}
	ceBootCall(t, s.out, http.MethodGet, auth+"/user/me", mover.AccessToken, nil, http.StatusOK, &me)
	if me.Email != "moved@ce-boot.example" {
		t.Fatalf("GET /user/me with the session that made the change: %+v; want it signed in, at the new address", me)
	}
	var kept ceBootTokens
	ceBootCall(t, s.out, http.MethodPost, auth+"/refresh", "", map[string]string{"refresh_token": mover.RefreshToken},
		http.StatusOK, &kept)
	mover.AccessToken, mover.RefreshToken = kept.AccessToken, kept.RefreshToken
	ceBootCall(t, s.out, http.MethodGet, auth+"/user/me", elsewhere.AccessToken, nil, http.StatusUnauthorized, nil)
	ceBootCall(t, s.out, http.MethodPost, auth+"/refresh", "", map[string]string{"refresh_token": elsewhere.RefreshToken},
		http.StatusUnauthorized, nil)
	signIn("mover@ce-boot.example", moverPassword, http.StatusUnauthorized)
	signIn("moved@ce-boot.example", moverPassword, http.StatusOK)
	var verified sql.NullTime
	if err := s.pg.QueryRow(`SELECT email_verified_at FROM users WHERE id = $1`, mover.User.ID).Scan(&verified); err != nil {
		t.Fatal(err)
	}
	if verified.Valid {
		t.Errorf("the new address is marked confirmed (%s): nothing confirmed it", verified.Time)
	}

	// * The server's admin sets a new password for another account, after giving their own password again (a re-check
	// * token for apw, spent once): never their own account, never for anyone who is not the server's admin (a team's
	// * owner included), and the person's sessions end.
	const adminPassword = "the reset admin's password"
	resetURL := func(userID string) string { return auth + "/admin/users/" + userID + "/password" }
	withProof := func(token string) map[string]string { return map[string]string{"reauth_token": token} }
	ceBootCall(t, s.out, http.MethodPost, resetURL(admin.User.ID), mover.AccessToken, withProof(reauth(mover, moverPassword, "apw")),
		http.StatusForbidden, nil)
	ceBootCall(t, s.out, http.MethodPost, resetURL(admin.User.ID), admin.AccessToken, withProof(reauth(admin, adminPassword, "apw")),
		http.StatusBadRequest, nil)
	ceBootCall(t, s.out, http.MethodPost, resetURL(mover.User.ID), admin.AccessToken, nil, http.StatusUnauthorized, nil)
	ceBootCall(t, s.out, http.MethodPost, resetURL(mover.User.ID), admin.AccessToken, withProof(reauth(admin, adminPassword, "eml")),
		http.StatusUnauthorized, nil)
	ceBootCall(t, s.out, http.MethodPost, resetURL(uuid.NewString()), admin.AccessToken, withProof(reauth(admin, adminPassword, "apw")),
		http.StatusNotFound, nil)
	fresh := withProof(reauth(admin, adminPassword, "apw"))
	// * The marks a reset leaves end the person's tokens by whole seconds, and a token from the mark's own second
	// * survives (internal/ceauth, markAllEnded): the reset comes at least a second after the mover's last token.
	nextSecond()
	body, err := json.Marshal(fresh)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, resetURL(mover.User.ID), strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+admin.AccessToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var reset struct {
		Password string `json:"password"`
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &reset) != nil || len(reset.Password) != 20 ||
		resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("the admin's reset of another account: %d %q (Cache-Control %q); want 200, a password of 20 "+
			"characters, no-store", resp.StatusCode, b, resp.Header.Get("Cache-Control"))
	}
	ceBootCall(t, s.out, http.MethodPost, resetURL(mover.User.ID), admin.AccessToken, fresh, http.StatusUnauthorized, nil)
	if strings.Contains(s.out.String(), reset.Password) {
		t.Error("the new password is in the server's log")
	}
	ceBootCall(t, s.out, http.MethodGet, auth+"/user/me", mover.AccessToken, nil, http.StatusUnauthorized, nil)
	ceBootCall(t, s.out, http.MethodPost, auth+"/refresh", "", map[string]string{"refresh_token": mover.RefreshToken},
		http.StatusUnauthorized, nil)
	signIn("moved@ce-boot.example", moverPassword, http.StatusUnauthorized)
	signIn("moved@ce-boot.example", reset.Password, http.StatusOK)

	// * Nothing was sent, and nothing kept for a sender, after every step of the boot test (a member joining by invite,
	// * roles, passkeys, two-step codes, a deletion, this check): the outbox and every email table are empty.
	for _, table := range []string{"iris_outbox", "ce_notification_events", "ce_email_deliveries", "user_devices",
		"password_resets", "email_changes"} {
		var n int
		if err := s.pg.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if n != 0 {
			t.Errorf("%s holds %d row(s): the free edition sends nothing and keeps nothing for a sender", table, n)
		}
	}
}
