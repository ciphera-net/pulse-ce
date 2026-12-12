//go:build !community

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/captcha/pkg/client"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/relay"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Tests for the anonymous Open Source application intake.
//
// 🔴 THEY ASSERT ON THE TABLE, NOT ON THE STATUS CODE, wherever a refusal is
// the thing being tested — the lesson admin_internal_test.go paid for. A
// handler whose captcha gate was deleted would still answer 400 on a malformed
// body and 201 on a good one; only "how many rows exist afterwards" tells the
// two apart.

type ossApplicationEnv struct {
	router     *gin.Engine
	db         *database.Client
	relayCalls *[]map[string]interface{}
}

// newOSSApplicationEnv mounts the route the way main.go does — on a group built
// by NewPublicShareGroup, with the expensive tier on top — so a test cannot
// pass against a route shape production does not have.
func newOSSApplicationEnv(t *testing.T, captchaValid bool, relayStatus int) *ossApplicationEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	db := dbtesting.OpenDB(t)

	relayCalls := &[]map[string]interface{}{}
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		*relayCalls = append(*relayCalls, payload)
		w.WriteHeader(relayStatus)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(relaySrv.Close)

	captchaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !captchaValid {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"valid": true, "risk_score": 90})
	}))
	t.Cleanup(captchaSrv.Close)

	cfg := &config.Config{ContactRecipient: "hello@ciphera.net"}
	r := gin.New()
	public := NewPublicShareGroup(r, (*redis.Client)(nil), cfg, "/api/v1/public")
	public.POST("/opensource-applications",
		TieredRateLimitMiddleware((*redis.Client)(nil), cfg, "expensive"),
		OpenSourceApplicationHandler(db, relay.New(relaySrv.URL, "test-key", nil), cfg, client.New(captchaSrv.URL)))

	return &ossApplicationEnv{router: r, db: db, relayCalls: relayCalls}
}

func (e *ossApplicationEnv) post(t *testing.T, body map[string]interface{}) *httptest.ResponseRecorder {
	t.Helper()
	buf, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/public/opensource-applications", bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

// countApplicationsFor counts rows for one project name, so a test's assertion
// is scoped to its own submission and cannot be satisfied — or broken — by
// another test's rows in a shared CI database.
func (e *ossApplicationEnv) countApplicationsFor(t *testing.T, projectName string) int {
	t.Helper()
	var n int
	if err := e.db.DB().QueryRow(
		`SELECT COUNT(*) FROM opensource_applications WHERE project_name = $1`, projectName).Scan(&n); err != nil {
		t.Fatalf("count applications: %v", err)
	}
	return n
}

const ossTestProject = "Analytical Engine (test fixture)"

func validOSSApplicationBody() map[string]interface{} {
	return map[string]interface{}{
		"project_name":  ossTestProject,
		"project_url":   "https://github.com/example/analytical-engine",
		"contact_email": "ada@example.com",
		"description":   "A difference engine emulator with about 400 monthly users, MIT licensed.",
		"captcha_token": "tok",
	}
}

func (e *ossApplicationEnv) cleanupProject(t *testing.T, projectName string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = e.db.DB().Exec(`DELETE FROM opensource_applications WHERE project_name = $1`, projectName)
	})
}

func TestOpenSourceApplication_StoresAndNotifies(t *testing.T) {
	env := newOSSApplicationEnv(t, true, http.StatusOK)
	env.cleanupProject(t, ossTestProject)

	w := env.post(t, validOSSApplicationBody())
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d — %s", w.Code, w.Body.String())
	}

	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	id := resp["id"]
	if id == "" {
		t.Fatal("201 must carry the new application id")
	}

	app, err := env.db.GetOpenSourceApplication(context.Background(), id)
	if err != nil {
		t.Fatalf("the id in the 201 must name a real row: %v", err)
	}
	if app.Status != "pending" {
		t.Errorf("a new application must be pending, got %q", app.Status)
	}
	if app.ProjectName != ossTestProject || app.ContactEmail != "ada@example.com" {
		t.Errorf("stored fields do not match the submission: %+v", app)
	}
	if app.DecidedBy != nil || app.DecidedAt != nil || app.OrganizationID != nil {
		t.Errorf("a new application must carry no decision and no organisation: %+v", app)
	}

	// The notification goes to the configured inbox, with the applicant as
	// Reply-To so answering it in the inbox reaches them. Asserted by
	// RECIPIENT, not by total send count: the applicant confirmation also
	// fires here, but its dedup counts rows for this shared fixture address
	// across the whole suite's table, so "how many mails ada@ got" is an
	// order-dependent fact — the dedicated confirmation tests pin it with
	// unique addresses instead.
	operatorMails := mailsTo(*env.relayCalls, "hello@ciphera.net")
	if len(operatorMails) != 1 {
		t.Fatalf("expected exactly 1 operator notification, got %d", len(operatorMails))
	}
	call := operatorMails[0]
	if call["email"] != "hello@ciphera.net" {
		t.Errorf("recipient = %v, want hello@ciphera.net", call["email"])
	}
	if call["reply_to"] != "ada@example.com" {
		t.Errorf("reply_to = %v, want the applicant's address", call["reply_to"])
	}
	// Template send since the all-mail change: iris's
	// pulse_opensource_application owns the "OSS application: <project>"
	// subject and the layout; the pin moves to the template name + data.
	if call["template"] != "pulse_opensource_application" {
		t.Errorf("template = %v, want pulse_opensource_application", call["template"])
	}
	data := mailData(t, call)
	for key, want := range map[string]string{
		"project_name":  ossTestProject,
		"project_url":   "https://github.com/example/analytical-engine",
		"contact_email": "ada@example.com",
	} {
		if data[key] != want {
			t.Errorf("data[%q] = %v, want %q", key, data[key], want)
		}
	}
	if desc, _ := data["description"].(string); !strings.Contains(desc, "difference engine emulator") {
		t.Errorf("data[description] missing the applicant's text: %q", desc)
	}
	if id, _ := data["application_id"].(string); id == "" {
		t.Error("data[application_id] missing — the notice must name the row to decide")
	}
}

