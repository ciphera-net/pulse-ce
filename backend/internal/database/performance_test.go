package database

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// Integration tests for the Performance instrument rebuild (migration 139): the
// provenance columns, the error-row contract, latest-per-strategy selection,
// the imagery blob diet, and the config's loss of `url`. Self-skip without
// TEST_DATABASE_URL (same contract as testDB). These MUST be listed in
// .woodpecker/test.yml's anchored -run allowlist or CI never runs them —
// verified by ./scripts/check-ci-test-selection.sh.

func seedPerformanceCheck(t *testing.T, c *Client, check *PerformanceCheck) *PerformanceCheck {
	t.Helper()
	if check.TriggeredBy == "" {
		check.TriggeredBy = "scheduled"
	}
	if check.CheckedAt.IsZero() {
		check.CheckedAt = time.Now().UTC()
	}
	if err := c.InsertPerformanceCheck(context.Background(), check); err != nil {
		t.Fatalf("seedPerformanceCheck: %v", err)
	}
	return check
}

func okCheck(siteID, strategy string, at time.Time, perf float32) *PerformanceCheck {
	p := perf
	runs := 3
	ver := "13.4.1"
	return &PerformanceCheck{
		SiteID: siteID, Strategy: strategy, Source: PerformanceSourceLighthouse,
		Status: PerformanceStatusOK, LighthouseVersion: &ver, Runs: &runs,
		PerformanceScore: &p, Audits: json.RawMessage(`[]`), CheckedAt: at,
	}
}

func errCheck(siteID, strategy string, at time.Time, msg string) *PerformanceCheck {
	m := msg
	zero := 0
	return &PerformanceCheck{
		SiteID: siteID, Strategy: strategy, Source: PerformanceSourceLighthouse,
		Status: PerformanceStatusError, Error: &m, Runs: &zero,
		TriggeredBy: "scheduled", CheckedAt: at,
	}
}

