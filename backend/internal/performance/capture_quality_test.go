package performance

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The reject bar was DERIVED from measurement, so the table below is the
// measurement. Every "real" row is a number observed on 04-09-2026 against a
// live site or a fixture — not an invented shape. If a change to the constants
// moves any of these verdicts, it has changed what the product does to a real
// customer, and the diff should say so.
func TestShouldRejectCaptureAgainstMeasuredPages(t *testing.T) {
	cases := []struct {
		name   string
		q      CaptureQuality
		reject bool
	}{
		{
			// The reported bug: 66% of the image was one flat run.
			name:   "a site with content-visibility:auto",
			q:      CaptureQuality{Graded: true, Bands: 44, BandsExpectingInk: 35, PaintGapBands: 20, LongestGapPx: 2000, GapShare: 0.5714},
			reject: true,
		},
		{
			// A mechanism the render-side fix does NOTHING for: an
			// IntersectionObserver reveal that re-hides on exit. Neutralising
			// content-visibility touched zero elements here; the grade caught it
			// anyway. This row is why the guard exists.
			name:   "reveal-and-rehide fixture, IntersectionObserver",
			q:      CaptureQuality{Graded: true, Bands: 31, BandsExpectingInk: 27, PaintGapBands: 19, LongestGapPx: 2600, GapShare: 0.7037},
			reject: true,
		},
		{
			name:   "cv-realistic fixture, the hermetic reproduction",
			q:      CaptureQuality{Graded: true, Bands: 31, BandsExpectingInk: 27, PaintGapBands: 12, LongestGapPx: 600, GapShare: 0.4444},
			reject: true,
		},
		{
			// The noise floor: ONE band, a single lazy image at y=9200 on an
			// otherwise complete 11,387px capture. Rejecting this would fail a
			// good capture every day.
			name:   "a site with one missing band",
			q:      CaptureQuality{Graded: true, Bands: 57, BandsExpectingInk: 48, PaintGapBands: 1, LongestGapPx: 200, GapShare: 0.0208},
			reject: false,
		},
		{
			name:   "a clean site",
			q:      CaptureQuality{Graded: true, Bands: 28, BandsExpectingInk: 26},
			reject: false,
		},
		{
			// A 940px login page. Only four bands expect ink, so a share is
			// meaningless — one band would read as 25% and reject it.
			name:   "id.ciphera.net, too short to judge",
			q:      CaptureQuality{Graded: true, Bands: 5, BandsExpectingInk: 4, PaintGapBands: 3, GapShare: 0.75},
			reject: false,
		},
		{
			// A 4000px vertical gradient. Zero bands expect ink because there is
			// no DOM content to expect — which is the whole point of measuring
			// against the DOM instead of measuring blankness. The row-wise
			// blankness metric this replaced called this page 100% blank.
			name:   "gradient-only page, nothing expected",
			q:      CaptureQuality{Graded: true, Bands: 20, BandsExpectingInk: 0},
			reject: false,
		},
		{
			// Absence of evidence is not evidence of a hole.
			name:   "ungraded is never a rejection",
			q:      CaptureQuality{Graded: false, Reason: "grade produced no bands"},
			reject: false,
		},
		{
			// 🔴 THE FALSE POSITIVE THAT NEARLY SHIPPED. A support page with two
			// closed accordion panels (content-visibility:hidden +
			// contain-intrinsic-size) scored 0.727 before the census learned to
			// tell "the author hid this" from "this failed to paint" — a
			// PERMANENT refusal, retried every 6h forever, invisible to the
			// customer. Post-fix it reports one ink-expecting band and no gaps.
			// One measured site carries 665,951 characters of deliberately hidden
			// content in production, so this pattern is ordinary, not exotic.
			name:   "a closed accordion is hidden on purpose, not damage",
			q:      CaptureQuality{Graded: true, Bands: 15, BandsExpectingInk: 1, PaintGapBands: 0, GapShare: 0, RenderSkippedBands: 4},
			reject: false,
		},
		{
			// 🔴 PINS THAT checkVisibility IS A DIAGNOSTIC, NOT A GATE. Chrome
			// reporting skipped content does NOT by itself refuse a capture: it
			// reports DELIBERATE HIDING as skipped: measured, a plain <details>
			// FAQ with no content-visibility anywhere reports 5 skipped bands,
			// and the accordion above reports 4. Gating on it would have refused
			// every FAQ and docs page in the fleet, forever.
			name:   "Chrome reporting skipped content is recorded, not a rejection",
			q:      CaptureQuality{Graded: true, BandsExpectingInk: 35, PaintGapBands: 0, GapShare: 0, RenderSkippedElements: 146, RenderSkippedBands: 28},
			reject: false,
		},
		{
			// The reveal-and-rehide fixture reports ZERO to Chrome's check and
			// 70% to the grade. The grade is what refuses it.
			name:   "an IntersectionObserver hazard is refused by the grade alone",
			q:      CaptureQuality{Graded: true, Bands: 31, BandsExpectingInk: 27, PaintGapBands: 19, GapShare: 0.7037, RenderSkippedBands: 0},
			reject: true,
		},
		{
			// 🔴 THE CLASS THE GRADE CANNOT SEE. A 404 or a bot wall is a real
			// page: ink-rich, fully painted, zero paint gaps. Only the status
			// says it is not the customer's site.
			name:   "a 404 that renders beautifully is still not the customer's page",
			q:      CaptureQuality{Graded: true, BandsExpectingInk: 20, PaintGapBands: 0, GapShare: 0, HTTPStatus: 404},
			reject: true,
		},
		{
			name:   "a bot wall answering 403 is refused",
			q:      CaptureQuality{Graded: true, BandsExpectingInk: 20, HTTPStatus: 403},
			reject: true,
		},
		{
			name:   "a healthy 200 is not refused",
			q:      CaptureQuality{Graded: true, BandsExpectingInk: 20, HTTPStatus: 200},
			reject: false,
		},
		{
			// An older runner sends no status. Unknown is not a rejection, the
			// same rule Graded follows.
			name:   "no status reported is unknown, not a rejection",
			q:      CaptureQuality{Graded: true, BandsExpectingInk: 20, HTTPStatus: 0},
			reject: false,
		},
		{
			// 🔴 A CENSUS THAT DID NOT RUN MUST NOT READ AS A CLEAN PAGE. The
			// runner reports graded:false for this; if it ever regressed to
			// graded:true with zero expecting bands, this row would still pass —
			// which is why the runner-side shape is pinned by
			// capture-page.test.mjs's census test as well.
			name:   "a failed dom census is ungraded, not clean",
			q:      CaptureQuality{Graded: false, Reason: "dom census did not run"},
			reject: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := ShouldRejectCapture(tc.q)
			if got != tc.reject {
				t.Fatalf("reject = %v, want %v (reason %q)", got, tc.reject, reason)
			}
			if got && reason == "" {
				t.Fatal("a rejection must carry a reason — it becomes the row's last_error")
			}
		})
	}
}

