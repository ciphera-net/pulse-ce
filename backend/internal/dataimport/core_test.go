package dataimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// The backoff is the §3.3 contract: 10 s doubling to a 10 min ceiling.
func TestDataImportBackoff(t *testing.T) {
	for _, tc := range []struct {
		n    int
		want time.Duration
	}{
		{1, 10 * time.Second},
		{2, 20 * time.Second},
		{3, 40 * time.Second},
		{6, 320 * time.Second},
		{7, 10 * time.Minute},
		{10, 10 * time.Minute},
		{50, 10 * time.Minute},
	} {
		if got := backoff(tc.n); got != tc.want {
			t.Errorf("backoff(%d) = %v, want %v", tc.n, got, tc.want)
		}
	}
}

type stubAdapter struct{ source string }

func (s stubAdapter) Source() string { return s.source }
func (s stubAdapter) Kind() Kind     { return KindOAuth }
func (s stubAdapter) Plan(context.Context, PlanRequest) (*Plan, error) {
	return nil, errors.New("not used")
}
func (s stubAdapter) FetchStep(context.Context, Job, Step, int64) (*StepResult, error) {
	return nil, errors.New("not used")
}
func (s stubAdapter) Revoke(context.Context, []byte) error { return nil }

// Two adapters claiming one source is a wiring bug that must stop the boot, not let the later
// registration silently win.
func TestDataImportRegistryRefusesADuplicateSource(t *testing.T) {
	// * "second" is deliberately NOT a real sourceid (unlike "plausible", which this test used
	// * before the Kind cross-check landed): stubAdapter always answers KindOAuth, and a real,
	// * KNOWN source whose sourceid.KindOf disagrees (e.g. plausible, an upload_aggregate source)
	// * would now panic here for a reason unrelated to what this test checks (duplicates).
	r := NewRegistry(stubAdapter{"ga4"}, stubAdapter{"second"})
	if a, ok := r.Get("ga4"); !ok || a.Source() != "ga4" {
		t.Fatalf("Get(ga4) = %v, %v", a, ok)
	}
	if _, ok := r.Get("matomo"); ok {
		t.Fatal("an unregistered source must not resolve")
	}
	if got := r.Sources(); !reflect.DeepEqual(got, []string{"ga4", "second"}) {
		t.Fatalf("Sources() = %v", got)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("registering a second adapter for ga4 must panic")
		}
	}()
	r.Register(stubAdapter{"ga4"})
}

type uploadStub struct {
	stubAdapter
	kind Kind
}

func (u uploadStub) Kind() Kind { return u.kind }

// An upload source has no pull adapter (design §3.12b M2-b): registering one would hand the worker
// a FetchStep with nothing to fetch, so it stops the boot like a duplicate does.
func TestDataImportRegistryRefusesAnUploadSource(t *testing.T) {
	for _, k := range []Kind{KindUploadAggregate, KindUploadRaw} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("registering a %s adapter must panic", k)
				}
			}()
			NewRegistry(uploadStub{stubAdapter{"plausible"}, k})
		}()
	}
	if got := NewRegistry(stubAdapter{"ga4"}).Sources(); len(got) != 1 {
		t.Fatalf("a pull adapter must still register, got %v", got)
	}
}

// A registered adapter's own Kind() must agree with sourceid.KindOf(source) — the static map
// GET .../data-imports/sources reports on the wire (design §3.10b M11-b). Red-teamed 2026-09-28
// (gate-4-live-ui, PULSE-118): a Matomo adapter registered with the wrong Kind (KindOAuth; the real
// adapter is KindAPIKey) went in with no complaint, and the sources route then reported the WRONG
// kind unconditionally from sourceid.KindOf, never checked against the adapter actually behind it.
// This must stop the boot, like the duplicate-source and upload-source wiring bugs already do,
// rather than let production silently disagree with itself about a source's own kind.
//
// MUTATION CHECK: delete the KindOf cross-check in Register and this goes red (no panic).
func TestDataImportRegistryRefusesAnAdapterWhoseKindDisagreesWithSourceid(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("registering matomo with the wrong Kind (oauth, not the real api_key) must panic")
		}
		msg := fmt.Sprint(r)
		for _, want := range []string{"matomo", "oauth", "api_key"} {
			if !strings.Contains(msg, want) {
				t.Errorf("panic message %q does not mention %q", msg, want)
			}
		}
	}()
	NewRegistry(uploadStub{stubAdapter{sourceid.Matomo}, KindOAuth})
}

// An adapter for a source id sourceid does not know — every test double in this file, including
// "ga4"/"second" above — is not checked against anything: sourceid.KindOf answers unknown, so the
// cross-check is a deliberate no-op rather than a false positive on a fixture's made-up source.
func TestDataImportRegistryDoesNotCheckKindForAnUnknownSource(t *testing.T) {
	r := NewRegistry(uploadStub{stubAdapter{"an-unknown-test-double"}, KindOAuth})
	if _, ok := r.Get("an-unknown-test-double"); !ok {
		t.Fatal("an adapter for a source id unknown to sourceid must still register")
	}
}

func TestDataImportNilRegistryResolvesNothing(t *testing.T) {
	var r *Registry
	if _, ok := r.Get("ga4"); ok {
		t.Fatal("a nil registry resolved a source")
	}
}