// TestPerformanceCheckRoundTripsEveryColumn is the guard against the write-only
// column trap: a column added to the INSERT but missed in the SELECT reads back
// as its zero value everywhere in the product and NOTHING fails. This writes a
// distinct, non-zero value into every field and asserts each one survives the
// round trip, so a forgotten column in either list is a red test rather than a
// silent data loss.
func TestPerformanceCheckRoundTripsEveryColumn(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	ctx := context.Background()

	ver := "13.4.1"
	runs := 3
	perf, a11y, bp, seo := float32(72), float32(97), float32(100), float32(92)
	cls := float32(0.011)
	// Every value here must be DISTINCT. lcp and tti were both 6090, which made
	// transposing &c.LCPMs and &c.TTIMs in performanceCheckDests invisible — the
	// round trip succeeded while production wrote LCP into the tti_ms column and
	// vice versa. "Distinct" is what makes this a positional guard rather than a
	// presence guard.
	lcp, tbt, fcp, si, tti := 6090, 52, 1427, 1956, 7311
	shot := "data:image/jpeg;base64,AAAA"
	at := time.Now().UTC().Truncate(time.Microsecond)

	in := &PerformanceCheck{
		SiteID: site.ID, Strategy: "mobile",
		Source: PerformanceSourceLighthouse, Status: PerformanceStatusOK,
		LighthouseVersion: &ver, Runs: &runs,
		RunsDetail:       json.RawMessage(`[{"run":1,"perf":72,"lcp_ms":6090,"selected":true}]`),
		PerformanceScore: &perf, AccessibilityScore: &a11y, BestPracticesScore: &bp, SEOScore: &seo,
		LCPMs: &lcp, CLS: &cls, TBTMs: &tbt, FCPMs: &fcp, SIMs: &si, TTIMs: &tti,
		Audits:      json.RawMessage(`[{"id":"unused-javascript","title":"Reduce unused JavaScript","category":"opportunity"}]`),
		Screenshot:  &shot,
		Filmstrip:   json.RawMessage(`[{"timing":500,"data":"data:image/jpeg;base64,BBBB"}]`),
		TriggeredBy: "manual", CheckedAt: at,
	}
	seedPerformanceCheck(t, c, in)

	got, err := c.GetPerformanceCheckByID(ctx, in.ID)
	if err != nil {
		t.Fatalf("GetPerformanceCheckByID: %v", err)
	}
	if got == nil {
		t.Fatal("GetPerformanceCheckByID returned nil for a row that was just inserted")
	}

	// Identity first. `id` and `site_id` were never asserted, so dropping either
	// from performanceCheckColumns/performanceCheckDests left this test — the one
	// written specifically to catch that — green. In production an empty id
	// makes GetPerformanceCheckHandler's `check.SiteID != siteID` guard 404 every
	// check, and the page's navigator (which maps c.id) cannot load any of them.
	if got.ID != in.ID {
		t.Errorf("id = %q, want %q — the id column is not being read back", got.ID, in.ID)
	}
	if got.SiteID != site.ID {
		t.Errorf("site_id = %q, want %q — the ownership check reads this and would 404 every check", got.SiteID, site.ID)
	}
	if got.Strategy != "mobile" {
		t.Errorf("strategy = %q, want mobile", got.Strategy)
	}
	if got.Source != PerformanceSourceLighthouse {
		t.Errorf("source = %q, want %q", got.Source, PerformanceSourceLighthouse)
	}
	if got.Status != PerformanceStatusOK {
		t.Errorf("status = %q, want %q", got.Status, PerformanceStatusOK)
	}
	if got.Error != nil {
		t.Errorf("error = %v, want nil on an ok row", *got.Error)
	}
	if got.LighthouseVersion == nil || *got.LighthouseVersion != ver {
		t.Errorf("lighthouse_version = %v, want %q", got.LighthouseVersion, ver)
	}
	if got.Runs == nil || *got.Runs != runs {
		t.Errorf("runs = %v, want %d", got.Runs, runs)
	}
	if len(got.RunsDetail) == 0 {
		t.Error("runs_detail came back empty — it is write-only")
	}
	if got.PerformanceScore == nil || *got.PerformanceScore != perf {
		t.Errorf("performance_score = %v, want %v", got.PerformanceScore, perf)
	}
	if got.AccessibilityScore == nil || *got.AccessibilityScore != a11y {
		t.Errorf("accessibility_score = %v, want %v", got.AccessibilityScore, a11y)
	}
	if got.BestPracticesScore == nil || *got.BestPracticesScore != bp {
		t.Errorf("best_practices_score = %v, want %v", got.BestPracticesScore, bp)
	}
	if got.SEOScore == nil || *got.SEOScore != seo {
		t.Errorf("seo_score = %v, want %v", got.SEOScore, seo)
	}
	if got.LCPMs == nil || *got.LCPMs != lcp {
		t.Errorf("lcp_ms = %v, want %d", got.LCPMs, lcp)
	}
	if got.CLS == nil || *got.CLS != cls {
		t.Errorf("cls = %v, want %v", got.CLS, cls)
	}
	if got.TBTMs == nil || *got.TBTMs != tbt {
		t.Errorf("tbt_ms = %v, want %d", got.TBTMs, tbt)
	}
	if got.FCPMs == nil || *got.FCPMs != fcp {
		t.Errorf("fcp_ms = %v, want %d", got.FCPMs, fcp)
	}
	if got.SIMs == nil || *got.SIMs != si {
		t.Errorf("si_ms = %v, want %d", got.SIMs, si)
	}
	if got.TTIMs == nil || *got.TTIMs != tti {
		t.Errorf("tti_ms = %v, want %d", got.TTIMs, tti)
	}
	if got.Screenshot == nil || *got.Screenshot != shot {
		t.Errorf("screenshot = %v, want %q", got.Screenshot, shot)
	}
	if len(got.Filmstrip) == 0 {
		t.Error("filmstrip came back empty — it is write-only")
	}
	if len(got.Audits) == 0 {
		t.Error("audits came back empty — it is write-only")
	}
	if got.TriggeredBy != "manual" {
		t.Errorf("triggered_by = %q, want %q", got.TriggeredBy, "manual")
	}
	if !got.CheckedAt.UTC().Equal(at) {
		t.Errorf("checked_at = %v, want %v", got.CheckedAt.UTC(), at)
	}
}