// Each constant is load-bearing on its own, so each is pinned AT the bar and at
// one step below it. A test only at the bar passes for a guard that rejects
// everything.
func TestCaptureRejectBarIsExactlyWhereItClaims(t *testing.T) {
	// gapShare: 0.15 rejects, one hair under does not.
	atShare := CaptureQuality{Graded: true, BandsExpectingInk: 20, PaintGapBands: 3, GapShare: captureMaxGapShare}
	if reject, _ := ShouldRejectCapture(atShare); !reject {
		t.Fatal("gapShare exactly at the bar must reject")
	}
	underShare := atShare
	underShare.GapShare = captureMaxGapShare - 0.0001
	if reject, _ := ShouldRejectCapture(underShare); reject {
		t.Fatal("gapShare just under the bar must not reject")
	}

	// paintGapBands: 3 rejects, 2 does not — even at a catastrophic share.
	atBands := CaptureQuality{Graded: true, BandsExpectingInk: 6, PaintGapBands: captureMinGapBands, GapShare: 0.9}
	if reject, _ := ShouldRejectCapture(atBands); !reject {
		t.Fatal("paintGapBands exactly at the bar must reject")
	}
	underBands := atBands
	underBands.PaintGapBands = captureMinGapBands - 1
	if reject, _ := ShouldRejectCapture(underBands); reject {
		t.Fatal("two gap bands is the noise floor and must not reject, whatever the share")
	}

	// HTTP status boundaries, both sides. 399 and 400 are the interesting pair:
	// a 3xx redirect chain that ended somewhere real is fine, a 4xx is not.
	for _, ok := range []int{200, 204, 301, 302, 399} {
		if reject, _ := ShouldRejectCapture(CaptureQuality{Graded: true, BandsExpectingInk: 20, HTTPStatus: ok}); reject {
			t.Fatalf("HTTP %d must not be refused", ok)
		}
	}
	for _, bad := range []int{199, 400, 403, 404, 410, 500, 503} {
		if reject, _ := ShouldRejectCapture(CaptureQuality{Graded: true, BandsExpectingInk: 20, HTTPStatus: bad}); !reject {
			t.Fatalf("HTTP %d must be refused", bad)
		}
	}

	// bandsExpectingInk: 5 can be judged, 4 cannot.
	atJudge := CaptureQuality{Graded: true, BandsExpectingInk: captureMinBandsToJudge, PaintGapBands: 5, GapShare: 1.0}
	if reject, _ := ShouldRejectCapture(atJudge); !reject {
		t.Fatal("a page with just enough bands must be judged")
	}
	underJudge := atJudge
	underJudge.BandsExpectingInk = captureMinBandsToJudge - 1
	if reject, _ := ShouldRejectCapture(underJudge); reject {
		t.Fatal("a page too short to judge must never be rejected")
	}
}