// 🔴 The application is the record; the email is a nudge. A relay outage must
// not turn an accepted application into a 500 the applicant retries — which
// would write a second row for the same project.
func TestOpenSourceApplication_RelayFailureDoesNotFailTheSubmission(t *testing.T) {
	const project = "Relay Is Down (test fixture)"
	env := newOSSApplicationEnv(t, true, http.StatusInternalServerError)
	env.cleanupProject(t, project)

	body := validOSSApplicationBody()
	body["project_name"] = project
	w := env.post(t, body)

	if w.Code != http.StatusCreated {
		t.Fatalf("a failed notification must not fail the submission: got %d — %s", w.Code, w.Body.String())
	}
	if n := env.countApplicationsFor(t, project); n != 1 {
		t.Fatalf("the application must be stored regardless of the email: %d rows", n)
	}
}

func TestOpenSourceApplication_CaptchaFailureStoresNothing(t *testing.T) {
	const project = "Captcha Refused (test fixture)"
	env := newOSSApplicationEnv(t, false, http.StatusOK)
	env.cleanupProject(t, project)

	body := validOSSApplicationBody()
	body["project_name"] = project
	w := env.post(t, body)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("an unsolved captcha must be 401 like PublicSiteAuthHandler, got %d", w.Code)
	}
	if n := env.countApplicationsFor(t, project); n != 0 {
		t.Fatalf("THE APPLICATION WAS STORED ANYWAY: %d rows exist after a failed captcha", n)
	}
	if len(*env.relayCalls) != 0 {
		t.Fatalf("a failed captcha must not send mail, got %d sends", len(*env.relayCalls))
	}
}

func TestOpenSourceApplication_MissingCaptchaStoresNothing(t *testing.T) {
	const project = "No Captcha At All (test fixture)"
	env := newOSSApplicationEnv(t, true, http.StatusOK)
	env.cleanupProject(t, project)

	body := validOSSApplicationBody()
	body["project_name"] = project
	delete(body, "captcha_token")
	w := env.post(t, body)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("a submission with no captcha at all must be 401, got %d", w.Code)
	}
	if n := env.countApplicationsFor(t, project); n != 0 {
		t.Fatalf("THE APPLICATION WAS STORED ANYWAY: %d rows after a submission with no captcha", n)
	}
}