// TestPerformanceLatestIsPerStrategyAndExcludesErrors pins the F6 fix. The old
// query was `ORDER BY checked_at DESC LIMIT 2` with NO strategy filter, so when
// one strategy produced two of the newest rows the other tab silently rendered
// an older check as current. The fixture below is exactly that shape.
func TestPerformanceLatestIsPerStrategyAndExcludesErrors(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	ctx := context.Background()
	base := time.Now().UTC().Add(-72 * time.Hour)

	seedPerformanceCheck(t, c, okCheck(site.ID, "mobile", base, 50))
	seedPerformanceCheck(t, c, okCheck(site.ID, "desktop", base, 60))
	// Two NEWER mobile rows. Under `LIMIT 2` these are both of the results and
	// desktop disappears entirely.
	seedPerformanceCheck(t, c, okCheck(site.ID, "mobile", base.Add(24*time.Hour), 70))
	seedPerformanceCheck(t, c, okCheck(site.ID, "mobile", base.Add(48*time.Hour), 80))
	// And the newest mobile attempt of all is a FAILURE, which must not be
	// served as the numbers to render.
	seedPerformanceCheck(t, c, errCheck(site.ID, "mobile", base.Add(60*time.Hour), "chrome timeout"))

	got, err := c.GetLatestPerformanceChecks(ctx, site.ID)
	if err != nil {
		t.Fatalf("GetLatestPerformanceChecks: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d checks, want exactly one per strategy", len(got))
	}

	byStrategy := map[string]*PerformanceCheck{}
	for _, ch := range got {
		byStrategy[ch.Strategy] = ch
	}
	m, ok := byStrategy["mobile"]
	if !ok {
		t.Fatal("no mobile check returned")
	}
	d, ok := byStrategy["desktop"]
	if !ok {
		t.Fatal("no desktop check returned — the strategy-blind LIMIT 2 is back")
	}
	if m.PerformanceScore == nil || *m.PerformanceScore != 80 {
		t.Errorf("mobile score = %v, want the newest SUCCESSFUL mobile check (80)", m.PerformanceScore)
	}
	if d.PerformanceScore == nil || *d.PerformanceScore != 60 {
		t.Errorf("desktop score = %v, want 60", d.PerformanceScore)
	}
	if m.Status != PerformanceStatusOK || d.Status != PerformanceStatusOK {
		t.Error("an error row was returned as renderable data")
	}
}

// TestPerformanceLatestAttemptsIncludeErrors is the other half of the F4 fix. The
// status line can only say "check failed — showing the last successful run" if
// the failure is retrievable at all; the previous behaviour stored no row for a
// failed check, so there was nothing to report.
func TestPerformanceLatestAttemptsIncludeErrors(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	ctx := context.Background()
	base := time.Now().UTC().Add(-48 * time.Hour)

	okRow := seedPerformanceCheck(t, c, okCheck(site.ID, "mobile", base, 88))
	seedPerformanceCheck(t, c, okCheck(site.ID, "desktop", base, 95))
	errRow := seedPerformanceCheck(t, c, errCheck(site.ID, "mobile", base.Add(24*time.Hour), "chrome timeout"))

	attempts, err := c.GetLatestPerformanceAttempts(ctx, site.ID)
	if err != nil {
		t.Fatalf("GetLatestPerformanceAttempts: %v", err)
	}
	if len(attempts) != 2 {
		t.Fatalf("got %d attempts, want one per strategy", len(attempts))
	}

	var mobile *PerformanceAttempt
	for _, a := range attempts {
		if a.Strategy == "mobile" {
			mobile = a
		}
	}
	if mobile == nil {
		t.Fatal("no mobile attempt returned")
	}
	if mobile.Status != PerformanceStatusError {
		t.Errorf("mobile attempt status = %q, want %q — the newest attempt IS the failure", mobile.Status, PerformanceStatusError)
	}
	if mobile.Error == nil || *mobile.Error != "chrome timeout" {
		t.Errorf("mobile attempt error = %v, want the stored cause", mobile.Error)
	}
	if mobile.ID != errRow.ID {
		t.Errorf("mobile attempt id = %q, want the error row %q", mobile.ID, errRow.ID)
	}
	if mobile.ID == okRow.ID {
		t.Error("the attempt is the last SUCCESS, not the last attempt")
	}
}

