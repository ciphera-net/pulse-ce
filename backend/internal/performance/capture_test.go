package performance

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Unit tests for the capture sweep: success stores the artifact, failure
// records the attempt (never fatal), and the due list drives exactly one
// render per site. The runner is a stub HTTP server; no Chrome, no DB.

type fakeCaptureStore struct {
	due      []database.DueCaptureSite
	dueErr   error
	oks      []string // "siteID/strategy/source/WxH"
	failures []string // "siteID/strategy/source/error"
	okShot   string
	stale    database.StaleCaptureCounts
	staleErr error
	// moved names the sites whose address was changed while they were rendered: the database refuses every write
	// for them. asked is every write the sweep asked for, refused or not, as "siteID@address".
	moved map[string]bool
	asked []string
}

func (f *fakeCaptureStore) GetDueCaptureSites(ctx context.Context, freshCutoff, retryCutoff time.Time, limit int) ([]database.DueCaptureSite, error) {
	return f.due, f.dueErr
}

func (f *fakeCaptureStore) StoreSiteCaptureOf(ctx context.Context, siteID, host, strategy, screenshot string, width, height int, source string) error {
	f.asked = append(f.asked, siteID+"@"+host)
	if f.moved[siteID] {
		return fmt.Errorf("store a capture: %w", database.ErrSiteAddressChanged)
	}
	f.okShot = screenshot
	f.oks = append(f.oks, siteID+"/"+strategy+"/"+source)
	return nil
}

func (f *fakeCaptureStore) RecordSiteCaptureFailureOf(ctx context.Context, siteID, host, strategy, errText, source string) error {
	f.asked = append(f.asked, siteID+"@"+host)
	if f.moved[siteID] {
		return fmt.Errorf("record a capture failure: %w", database.ErrSiteAddressChanged)
	}
	f.failures = append(f.failures, siteID+"/"+strategy+"/"+source+"/"+errText)
	return nil
}

func (f *fakeCaptureStore) CountStaleActiveCaptures(ctx context.Context, cutoff time.Time) (database.StaleCaptureCounts, error) {
	return f.stale, f.staleErr
}