func TestOpenSourceApplication_Validation(t *testing.T) {
	long := strings.Repeat("x", 5000)
	cases := []struct {
		name   string
		mutate func(map[string]interface{})
	}{
		{"empty project_name", func(m map[string]interface{}) { m["project_name"] = "   " }},
		{"over-long project_name", func(m map[string]interface{}) { m["project_name"] = long[:201] }},
		{"empty project_url", func(m map[string]interface{}) { m["project_url"] = "" }},
		{"over-long project_url", func(m map[string]interface{}) { m["project_url"] = "https://e.com/" + long[:500] }},
		{"project_url is not a link or a path", func(m map[string]interface{}) { m["project_url"] = "my project" }},
		{"project_url is a bare word", func(m map[string]interface{}) { m["project_url"] = "analytical-engine" }},
		{"project_url carries another scheme", func(m map[string]interface{}) { m["project_url"] = "javascript:alert(1)" }},
		{"empty contact_email", func(m map[string]interface{}) { m["contact_email"] = "" }},
		{"contact_email has no @", func(m map[string]interface{}) { m["contact_email"] = "ada.example.com" }},
		{"contact_email has nothing before the @", func(m map[string]interface{}) { m["contact_email"] = "@example.com" }},
		{"contact_email has nothing after the @", func(m map[string]interface{}) { m["contact_email"] = "ada@" }},
		{"contact_email carries a header break", func(m map[string]interface{}) {
			m["contact_email"] = "ada@example.com\r\nBcc: victim@example.net"
		}},
		{"over-long contact_email", func(m map[string]interface{}) { m["contact_email"] = long[:315] + "@e.com" }},
		{"empty description", func(m map[string]interface{}) { m["description"] = "" }},
		{"one-word description", func(m map[string]interface{}) { m["description"] = "hi" }},
		{"over-long description", func(m map[string]interface{}) { m["description"] = long[:4001] }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			project := "Invalid: " + tc.name + " (test fixture)"
			env := newOSSApplicationEnv(t, true, http.StatusOK)
			env.cleanupProject(t, project)

			body := validOSSApplicationBody()
			body["project_name"] = project
			tc.mutate(body)
			w := env.post(t, body)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d — %s", w.Code, w.Body.String())
			}
			// Scoped to whichever name this case ended up with — the
			// project_name cases overwrite it, so count both.
			for _, name := range []string{project, asString(body["project_name"])} {
				if n := env.countApplicationsFor(t, name); n != 0 {
					t.Fatalf("an invalid submission was stored: %d rows for %q", n, name)
				}
			}
			if len(*env.relayCalls) != 0 {
				t.Fatal("an invalid submission must not send mail")
			}
		})
	}
}

// The complement, and the reason the refusals above mean anything: a validator
// that rejected EVERYTHING would satisfy every case in the table. These are the
// shapes a maintainer actually types, and each one has to be accepted.
func TestOpenSourceApplication_AcceptsTheShapesMaintainersType(t *testing.T) {
	cases := []struct{ name, url string }{
		{"https url", "https://forgejo.example.org/ada/engine"},
		{"http url", "http://example.org/engine"},
		{"bare github path", "example/analytical-engine"},
		{"host-qualified repo path", "github.com/example/analytical-engine"},
		{"url with a port", "https://example.org:8443/engine"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			project := "Accepted: " + tc.name + " (test fixture)"
			env := newOSSApplicationEnv(t, true, http.StatusOK)
			env.cleanupProject(t, project)

			body := validOSSApplicationBody()
			body["project_name"] = project
			body["project_url"] = tc.url
			w := env.post(t, body)

			if w.Code != http.StatusCreated {
				t.Fatalf("%q must be accepted, got %d — %s", tc.url, w.Code, w.Body.String())
			}
			if n := env.countApplicationsFor(t, project); n != 1 {
				t.Fatalf("expected exactly 1 stored row, got %d", n)
			}
		})
	}
}

func asString(v interface{}) string {
	s, _ := v.(string)
	return s
}

// mailsTo filters recorded relay sends by recipient.
func mailsTo(calls []map[string]interface{}, to string) []map[string]interface{} {
	var out []map[string]interface{}
	for _, c := range calls {
		if c["email"] == to {
			out = append(out, c)
		}
	}
	return out
}

// The applicant's confirmation must carry NOTHING the form collected. The form
// is anonymous: any user-authored text in this mail would turn the captcha
// into a paid ticket for sending attacker content to a victim's address under
// our domain. Fixed text is worthless to a spammer, which is the point.
func TestOpenSourceApplication_ConfirmationIsSentAndCarriesNoUserText(t *testing.T) {
	env := newOSSApplicationEnv(t, true, http.StatusOK)
	addr := "confirm-" + uuid.NewString() + "@example.com"
	body := validOSSApplicationBody()
	body["project_name"] = "Confirmation Fixture " + uuid.NewString()
	body["contact_email"] = addr
	body["description"] = "UNIQUE-DESCRIPTION-TOKEN this text must never appear in the confirmation"
	t.Cleanup(func() { _, _ = env.db.DB().Exec(`DELETE FROM opensource_applications WHERE contact_email = $1`, addr) })

	if w := env.post(t, body); w.Code != http.StatusCreated {
		t.Fatalf("submit failed: %d — %s", w.Code, w.Body.String())
	}

	mails := mailsTo(*env.relayCalls, addr)
	if len(mails) != 1 {
		t.Fatalf("want exactly 1 confirmation to the applicant, got %d", len(mails))
	}
	raw, _ := json.Marshal(mails[0])
	for _, forbidden := range []string{
		body["project_name"].(string),
		"UNIQUE-DESCRIPTION-TOKEN",
		body["project_url"].(string),
	} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("USER-SUPPLIED TEXT LEAKED INTO THE CONFIRMATION: %q", forbidden)
		}
	}
	if mails[0]["reply_to"] != "hello@ciphera.net" {
		t.Errorf("reply_to = %v, want the operator inbox", mails[0]["reply_to"])
	}
}