// TestPerformanceHistoryExcludesErrorRows: an error row carries NULL scores, and a
// NULL in the series is either a gap the chart cannot express or a zero it must
// not invent.
func TestPerformanceHistoryExcludesErrorRows(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	ctx := context.Background()
	base := time.Now().UTC().Add(-48 * time.Hour)

	seedPerformanceCheck(t, c, okCheck(site.ID, "mobile", base, 71))
	seedPerformanceCheck(t, c, errCheck(site.ID, "mobile", base.Add(12*time.Hour), "dns failure"))
	seedPerformanceCheck(t, c, okCheck(site.ID, "mobile", base.Add(24*time.Hour), 79))

	history, err := c.GetPerformanceHistory(ctx, site.ID, "mobile", 7)
	if err != nil {
		t.Fatalf("GetPerformanceHistory: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("got %d history rows, want 2 ok rows with the error row excluded", len(history))
	}
	for _, h := range history {
		if h.Status != PerformanceStatusOK {
			t.Errorf("history contains a %q row", h.Status)
		}
		if h.PerformanceScore == nil {
			t.Error("history row has a NULL performance score — it would plot as a gap or a fabricated zero")
		}
	}
	// Provenance must reach the chart: the boundary annotation is drawn off it.
	if history[0].Source == "" {
		t.Error("history omits source — the trend chart cannot draw the provenance boundary")
	}
	if history[0].LighthouseVersion == nil {
		t.Error("history omits lighthouse_version")
	}
	if history[0].Runs == nil {
		t.Error("history omits runs — the 'median of N' chip has nothing to read")
	}
}

// TestPerformanceErrorRowRejectsMeasuredData proves the database refuses the F7
// shape at the storage layer, not merely by convention in Go. A failed check
// that carries a score is a fabricated measurement.
func TestPerformanceErrorRowRejectsMeasuredData(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	ctx := context.Background()
	at := time.Now().UTC()

	// Positive control FIRST: without it, "the insert failed" also passes when
	// the whole path is broken.
	if err := c.InsertPerformanceCheck(ctx, errCheck(site.ID, "mobile", at, "chrome timeout")); err != nil {
		t.Fatalf("a well-formed error row must insert: %v", err)
	}

	bad := errCheck(site.ID, "desktop", at, "chrome timeout")
	zero := float32(0)
	bad.PerformanceScore = &zero
	if err := c.InsertPerformanceCheck(ctx, bad); err == nil {
		t.Error("an error row carrying performance_score=0 was accepted; the F7 guard is not enforced")
	}

	bad2 := errCheck(site.ID, "desktop", at, "chrome timeout")
	bad2.Audits = json.RawMessage(`[]`)
	if err := c.InsertPerformanceCheck(ctx, bad2); err == nil {
		t.Error("an error row carrying audits was accepted")
	}

	// An error row with no cause is unrenderable.
	noCause := errCheck(site.ID, "desktop", at, "chrome timeout")
	noCause.Error = nil
	if err := c.InsertPerformanceCheck(ctx, noCause); err == nil {
		t.Error("an error row with no error message was accepted")
	}
}

// TestPerformanceClearOlderImageryKeepsOnlyTheNewest pins the blob diet (D3). The
// scoping assertions matter as much as the clearing one: this UPDATE runs on
// every check, and an over-broad WHERE would silently strip another strategy's
// or another customer's imagery.
func TestPerformanceClearOlderImageryKeepsOnlyTheNewest(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	other := seedSite(t, c, org)
	ctx := context.Background()
	base := time.Now().UTC().Add(-48 * time.Hour)

	withImagery := func(ch *PerformanceCheck) *PerformanceCheck {
		s := "data:image/jpeg;base64,AAAA"
		ch.Screenshot = &s
		ch.Filmstrip = json.RawMessage(`[{"timing":100,"data":"x"}]`)
		return ch
	}

	// A row may carry only ONE of the two — RunAndStore sets screenshot and
	// filmstrip independently, so a check where Lighthouse produced
	// final-screenshot but no screenshot-thumbnails is ordinary. Both of these
	// must still be cleared, which is what makes the WHERE clause's OR an OR:
	// under AND they would keep their imagery forever and the blob diet would
	// quietly not apply to them. Mutation-proven — with every fixture carrying
	// both, OR -> AND left this test green.
	shotOnly := okCheck(site.ID, "mobile", base.Add(time.Hour), 71)
	s := "data:image/jpeg;base64,SHOT"
	shotOnly.Screenshot = &s
	filmOnly := okCheck(site.ID, "mobile", base.Add(2*time.Hour), 72)
	filmOnly.Filmstrip = json.RawMessage(`[{"timing":100,"data":"y"}]`)
	old := seedPerformanceCheck(t, c, withImagery(okCheck(site.ID, "mobile", base, 70)))
	oldShotOnly := seedPerformanceCheck(t, c, shotOnly)
	oldFilmOnly := seedPerformanceCheck(t, c, filmOnly)
	newest := seedPerformanceCheck(t, c, withImagery(okCheck(site.ID, "mobile", base.Add(24*time.Hour), 80)))
	otherStrategy := seedPerformanceCheck(t, c, withImagery(okCheck(site.ID, "desktop", base, 90)))
	otherSite := seedPerformanceCheck(t, c, withImagery(okCheck(other.ID, "mobile", base, 60)))

	cleared, err := c.ClearOlderPerformanceImagery(ctx, site.ID, "mobile", newest.ID)
	if err != nil {
		t.Fatalf("ClearOlderPerformanceImagery: %v", err)
	}
	if cleared != 3 {
		t.Errorf("cleared %d rows, want 3 (the older mobile checks, including the two carrying only one of the blobs)", cleared)
	}

	hasImagery := func(id string) bool {
		t.Helper()
		row, err := c.GetPerformanceCheckByID(ctx, id)
		if err != nil || row == nil {
			t.Fatalf("re-read %s: %v", id, err)
		}
		return row.Screenshot != nil || len(row.Filmstrip) > 0
	}

	if hasImagery(old.ID) {
		t.Error("the older mobile check kept its imagery — the blob diet did not run")
	}
	// The one-blob rows are what pin the OR. Under AND neither is matched by the
	// WHERE clause and both keep their imagery for good.
	if hasImagery(oldShotOnly.ID) {
		t.Error("an older check carrying ONLY a screenshot kept it — the WHERE clause requires BOTH blobs to be present")
	}
	if hasImagery(oldFilmOnly.ID) {
		t.Error("an older check carrying ONLY a filmstrip kept it — the WHERE clause requires BOTH blobs to be present")
	}
	if !hasImagery(newest.ID) {
		t.Error("the newest mobile check LOST its imagery — the page has nothing to render")
	}
	if !hasImagery(otherStrategy.ID) {
		t.Error("the desktop check lost its imagery — the WHERE is not strategy-scoped")
	}
	if !hasImagery(otherSite.ID) {
		t.Error("ANOTHER SITE lost its imagery — the WHERE is not site-scoped")
	}
}

// TestPerformanceClearOlderImageryIsCheapToRepeat pins the `IS NOT NULL` guard in
// the imagery UPDATE's WHERE clause.
//
// This statement runs on EVERY check, forever. The first call for a site is a
// one-shot backfill of its whole history — a bulk TOAST rewrite that cannot make
// partial progress, because Postgres rolls a cancelled statement back whole.
// Every call after that must match almost nothing. Without the guard the same
// UPDATE rewrites every historical row on every check, producing a dead tuple
// per row per day for no change at all, and keeping the backfill's cost as a
// permanent daily tax.
//
// Asserting "the imagery is gone" cannot see this: it is true either way. Only
// the ROW COUNT distinguishes "cleared what needed clearing" from "rewrote the
// whole table again".
func TestPerformanceClearOlderImageryIsCheapToRepeat(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	ctx := context.Background()
	base := time.Now().UTC().Add(-96 * time.Hour)

	withImagery := func(ch *PerformanceCheck) *PerformanceCheck {
		s := "data:image/jpeg;base64,AAAA"
		ch.Screenshot = &s
		ch.Filmstrip = json.RawMessage(`[{"timing":100,"data":"x"}]`)
		return ch
	}

	// Three historical rows carrying imagery, plus the newest one to keep.
	for i := 0; i < 3; i++ {
		seedPerformanceCheck(t, c, withImagery(okCheck(site.ID, "mobile", base.Add(time.Duration(i)*time.Hour), 70)))
	}
	newest := seedPerformanceCheck(t, c, withImagery(okCheck(site.ID, "mobile", base.Add(48*time.Hour), 80)))

	first, err := c.ClearOlderPerformanceImagery(ctx, site.ID, "mobile", newest.ID)
	if err != nil {
		t.Fatalf("first ClearOlderPerformanceImagery: %v", err)
	}
	if first != 3 {
		t.Fatalf("first call cleared %d rows, want 3 — the backfill did not do its work", first)
	}

	// The second call is the every-subsequent-check case. There is nothing left
	// to clear, so it must touch NOTHING.
	second, err := c.ClearOlderPerformanceImagery(ctx, site.ID, "mobile", newest.ID)
	if err != nil {
		t.Fatalf("second ClearOlderPerformanceImagery: %v", err)
	}
	if second != 0 {
		t.Errorf("second call rewrote %d already-cleared rows; the IS NOT NULL guard is gone and every check now rewrites the whole history", second)
	}

	// Positive control: the row we kept still has its imagery, so "0 rows" above
	// means "nothing needed clearing" rather than "everything was already wiped".
	kept, err := c.GetPerformanceCheckByID(ctx, newest.ID)
	if err != nil || kept == nil {
		t.Fatalf("re-read newest: %v", err)
	}
	if kept.Screenshot == nil || len(kept.Filmstrip) == 0 {
		t.Error("the newest check lost its imagery — the page has nothing to render")
	}
}

// TestPerformanceRecentScoresAreNewestFirstAndOKOnly: the alert median reads this,
// and a window silently padded with error rows' NULLs would shift it.
func TestPerformanceRecentScoresAreNewestFirstAndOKOnly(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	ctx := context.Background()
	base := time.Now().UTC().Add(-96 * time.Hour)

	for i, score := range []float32{40, 50, 60} {
		seedPerformanceCheck(t, c, okCheck(site.ID, "mobile", base.Add(time.Duration(i)*24*time.Hour), score))
	}
	seedPerformanceCheck(t, c, errCheck(site.ID, "mobile", base.Add(72*time.Hour), "boom"))
	seedPerformanceCheck(t, c, okCheck(site.ID, "desktop", base.Add(96*time.Hour), 99))

	ver := "13.4.1"
	rows, err := c.GetRecentPerformanceScores(ctx, site.ID, "mobile", PerformanceSourceLighthouse, &ver, 8)
	if err != nil {
		t.Fatalf("GetRecentPerformanceScores: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want the 3 ok mobile checks (error row and desktop excluded)", len(rows))
	}
	want := []float32{60, 50, 40} // newest first
	for i, w := range want {
		if rows[i].PerformanceScore == nil || *rows[i].PerformanceScore != w {
			t.Errorf("rows[%d] = %v, want %v (newest first)", i, rows[i].PerformanceScore, w)
		}
	}
}

// TestPerformanceRecentScoresStayOnOneEngine: the alert median must never span an
// engine change. 21-11-2026 the runner moved from Lighthouse 13.4.1 to 13.6.0, which
// re-prices an unchanged page by up to 40 points; a window mixing the two would send
// "fell" or "recovered" emails about the instrument, not the site.
func TestPerformanceRecentScoresStayOnOneEngine(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	ctx := context.Background()
	base := time.Now().UTC().Add(-240 * time.Hour)

	// Five checks on the old engine, then two on the new one, newest last.
	for i, score := range []float32{30, 31, 29, 30, 32} {
		seedPerformanceCheck(t, c, okCheck(site.ID, "mobile", base.Add(time.Duration(i)*24*time.Hour), score))
	}
	newer := "13.6.0"
	for i, score := range []float32{70, 72} {
		ch := okCheck(site.ID, "mobile", base.Add(time.Duration(5+i)*24*time.Hour), score)
		ch.LighthouseVersion = &newer
		seedPerformanceCheck(t, c, ch)
	}
	// A pre-cutover PSI row: no version, other source. Never comparable with either engine.
	legacy := okCheck(site.ID, "mobile", base.Add(-24*time.Hour), 90)
	legacy.Source, legacy.LighthouseVersion, legacy.Runs = PerformanceSourcePSI, nil, nil
	seedPerformanceCheck(t, c, legacy)

	rows, err := c.GetRecentPerformanceScores(ctx, site.ID, "mobile", PerformanceSourceLighthouse, &newer, 8)
	if err != nil {
		t.Fatalf("GetRecentPerformanceScores(13.6.0): %v", err)
	}
	if len(rows) != 2 || *rows[0].PerformanceScore != 72 || *rows[1].PerformanceScore != 70 {
		t.Fatalf("new engine: got %d rows %v, want only its own two checks [72 70] — an old-engine row leaked into the median", len(rows), scoresOf(rows))
	}

	older := "13.4.1"
	rows, err = c.GetRecentPerformanceScores(ctx, site.ID, "mobile", PerformanceSourceLighthouse, &older, 8)
	if err != nil {
		t.Fatalf("GetRecentPerformanceScores(13.4.1): %v", err)
	}
	if len(rows) != 5 {
		t.Fatalf("old engine: got %d rows %v, want its five checks (control: the filter keeps a whole engine)", len(rows), scoresOf(rows))
	}

	rows, err = c.GetRecentPerformanceScores(ctx, site.ID, "mobile", PerformanceSourcePSI, nil, 8)
	if err != nil {
		t.Fatalf("GetRecentPerformanceScores(psi): %v", err)
	}
	if len(rows) != 1 || *rows[0].PerformanceScore != 90 {
		t.Fatalf("psi: got %d rows %v, want the one versionless PSI row", len(rows), scoresOf(rows))
	}
}

func scoresOf(rows []PerformanceScores) []float32 {
	out := make([]float32, 0, len(rows))
	for _, r := range rows {
		if r.PerformanceScore != nil {
			out = append(out, *r.PerformanceScore)
		}
	}
	return out
}

// TestPerformanceUpsertConfigHasNoURL pins the D5 code half. The COLUMN still
// exists until migration 140, so this asserts behaviour rather than schema:
// enabling a site must work without ever naming url, and must not disturb it.
func TestPerformanceUpsertConfigHasNoURL(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = c.getDB().Exec(`DELETE FROM performance_config WHERE site_id = $1`, site.ID)
	})

	cfg, err := c.UpsertPerformanceConfig(ctx, site.ID, true, "daily")
	if err != nil {
		t.Fatalf("UpsertPerformanceConfig: %v", err)
	}
	if !cfg.Enabled || cfg.Frequency != "daily" {
		t.Fatalf("upsert returned enabled=%v frequency=%q", cfg.Enabled, cfg.Frequency)
	}
	// Enabling schedules the first check immediately.
	if cfg.NextCheckAt == nil {
		t.Error("next_check_at is nil after enabling; the first check would never run")
	}

	got, err := c.GetPerformanceConfig(ctx, site.ID)
	if err != nil || got == nil {
		t.Fatalf("GetPerformanceConfig: %v", err)
	}
	if got.Frequency != "daily" {
		t.Errorf("frequency = %q, want daily", got.Frequency)
	}

	// Re-upserting an already-enabled site must not reset its schedule — that
	// was the disable/enable double-check of audit finding F8.
	again, err := c.UpsertPerformanceConfig(ctx, site.ID, true, "weekly")
	if err != nil {
		t.Fatalf("second UpsertPerformanceConfig: %v", err)
	}
	if again.NextCheckAt == nil || !again.NextCheckAt.Equal(*cfg.NextCheckAt) {
		t.Errorf("next_check_at moved on a no-op re-enable: %v -> %v", cfg.NextCheckAt, again.NextCheckAt)
	}
}

