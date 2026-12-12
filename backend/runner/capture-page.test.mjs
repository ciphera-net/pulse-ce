import test from 'node:test'
import assert from 'node:assert/strict'
import {
  paintGap,
  gradeExpression,
  GRADE_BAND_PX,
  INK_EXPECTED,
  INK_PAINTED,
  NEUTRALISE_CONTENT_VISIBILITY,
  DOM_INK_BY_BAND,
} from './capture-page.mjs'

// paintGap is the whole decision, and it is pure — so it is the part worth
// pinning here. The browser-side halves are exercised by the fixtures under
// the capture harness; what cannot be got wrong silently is the arithmetic.

const painted = 40 // comfortably above INK_PAINTED
const blank = 1 // comfortably below it
const ink = 100 // comfortably above INK_EXPECTED

test('a band that expects ink and painted none is a gap', () => {
  const r = paintGap({ 0: ink, 1: ink, 2: ink }, [painted, blank, painted])
  assert.equal(r.bandsExpectingInk, 3)
  assert.equal(r.paintGapBands, 1)
  assert.equal(r.paintGapPx, GRADE_BAND_PX)
  assert.equal(r.firstGapPx, GRADE_BAND_PX)
})

test('a band with no DOM content is never a gap, however blank it is', () => {
  // This is the entire reason the metric reads the DOM. A 4000px vertical
  // gradient and a minimalist page full of whitespace both land here; the
  // row-wise blankness metric this replaced called the gradient 100% broken.
  const r = paintGap({}, [blank, blank, blank, blank, blank])
  assert.equal(r.bandsExpectingInk, 0)
  assert.equal(r.paintGapBands, 0)
  assert.equal(r.gapShare, 0)
})

test('longestGapPx measures the CONTIGUOUS run, not the total', () => {
  // Scattered gaps and one solid hole can carry the same total. Only the run
  // says "a whole region of the page is missing", which is what the customer
  // sees as a grey sheet.
  const domInk = Object.fromEntries(Array.from({ length: 8 }, (_, i) => [i, ink]))
  const scattered = paintGap(domInk, [blank, painted, blank, painted, blank, painted, blank, painted])
  const solid = paintGap(domInk, [painted, painted, blank, blank, blank, blank, painted, painted])
  assert.equal(scattered.paintGapBands, 4)
  assert.equal(solid.paintGapBands, 4)
  assert.equal(scattered.longestGapPx, GRADE_BAND_PX)
  assert.equal(solid.longestGapPx, 4 * GRADE_BAND_PX)
})

test('gapShare is a share of the bands that EXPECTED ink, not of the page', () => {
  // A long page whose content sits in a short stretch must not have its
  // failure diluted by the whitespace around it.
  const r = paintGap({ 10: ink, 11: ink }, Array.from({ length: 40 }, (_, i) => (i === 10 || i === 11 ? blank : painted)))
  assert.equal(r.bands, 40)
  assert.equal(r.bandsExpectingInk, 2)
  assert.equal(r.paintGapBands, 2)
  assert.equal(r.gapShare, 1)
})

test('the ink thresholds are the boundary they claim, in both directions', () => {
  // AT the bar and one step either side — a test only at the bar passes for a
  // function that classifies everything the same way.
  assert.equal(paintGap({ 0: INK_EXPECTED }, [blank]).paintGapBands, 1, 'ink exactly at the bar is expected')
  assert.equal(paintGap({ 0: INK_EXPECTED - 1 }, [blank]).paintGapBands, 0, 'ink just under the bar is not expected')
  assert.equal(paintGap({ 0: ink }, [INK_PAINTED]).paintGapBands, 0, 'paint exactly at the bar counts as painted')
  assert.equal(paintGap({ 0: ink }, [INK_PAINTED - 1]).paintGapBands, 1, 'paint just under the bar counts as blank')
})

test('an empty grade yields no verdict rather than a false clean bill', () => {
  const r = paintGap({ 0: ink }, [])
  assert.equal(r.bands, 0)
  assert.equal(r.bandsExpectingInk, 0)
  assert.equal(r.gapShare, 0)
})

test('the page-side expressions are syntactically valid JavaScript', () => {
  // They are strings shipped to Runtime.evaluate, so a typo in one is invisible
  // until it silently returns the fallback in production and the guard goes
  // blind. Parsing them here is the cheapest possible pin.
  for (const [name, src] of [
    ['NEUTRALISE_CONTENT_VISIBILITY', NEUTRALISE_CONTENT_VISIBILITY],
    ['DOM_INK_BY_BAND', DOM_INK_BY_BAND],
    ['gradeExpression', gradeExpression('data:image/webp;base64,AAAA')],
  ]) {
    assert.doesNotThrow(() => new Function(`return (${src})`), `${name} must parse`)
  }
})

test('the DOM census reports whether it RAN, separately from what it found', () => {
  // 🔴 The bug this pins: the census used to return a bare band map, the caller
  // fell back to {} when it threw, paintGap then reported zero ink-expecting
  // bands, and the capture was accepted graded-and-clean. "The census failed"
  // and "this page has no content" must never decode to the same value.
  const src = DOM_INK_BY_BAND
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/^\s*\/\/.*$/gm, '')
  assert.match(src, /return\s*\{\s*ok:\s*true/, 'the census must return an ok flag, not a bare map')
  assert.match(src, /frames/, 'the census must report unreachable frames rather than treating them as absent')
  assert.doesNotMatch(src, /return\s+bands\s*$/m, 'returning the bare map is the shape that caused the silent accept')
})

test('paintGap on an empty band map still reports honestly', () => {
  // paintGap itself has no way to know whether {} means "empty page" or "census
  // failed" — which is exactly why the ok flag lives upstream of it. This pins
  // that paintGap does not invent a verdict either way.
  const r = paintGap({}, [1, 1, 1, 1, 1])
  assert.equal(r.bandsExpectingInk, 0)
  assert.equal(r.paintGapBands, 0)
})

test('gradeExpression scales its band height by the device scale factor', () => {
  // The census bands in CSS pixels; the image is in device pixels. On the mobile
  // preset (1.75) an unscaled comparison addresses different parts of the page
  // on each side — measured: 27 pixel bands against 16 DOM bands.
  assert.match(gradeExpression('data:x', 200, 1), /Math\.round\(200 \* 1\)/)
  assert.match(gradeExpression('data:x', 200, 1.75), /Math\.round\(200 \* 1\.75\)/)
})

test('gradeExpression embeds the data URL as a JSON string literal', () => {
  // The capture is interpolated into source that runs in a page. It is our own
  // base64, but building page source by concatenation is exactly how an
  // injection gets in later, so the quoting is pinned.
  const src = gradeExpression('data:image/webp;base64,AA"BB')
  assert.match(src, /"data:image\/webp;base64,AA\\"BB"/)
})