// The sweep's side of it: a rejected capture must take the FAILURE path, which
// is what preserves the last good image and backs the domain off.
func TestCaptureSweepRefusesADamagedRender(t *testing.T) {
	before := testutil.ToFloat64(metrics.CaptureRejected)
	store := &fakeCaptureStore{due: []database.DueCaptureSite{{SiteID: "site-cv", Domain: "shop.example"}}}
	runner := captureRunnerStub(t, 200, `{"screenshot":{"data":"data:image/webp;base64,HOLE","width":1350,"height":8703,
		"quality":{"graded":true,"bands":44,"bandsExpectingInk":35,"paintGapBands":20,"paintGapPx":4000,"longestGapPx":2000,"gapShare":0.5714,"firstGapPx":2600}}}`)

	NewCaptureSweep(store, time.Hour, runner).sweep(context.Background())

	if len(store.oks) != 0 {
		t.Fatalf("a capture that did not paint must never be stored as the artifact, got %v", store.oks)
	}
	if len(store.failures) != 1 {
		t.Fatalf("expected exactly one recorded failure, got %v", store.failures)
	}
	if !strings.Contains(store.failures[0], "painted nothing") {
		t.Fatalf("the recorded reason must say what was wrong, got %q", store.failures[0])
	}
	if got := testutil.ToFloat64(metrics.CaptureRejected) - before; got != 1 {
		t.Fatalf("rejection must be counted once, got %v", got)
	}
}

// A good grade stores normally — the guard must not be a blanket refusal.
func TestCaptureSweepStoresAGradedCleanRender(t *testing.T) {
	store := &fakeCaptureStore{due: []database.DueCaptureSite{{SiteID: "site-ok", Domain: "market.example"}}}
	runner := captureRunnerStub(t, 200, `{"screenshot":{"data":"data:image/webp;base64,GOOD","width":1350,"height":5422,
		"quality":{"graded":true,"bands":28,"bandsExpectingInk":26,"paintGapBands":0,"gapShare":0}}}`)

	NewCaptureSweep(store, time.Hour, runner).sweep(context.Background())

	if len(store.oks) != 1 {
		t.Fatalf("a clean graded capture must be stored, got oks=%v failures=%v", store.oks, store.failures)
	}
}

// 🔴 DEPLOY ORDER. pulse-backend and lighthouse-runner are separate
// Deployments and roll independently, so a new backend WILL see responses from
// the old runner, which carries no `quality` key at all. That must store the
// capture (the render is fine; only the grade is missing) and count itself, so
// "the guard went blind" is visible rather than silently permissive.
func TestCaptureFromAnUngradedRunnerIsStoredAndCounted(t *testing.T) {
	before := testutil.ToFloat64(metrics.CaptureUngraded)
	store := &fakeCaptureStore{due: []database.DueCaptureSite{{SiteID: "site-old", Domain: "example.com"}}}
	runner := captureRunnerStub(t, 200,
		`{"lighthouseVersion":"13.4.1","screenshot":{"data":"data:image/webp;base64,SHOT","width":1350,"height":6638}}`)

	NewCaptureSweep(store, time.Hour, runner).sweep(context.Background())

	if len(store.oks) != 1 {
		t.Fatalf("an ungraded capture must still be stored, got oks=%v failures=%v", store.oks, store.failures)
	}
	if got := testutil.ToFloat64(metrics.CaptureUngraded) - before; got != 1 {
		t.Fatalf("ungraded capture must be counted once, got %v", got)
	}
}