// Only the kinds that reach a source over the network carry a credential.
func TestDataImportKindsThatHoldACredential(t *testing.T) {
	for k, want := range map[Kind]bool{KindOAuth: true, KindAPIKey: true, KindUploadAggregate: false, KindUploadRaw: false} {
		if got := k.holdsCredential(); got != want {
			t.Errorf("%s.holdsCredential() = %v, want %v", k, got, want)
		}
	}
}

func TestDataImportCredentialRoundTrip(t *testing.T) {
	key := "0123456789abcdef0123456789abcdef"
	sealed, err := SealCredential(key, []byte("1//refresh-token"))
	if err != nil {
		t.Fatal(err)
	}
	if string(sealed) == "1//refresh-token" {
		t.Fatal("the sealed credential is the plaintext")
	}
	plain, err := openCredential(key, sealed)
	if err != nil || string(plain) != "1//refresh-token" {
		t.Fatalf("open = %q, %v", plain, err)
	}
	if _, err := openCredential("fedcba9876543210fedcba9876543210", sealed); err == nil {
		t.Fatal("a credential opened under the wrong key")
	}
	if _, err := SealCredential("short", []byte("x")); !errors.Is(err, ErrEncryptionKey) {
		t.Fatalf("a short key must be refused with ErrEncryptionKey, got %v", err)
	}
}

func TestDataImportStepsRoundTripAndPlanRecord(t *testing.T) {
	steps := []Step{
		{Report: "daily", Start: "2025-01-01", End: "2025-01-31"},
		{Report: "pages", Start: "2025-02-01", End: "2025-02-28", Params: json.RawMessage(`{"limit":100000}`)},
	}
	raw, err := EncodeSteps(steps)
	if err != nil {
		t.Fatal(err)
	}
	back, err := DecodeSteps(raw)
	if err != nil || !reflect.DeepEqual(back, steps) {
		t.Fatalf("round trip = %+v, %v", back, err)
	}

	plan := &Plan{SourceTimezone: "Europe/Brussels", RangeStart: "2025-01-01", RangeEnd: "2025-02-28", Steps: steps}
	rec, err := plan.Record(Job{PropertyID: "properties/9", Options: json.RawMessage(`{"stream_ids":["1"]}`)}, "Example", nil)
	if err != nil {
		t.Fatal(err)
	}
	if rec.PropertyID != "properties/9" || rec.PropertyName != "Example" || len(rec.Steps) != 2 ||
		string(rec.SourceOptions) != `{"stream_ids":["1"]}` || rec.RangeEnd != "2025-02-28" {
		t.Fatalf("record = %+v", rec)
	}
	if _, err := (&Plan{}).Record(Job{}, "", nil); err == nil {
		t.Fatal("an empty plan must not be recordable")
	}
}

// The error helpers are what the worker sorts on; errors.As must see through wrapping.
func TestDataImportErrorClassesSurviveWrapping(t *testing.T) {
	until := time.Date(2026, 9, 26, 15, 0, 0, 0, time.UTC)
	var wait *WaitError
	if err := errors.Join(errors.New("ctx"), Wait(until, "hourly quota")); !errors.As(err, &wait) || !wait.Until.Equal(until) {
		t.Fatalf("a wrapped Wait was not recognised: %v", err)
	}
	var term *TerminalError
	cause := errors.New("invalid_grant")
	err := Terminal(CodeReconnectRequired, cause)
	if !errors.As(err, &term) || term.Code != CodeReconnectRequired || !errors.Is(err, cause) {
		t.Fatalf("Terminal lost its code or cause: %v", err)
	}
}

// 🔑 The database reads a step's window by its JSON keys — StoreDataImportPlan and
// SplitDataImportStep validate them, and a failed import's visible history is bounded by the
// earliest "start" still ahead of the cursor. A renamed tag would make every failure show nothing.
func TestDataImportStepWindowKeysAreWhatTheDatabaseReads(t *testing.T) {
	b, err := json.Marshal(Step{Report: "daily", Start: "2025-01-01", End: "2025-01-31"})
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	if err := json.Unmarshal(b, &keys); err != nil {
		t.Fatal(err)
	}
	if keys["start"] != "2025-01-01" || keys["end"] != "2025-01-31" {
		t.Fatalf("a step marshals as %s; the database reads \"start\" and \"end\"", b)
	}
}

// The revoke backoff: 1 min doubling to a 1 h ceiling, so ten refusals span about five hours.
func TestDataImportRevokeBackoff(t *testing.T) {
	var total time.Duration
	for n := 1; n < maxRevokeAttempts; n++ {
		total += revokeBackoff(n)
	}
	if revokeBackoff(1) != time.Minute || revokeBackoff(2) != 2*time.Minute || revokeBackoff(7) != time.Hour ||
		revokeBackoff(50) != time.Hour {
		t.Fatalf("revoke backoff: %v %v %v %v", revokeBackoff(1), revokeBackoff(2), revokeBackoff(7), revokeBackoff(50))
	}
	if total < 4*time.Hour || total > 6*time.Hour {
		t.Fatalf("ten attempts span %v, want about five hours", total)
	}
}