// TestPerformanceLegacyRowsReadAsPSI: every row written before migration 139 must
// read source='psi', status='ok', NULL version and NULL runs. This is also the
// rollout-safety proof — the OLD pod's INSERT names none of those columns and
// keeps serving while the new pod migrates.
func TestPerformanceLegacyRowsReadAsPSI(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	ctx := context.Background()

	var id string
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO performance_checks (site_id, strategy, performance_score, audits, triggered_by, checked_at)
		VALUES ($1, 'mobile', 88, '[]'::jsonb, 'scheduled', NOW())
		RETURNING id`, site.ID).Scan(&id)
	if err != nil {
		t.Fatalf("a pre-139-shaped insert must still succeed during a rollout: %v", err)
	}

	got, err := c.GetPerformanceCheckByID(ctx, id)
	if err != nil || got == nil {
		t.Fatalf("GetPerformanceCheckByID: %v", err)
	}
	if got.Source != PerformanceSourcePSI {
		t.Errorf("source = %q, want %q — historical rows really were PSI", got.Source, PerformanceSourcePSI)
	}
	if got.Status != PerformanceStatusOK {
		t.Errorf("status = %q, want %q", got.Status, PerformanceStatusOK)
	}
	if got.LighthouseVersion != nil {
		t.Errorf("lighthouse_version = %v, want nil — unknown is the honest value, not a guess", *got.LighthouseVersion)
	}
	if got.Runs != nil {
		t.Errorf("runs = %v, want nil — a pre-rebuild row was a single run of unknown provenance", *got.Runs)
	}
}

// TestPerformanceRenameKeepsTheOldTableNamesWritable is the guard for migration
// 140's compatibility half.
//
// The tables were renamed pagespeed_* -> performance_* and the old names survive
// as views. That matters because migrations run in the NEW pod's initContainer
// while the OLD pod is still serving (RollingUpdate, maxUnavailable 0) — the
// same constraint migration 139 was written around. A bare rename would 500
// every read and write the old pod makes for the length of the rollout.
//
// A single-table `SELECT *` view is auto-updatable in Postgres, so this SHOULD
// work — but "should" is what this test exists to replace. It writes through the
// OLD name and reads back through the NEW one, which is precisely the
// old-pod-writes / new-pod-reads interleaving a rollout produces.
func TestPerformanceRenameKeepsTheOldTableNamesWritable(t *testing.T) {
	c := testDB(t)
	org := seedOrg(t, c)
	site := seedSite(t, c, org)
	ctx := context.Background()

	// Write through the OLD name, exactly as a pod running pre-rename code does,
	// and let the base table's DEFAULTS apply — a view that dropped them would
	// give this row source='' instead of 'psi'.
	var id string
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO pagespeed_checks (site_id, strategy, performance_score, audits, triggered_by, checked_at)
		VALUES ($1, 'mobile', 77, '[]'::jsonb, 'scheduled', NOW())
		RETURNING id`, site.ID).Scan(&id)
	if err != nil {
		t.Fatalf("INSERT through the compatibility view failed — the old pod cannot store a check during a rollout: %v", err)
	}

	// Read it back through the NEW name: same physical row, not a copy.
	var strategy, source, status string
	var score *float32
	err = c.getDB().QueryRowContext(ctx, `
		SELECT strategy, source, status, performance_score FROM performance_checks WHERE id = $1`, id).
		Scan(&strategy, &source, &status, &score)
	if err != nil {
		t.Fatalf("a row written through the old name is not visible under the new one: %v", err)
	}
	if strategy != "mobile" || score == nil || *score != 77 {
		t.Errorf("row came back as strategy=%q score=%v; the view is not writing to the base table", strategy, score)
	}
	// The base table's defaults have to reach a write made through the view, or
	// the old pod's inserts land with an empty provenance.
	if source != PerformanceSourcePSI || status != PerformanceStatusOK {
		t.Errorf("defaults did not apply through the view: source=%q status=%q", source, status)
	}

	// And the config table's view too — the old pod upserts through it on every
	// enable/disable.
	var enabled bool
	_, err = c.getDB().ExecContext(ctx, `
		INSERT INTO pagespeed_config (site_id, enabled, frequency) VALUES ($1, true, 'daily')
		ON CONFLICT (site_id) DO UPDATE SET enabled = true`, site.ID)
	if err != nil {
		t.Fatalf("UPSERT through the config compatibility view failed: %v", err)
	}
	if err := c.getDB().QueryRowContext(ctx,
		`SELECT enabled FROM performance_config WHERE site_id = $1`, site.ID).Scan(&enabled); err != nil {
		t.Fatalf("config written through the old name is not visible under the new one: %v", err)
	}
	if !enabled {
		t.Error("the upsert did not reach the base table")
	}
	t.Cleanup(func() { _, _ = c.getDB().Exec(`DELETE FROM performance_config WHERE site_id = $1`, site.ID) })
}

// GetLatestPagePreview's tests moved to captures_test.go when migration 149
// made site_captures the capture's home (the read no longer touches
// performance_checks): TestGetLatestPagePreviewPrefersDesktop pins the
// strategy preference, TestSiteCaptureFailureWithoutImageIsHonestError pins
// nil-nil absence, TestSiteCaptureFailureKeepsLastGoodImage pins that error
// attempts never surface a broken preview.