func captureRunnerStub(t *testing.T, status int, body string) *Runner {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/capture" {
			t.Errorf("sweep must call /capture, called %s", r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewRunner(srv.URL, "test-token")
}

func TestCaptureSweepStoresSuccessfulRender(t *testing.T) {
	store := &fakeCaptureStore{due: []database.DueCaptureSite{{SiteID: "site-1", Domain: "example.com"}}}
	runner := captureRunnerStub(t, 200,
		`{"lighthouseVersion":"13.4.1","screenshot":{"data":"data:image/webp;base64,SHOT","width":1350,"height":6638}}`)

	NewCaptureSweep(store, time.Hour, runner).sweep(context.Background())

	if len(store.oks) != 1 || store.oks[0] != "site-1/desktop/"+database.CaptureSourceSweep {
		t.Fatalf("expected one sweep-sourced desktop upsert, got %v", store.oks)
	}
	if store.okShot != "data:image/webp;base64,SHOT" {
		t.Fatalf("stored screenshot must be the runner's, got %q", store.okShot)
	}
	if len(store.failures) != 0 {
		t.Fatalf("no failures expected, got %v", store.failures)
	}
}

// A site whose address was changed while it was rendered gets nothing written, neither the picture nor a failure,
// and the sweep goes on to the next site. Every write names the address that was rendered, which is what lets the
// database refuse it.
//
// MUTATION CHECK: write through a function that does not name the address and `asked` goes red; treat the refusal
// as a failure to record (call the failure writer after it) and site-1 gets a failure row; stop the sweep on it
// and site-2 is not stored.
func TestCaptureSweepWritesNothingForASiteWhoseAddressChanged(t *testing.T) {
	for _, tc := range []struct {
		label  string
		status int
		body   string
	}{
		{"the render succeeded", 200, `{"lighthouseVersion":"13.4.1","screenshot":{"data":"data:image/webp;base64,SHOT","width":1350,"height":6638}}`},
		{"the render failed", 502, `{"error":"capture produced no full-page screenshot"}`},
	} {
		store := &fakeCaptureStore{
			due:   []database.DueCaptureSite{{SiteID: "site-1", Domain: "old.example"}, {SiteID: "site-2", Domain: "example.com"}},
			moved: map[string]bool{"site-1": true},
		}
		NewCaptureSweep(store, time.Hour, captureRunnerStub(t, tc.status, tc.body)).sweep(context.Background())

		if got := strings.Join(store.asked, ","); got != "site-1@old.example,site-2@example.com" {
			t.Errorf("%s: writes asked for %q, want one a site, each naming the address that was rendered", tc.label, got)
		}
		for _, written := range append(append([]string{}, store.oks...), store.failures...) {
			if strings.HasPrefix(written, "site-1/") {
				t.Errorf("%s: something was written for the site whose address changed: %q", tc.label, written)
			}
		}
		if len(store.oks)+len(store.failures) != 1 {
			t.Errorf("%s: %d write(s) landed (oks %v, failures %v), want exactly one, the other site's", tc.label, len(store.oks)+len(store.failures), store.oks, store.failures)
		}
	}
}

func TestCaptureSweepRecordsFailureHonestly(t *testing.T) {
	store := &fakeCaptureStore{due: []database.DueCaptureSite{{SiteID: "site-2", Domain: "dead.example.com"}}}
	runner := captureRunnerStub(t, 502, `{"error":"capture produced no full-page screenshot"}`)

	NewCaptureSweep(store, time.Hour, runner).sweep(context.Background())

	if len(store.oks) != 0 {
		t.Fatalf("a failed render must not store an artifact, got %v", store.oks)
	}
	if len(store.failures) != 1 || !strings.Contains(store.failures[0], "capture produced no full-page screenshot") {
		t.Fatalf("failure must be recorded with the runner's cause, got %v", store.failures)
	}
	if !strings.HasPrefix(store.failures[0], "site-2/desktop/"+database.CaptureSourceSweep) {
		t.Fatalf("failure must carry site/strategy/source, got %v", store.failures)
	}
}

func TestCaptureSweepEmptyResponseIsContractBreak(t *testing.T) {
	// A 200 with no image would render as a blank card if stored; the client
	// must convert it into a recorded failure instead.
	store := &fakeCaptureStore{due: []database.DueCaptureSite{{SiteID: "site-3", Domain: "example.com"}}}
	runner := captureRunnerStub(t, 200, `{"lighthouseVersion":"13.4.1","screenshot":{"data":"","width":0,"height":0}}`)

	NewCaptureSweep(store, time.Hour, runner).sweep(context.Background())

	if len(store.oks) != 0 {
		t.Fatalf("an empty screenshot must never be stored as ok, got %v", store.oks)
	}
	if len(store.failures) != 1 || !strings.Contains(store.failures[0], "no screenshot") {
		t.Fatalf("empty screenshot must be a recorded failure, got %v", store.failures)
	}
}

func TestCaptureSweepDueQueryFailureDoesNothing(t *testing.T) {
	store := &fakeCaptureStore{dueErr: context.DeadlineExceeded}
	runner := captureRunnerStub(t, 200, `{}`)

	NewCaptureSweep(store, time.Hour, runner).sweep(context.Background())

	if len(store.oks) != 0 || len(store.failures) != 0 {
		t.Fatalf("a failed due query must not write anything, got %v / %v", store.oks, store.failures)
	}
}
func TestCaptureSweepRecordsHealthOnlyOnCompletedPasses(t *testing.T) {
	// promauto gauges are process-global; this test therefore runs its
	// scenarios sequentially and compares against its own baseline.
	runner := captureRunnerStub(t, 200,
		`{"lighthouseVersion":"13.4.1","screenshot":{"data":"data:image/webp;base64,S","width":10,"height":10}}`)

	// A completed pass (even with nothing due) advances the timestamp and
	// publishes the stale count.
	healthy := &fakeCaptureStore{stale: database.StaleCaptureCounts{Stale: 3, SiteCertFault: 2}}
	NewCaptureSweep(healthy, time.Hour, runner).sweep(context.Background())
	ts1 := testutil.ToFloat64(metrics.CaptureSweepLastSuccess)
	if ts1 <= 0 {
		t.Fatalf("a completed pass must advance the freshness timestamp, got %v", ts1)
	}
	if got := testutil.ToFloat64(metrics.CaptureStaleActiveSites); got != 3 {
		t.Fatalf("stale gauge = %v, want 3 (the store's count)", got)
	}
	// INFRA-75: a site whose own certificate is wrong is published on its own
	// gauge and is NOT added to the paging one.
	if got := testutil.ToFloat64(metrics.CaptureStaleSiteCertFaultSites); got != 2 {
		t.Fatalf("site-cert-fault gauge = %v, want 2", got)
	}

	// A pass that cannot even read its worklist did NOT complete — the
	// timestamp must not advance (its aging is the CaptureSweepStalled signal).
	metrics.CaptureSweepLastSuccess.Set(42)
	broken := &fakeCaptureStore{dueErr: context.DeadlineExceeded}
	NewCaptureSweep(broken, time.Hour, runner).sweep(context.Background())
	if got := testutil.ToFloat64(metrics.CaptureSweepLastSuccess); got != 42 {
		t.Fatalf("a failed due query must not record health, timestamp moved to %v", got)
	}
}

// The sweep's log lines name a site by its id and never by its address (R90, 10-12-2026): a stored picture, a picture
// refused on its quality, and a failed render, whose line carries the failure's class instead of the runner's error
// (that text names the address; the attempt state keeps it, as RecordsFailureHonestly shows).
//
// MUTATION CHECK: put the target URL back on any of the three lines, or log res.Err on the failure's, and the address
// goes red; drop the class and the cause goes red.
func TestCaptureSweepLogsTheSiteNotItsAddress(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	const domain = "shop.secret-site.example"

	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   []string
	}{
		{"stored", 200, `{"lighthouseVersion":"13.4.1","screenshot":{"data":"data:image/webp;base64,SHOT","width":1350,"height":6638}}`,
			[]string{`"msg":"capture stored"`}},
		{"refused on its quality", 200, `{"lighthouseVersion":"13.4.1","screenshot":{"data":"data:image/webp;base64,SHOT","width":1350,"height":6638,"quality":{"httpStatus":403}}}`,
			[]string{`"msg":"capture rejected on quality"`, "the page answered HTTP 403"}},
		{"failed", 400, `{"error":"dns lookup failed for ` + domain + `: ENOTFOUND"}`,
			[]string{`"msg":"capture failed"`, `"cause":"dns"`}},
	} {
		logs.Reset()
		store := &fakeCaptureStore{due: []database.DueCaptureSite{{SiteID: "site-7", Domain: domain}}}
		NewCaptureSweep(store, time.Hour, captureRunnerStub(t, tc.status, tc.body)).sweep(context.Background())
		line := logs.String()
		for _, want := range append(tc.want, `"siteID":"site-7"`) {
			if !strings.Contains(line, want) {
				t.Errorf("%s: the log lacks %s: %s", tc.name, want, line)
			}
		}
		if strings.Contains(line, "secret-site") || strings.Contains(line, `"url"`) {
			t.Errorf("%s: the log names the site's address: %s", tc.name, line)
		}
		if tc.name == "failed" && (len(store.failures) != 1 || !strings.Contains(store.failures[0], domain)) {
			t.Errorf("the failure's own text must still reach the attempt state for triage: %v", store.failures)
		}
	}
}