// One confirmation per address per day, enforced by the table itself — repeat
// submissions must not become a mail stream at whoever's address was typed in.
func TestOpenSourceApplication_SecondSubmissionSameDayGetsNoSecondConfirmation(t *testing.T) {
	env := newOSSApplicationEnv(t, true, http.StatusOK)
	addr := "dedup-" + uuid.NewString() + "@example.com"
	t.Cleanup(func() { _, _ = env.db.DB().Exec(`DELETE FROM opensource_applications WHERE contact_email = $1`, addr) })

	for i, name := range []string{"Dedup One ", "Dedup Two "} {
		body := validOSSApplicationBody()
		body["project_name"] = name + uuid.NewString()
		body["contact_email"] = addr
		if w := env.post(t, body); w.Code != http.StatusCreated {
			t.Fatalf("submit %d failed: %d — %s", i+1, w.Code, w.Body.String())
		}
	}

	if mails := mailsTo(*env.relayCalls, addr); len(mails) != 1 {
		t.Fatalf("want exactly 1 confirmation across 2 submissions, got %d", len(mails))
	}
}

// The shared intake serves two programmes (migration 179). Pinned together:
// an explicit kind is stored and reaches the operator template as data; the
// startups applicant confirmation is a RAW send with true copy (there is no
// pulse_startups_received template yet — a template send here would be the
// wrong programme's mail); an absent kind means open source, so the form that
// predates the column is unchanged; and an unknown kind is refused before
// anything is written, naming the field.
func TestOpenSourceApplication_KindIsStoredAndValidated(t *testing.T) {
	env := newOSSApplicationEnv(t, true, http.StatusOK)

	t.Run("startups is stored and both mails use the startups templates", func(t *testing.T) {
		name := "Startup Kind " + uuid.NewString()
		addr := "founder-" + uuid.NewString()[:8] + "@example.com"
		env.cleanupProject(t, name)
		body := validOSSApplicationBody()
		body["project_name"] = name
		body["contact_email"] = addr
		body["kind"] = "startups"
		before := len(*env.relayCalls)
		w := env.post(t, body)
		if w.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d — %s", w.Code, w.Body.String())
		}
		var resp map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		app, err := env.db.GetOpenSourceApplication(context.Background(), resp["id"])
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if app.Kind != "startups" {
			t.Errorf("kind = %q, want startups", app.Kind)
		}
		// Operator: the startups sibling of the shared template, carrying
		// the programme and the plan an approval grants.
		ops := mailsTo((*env.relayCalls)[before:], "hello@ciphera.net")
		if len(ops) != 1 {
			t.Fatalf("want 1 operator mail, got %d", len(ops))
		}
		if ops[0]["template"] != "pulse_startups_application" {
			t.Errorf("operator template = %v, want pulse_startups_application", ops[0]["template"])
		}
		if d := mailData(t, ops[0]); d["programme"] != "startups" || d["plan_to_grant"] != "startups" {
			t.Errorf("operator data must name the programme and plan: %v", d)
		}
		// Applicant: the startups received template, never the open-source one.
		app1 := mailsTo((*env.relayCalls)[before:], addr)
		if len(app1) != 1 {
			t.Fatalf("want 1 applicant confirmation, got %d", len(app1))
		}
		if app1[0]["template"] != "pulse_startups_received" {
			t.Errorf("confirmation template = %v, want pulse_startups_received", app1[0]["template"])
		}
	})

	t.Run("absent kind means open source", func(t *testing.T) {
		name := "Default Kind " + uuid.NewString()
		env.cleanupProject(t, name)
		body := validOSSApplicationBody()
		body["project_name"] = name
		w := env.post(t, body)
		if w.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d — %s", w.Code, w.Body.String())
		}
		var resp map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		app, err := env.db.GetOpenSourceApplication(context.Background(), resp["id"])
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if app.Kind != "opensource" {
			t.Errorf("kind = %q, want opensource", app.Kind)
		}
	})

	t.Run("unknown kind is refused and stores nothing", func(t *testing.T) {
		name := "Bogus Kind " + uuid.NewString()
		env.cleanupProject(t, name)
		body := validOSSApplicationBody()
		body["project_name"] = name
		body["kind"] = "enterprise"
		w := env.post(t, body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d — %s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "kind") {
			t.Errorf("400 must name the field: %s", w.Body.String())
		}
		var n int
		_ = env.db.DB().QueryRow(`SELECT count(*) FROM opensource_applications WHERE project_name = $1`, name).Scan(&n)
		if n != 0 {
			t.Errorf("a refused kind must write nothing, found %d rows", n)
		}
	})
}
