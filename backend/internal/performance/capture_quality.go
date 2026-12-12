package performance

import "fmt"

// * CaptureQuality is the runner's self-assessment of a capture: how much of
// * what the DOM said was on the page actually painted into the image. The
// * runner MEASURES and this package DECIDES — the same split as the median
// * rule, and for the same reason: the interesting rule stays in Go where it is
// * unit-testable and mutation-testable.
// *
// * See runner/capture-page.mjs for how the bands are computed.
type CaptureQuality struct {
	// * Graded is false when the grader could not run at all (a page that
	// * refused to be measured, a decode failure). NOT a verdict of "bad" —
	// * absence of evidence, and treated as such below.
	Graded bool   `json:"graded"`
	Reason string `json:"reason,omitempty"`

	Bands             int     `json:"bands"`
	BandsExpectingInk int     `json:"bandsExpectingInk"`
	PaintGapBands     int     `json:"paintGapBands"`
	PaintGapPx        int     `json:"paintGapPx"`
	LongestGapPx      int     `json:"longestGapPx"`
	GapShare          float64 `json:"gapShare"`
	FirstGapPx        *int    `json:"firstGapPx"`
	GradeMs           int     `json:"gradeMs"`

	// * Chrome's OWN answer, via Element.checkVisibility({contentVisibilityAuto}):
	// * elements holding content Chrome was still refusing to render at the
	// * instant of capture. DIAGNOSTIC ONLY — see the note on ShouldRejectCapture
	// * for why this is logged and not gated on.
	RenderSkippedElements int `json:"renderSkippedElements"`
	RenderSkippedBands    int `json:"renderSkippedBands"`

	// * The main-frame HTTP status and the URL the page ended on. A bot wall, a
	// * 404 or a 410 is a real, ink-rich page that grades perfectly clean; the
	// * status is the only thing that says it is not the customer's site.
	// * 0 means the runner did not report one (an older image) — unknown, not OK.
	HTTPStatus int    `json:"httpStatus"`
	FinalURL   string `json:"finalUrl"`

	// * Same-document iframes the census could not reach. Runtime.evaluate sees
	// * the main frame only, so a page whose content lives in a frame is
	// * known-unmeasured rather than silently clean.
	Frames int `json:"frames"`
}

// * The reject bar, derived from measurement on 04-09-2026 rather than chosen.
// * Every number below is a real observation; see the table in the doc comment
// * on ShouldRejectCapture.
const (
	// * captureMinBandsToJudge: below this the page is too short for a share to
	// * mean anything. id.ciphera.net is a 940px login page with FOUR bands
	// * expecting ink — one unlucky band there would read as 25% and reject a
	// * capture that is fine.
	captureMinBandsToJudge = 5

	// * captureMinGapBands: one missing band is the noise floor, not a hole.
	// * One site measured exactly one (a single lazy image at y=9200)
	// * on an otherwise complete 11,387px capture.
	captureMinGapBands = 3

	// * captureMaxGapShare: the share of ink-expecting bands allowed to be
	// * blank. The worst REJECT measured is 0.444 and the worst ACCEPT is
	// * 0.021, so 0.15 sits an order of magnitude clear of both.
	captureMaxGapShare = 0.15
)

// * ShouldRejectCapture decides whether a rendered capture is too damaged to
// * become the customer's imagery. It returns the reason so the failure row and
// * the log say what was actually wrong.
// *
// * 🔴 THIS IS THE DURABLE HALF OF THE 04-09-2026 FIX, and it is deliberately
// * IGNORANT of why a band failed to paint. content-visibility was the third
// * mechanism to break this feature in three weeks; the fourth will not be
// * content-visibility. A guard that asks "did what the DOM says is here
// * actually paint?" catches a mechanism nobody has met yet — including ones
// * with no render-side fix at all, like a virtualised list, whose rows are
// * UNMOUNTED rather than hidden and which therefore cannot be recovered by any
// * CSS override.
// *
// * Measured separation (gapShare), all on real pages:
// *
// *   REJECT  site A, content-visibility               0.571  (20 gap bands)
// *   REJECT  reveal-rehide fixture, IntersectionObs   0.704  (19 gap bands)
// *   REJECT  cv-realistic fixture                     0.444  (12 gap bands)
// *   accept  site B                                   0.021  ( 1 gap band)
// *   accept  site C / pulse / ciphera / id            0.000
// *   accept  gradient-only, minimalist, dark fixtures 0.000  (no ink expected)
// *
// * An UNGRADED capture is ACCEPTED. Grading is a diagnostic bolted onto a
// * render that already succeeded; refusing an image because the grader tripped
// * would let the safety net cause the outage it exists to prevent. The caller
// * counts ungraded captures separately so a systematic grading failure is
// * visible rather than silently permissive.
// *
// * 🔴 RenderSkippedBands IS NOT A GATE, and that is a decision, not an
// * oversight. It reports what Chrome's own checkVisibility says is still
// * render-skipped — which after a successful neutralisation is 0 BY
// * CONSTRUCTION, so it can only fire when the neutraliser already failed. That
// * case is covered: the same fixture with neutralisation off scores 0.444 on
// * the grade and is refused on that alone. Gating on it would add nothing and
// * risk a great deal — if a future Chrome widened what checkVisibility reports,
// * a gate here would refuse captures fleet-wide and freeze every customer's
// * imagery, where the grade degrades gracefully. It is logged for triage.
func ShouldRejectCapture(q CaptureQuality) (bool, string) {
	// * A page that answered with an error is not the customer's page, however
	// * well it renders. A 404, a 410 or a bot wall answering 403 is ink-rich and
	// * grades perfectly CLEAN — the grade below cannot see this class at all,
	// * because nothing failed to paint. Only the status says so.
	// *
	// * Deliberately NOT gating on FinalURL: apex-to-www and http-to-https
	// * redirects are ordinary, so a host comparison would refuse healthy sites.
	// * The URL is recorded for triage instead.
	// *
	// * 0 means the runner sent no status (an image predating this contract), and
	// * unknown is not a rejection — same rule as Graded.
	if q.HTTPStatus != 0 && (q.HTTPStatus < 200 || q.HTTPStatus >= 400) {
		return true, fmt.Sprintf(
			"capture rejected: the page answered HTTP %d — an error page or a bot wall renders fine and would otherwise be stored as the customer's site",
			q.HTTPStatus)
	}
	if !q.Graded {
		return false, ""
	}
	if q.BandsExpectingInk < captureMinBandsToJudge {
		return false, ""
	}
	if q.PaintGapBands < captureMinGapBands {
		return false, ""
	}
	if q.GapShare < captureMaxGapShare {
		return false, ""
	}
	return true, fmt.Sprintf(
		"capture rejected: %d of %d bands that should hold content painted nothing (%.0f%%, longest run %dpx starting at %dpx) — the page rendered but did not paint",
		q.PaintGapBands, q.BandsExpectingInk, q.GapShare*100, q.LongestGapPx, firstGapOrZero(q))
}

func firstGapOrZero(q CaptureQuality) int {
	if q.FirstGapPx == nil {
		return 0
	}
	return *q.FirstGapPx
}
