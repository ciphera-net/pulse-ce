// Page-side logic for the capture path, kept OUT of server.mjs so the parts
// that are pure JavaScript can be unit-tested without launching a browser.
//
// Two jobs live here, and they are deliberately independent:
//
//   1. NEUTRALISE — undo the one CSS mechanism we know defeats a
//      capture-from-the-top strategy (content-visibility: auto).
//   2. GRADE — measure whether the capture actually painted what the DOM says
//      is on the page, WITHOUT knowing anything about why it might not have.
//
// (2) is the durable half. (1) fixes the mechanism we found on 04-09-2026;
// (2) is what tells us about the fourth one nobody has met yet. See the
// long note in server.mjs above runCdpCapture.

// --- 1. neutralise ---------------------------------------------------------

// 🔴 TARGETED ON PURPOSE — do NOT "simplify" this into a stylesheet.
//
// The obvious version is one CSS rule:
//     *{content-visibility:visible !important}
// It fixes the same pages and it is WRONG. `content-visibility: hidden` is how
// real sites hide inactive tab panels, accordion bodies and off-canvas menus,
// and `!important` on a universal selector overrides that too — so the capture
// paints content the visitor never saw. Measured 04-09-2026 on a fixture with a
// content-visibility:hidden panel: the blanket rule painted its text, this
// function did not, and the two produced otherwise identical captures
// (1,119,070 vs 1,125,852 bytes — the difference IS the leak).
//
// Reading the COMPUTED value and touching only 'auto' is what keeps the capture
// an honest picture of the page.
export const NEUTRALISE_CONTENT_VISIBILITY = `(() => {
  let n = 0
  // querySelectorAll('*') does not descend into shadow roots, and a component
  // library is exactly the kind of place a performance hint gets applied once
  // and inherited by every consumer. OPEN roots only — a closed root is
  // unreachable from any script, and the grade below is what covers it.
  const walk = (root) => {
    for (const el of root.querySelectorAll('*')) {
      if (getComputedStyle(el).contentVisibility === 'auto') {
        el.style.setProperty('content-visibility', 'visible', 'important')
        // 🔴 RESTORE THE CONTAINMENT 'auto' IMPLIED, OR THE FIX MOVES CONTENT.
        // content-visibility:auto is not only a render-skip hint: it turns on
        // layout, style and paint containment at all times (plus size
        // containment while skipped). Overriding to 'visible' strips all three,
        // and layout containment is what makes the element a containing block
        // for absolutely and fixed positioned descendants.
        //
        // Measured on a fixture whose section is NOT position:relative — the
        // ordinary case — with the override alone: an absolutely positioned
        // child moved y=300 -> y=0, a fixed child moved y=300 -> y=0, and a
        // child overflowing the section moved y=860 -> y=560. A sticky CTA or
        // cookie banner inside such a section gets replanted at the top of the
        // stored capture: a NEW way for the picture to be a lie, created by the
        // fix for the last one.
        //
        // 🔴 AND THE GRADE CANNOT SEE IT. The DOM census runs AFTER this walk,
        // so it describes the MUTATED page: content moved to y=0 is expected at
        // y=0 and painted at y=0, gapShare 0, accept. There is no
        // un-neutralised reference render anywhere in the capture path. The
        // grade only ever detects paint MISSING relative to the mutated DOM, so
        // it is structurally blind to distortion the mutation itself introduces.
        // That is why this line is not optional.
        //
        // 'layout style paint' is exactly what auto implies unconditionally,
        // minus the size containment we actually want gone. Measured to restore
        // all three positions exactly (300, 300, 860). Chrome does not expose
        // the implied containment through getComputedStyle().contain — it reads
        // 'none' before and after — so it cannot be read back and preserved; it
        // has to be written.
        el.style.setProperty('contain', 'layout style paint', 'important')
        n++
      }
      if (el.shadowRoot) walk(el.shadowRoot)
    }
  }
  walk(document)
  return n
})()`

// --- 2. grade --------------------------------------------------------------

// Band height in CSS pixels. 200px is small enough to localise a gap and large
// enough that one missing line of text does not register as one.
export const GRADE_BAND_PX = 200

// What the DOM says should have painted, per band.
//
// The trick is LAYOUT LEAVES. An element whose contents were never laid out —
// which is exactly what content-visibility, and any future mechanism like it,
// produces — still has a box of its own (contain-intrinsic-size preserves it),
// but every child collapses to 0x0. So we attribute a subtree's ink to the
// shallowest element that still has a box. A healthy page attributes at the
// text/image leaves; a skipped section attributes at the section. Either way the
// band's expectation is "content lives here", which is all we need.
//
// Measured on one site: a skipped section reported height 760,
// childrenWithBoxes 2 of 4 (PICTURE and DIV at 0x0), and textContent still
// readable. That is the signal.
// 🔴 RETURNS {ok, bands, frames}, NEVER A BARE MAP. An empty map is a real and
// common answer ("this band holds nothing"), so a census that FAILED and a page
// that is genuinely empty must not decode to the same thing. They did in the
// first version of this file: the caller fell back to {}, paintGap then reported
// zero ink-expecting bands, gapShare 0, and the capture was accepted as clean
// with graded:true. A grader that reports a clean bill of health when it did not
// run is the exact failure this whole change exists to stop.
export const DOM_INK_BY_BAND = `(() => {
  const BAND = ${GRADE_BAND_PX}
  const bands = {}
  // Runtime.evaluate reaches the MAIN frame only. Content inside an iframe is
  // neither censused nor neutralised, so it is counted and reported rather than
  // silently treated as absent.
  let frames = 0
  try { frames = window.frames.length } catch { frames = -1 }
  // Ink the author deliberately hid. Counted, not silently subtracted, so
  // "this page hides 900px on purpose" is a fact on the row.
  let hiddenInk = 0
  const add = (top, h, ink) => {
    if (ink <= 0 || h <= 0) return
    const a = Math.floor(top / BAND)
    const b = Math.floor((top + h - 1) / BAND)
    const per = ink / (b - a + 1)
    for (let i = a; i <= b; i++) bands[i] = (bands[i] || 0) + per
  }
  const addUndivided = (top, h, ink) => {
    if (ink <= 0 || h <= 0) return
    const a = Math.floor(top / BAND)
    const b = Math.floor((top + h - 1) / BAND)
    for (let i = a; i <= b; i++) bands[i] = (bands[i] || 0) + ink
  }
  for (const el of document.querySelectorAll('body *')) {
    const r = el.getBoundingClientRect()
    if (r.height <= 0 || r.width <= 0) continue
    // 🔴 CONTENT THE AUTHOR HID IS NOT CONTENT THAT FAILED TO PAINT, and this
    // census used to conflate them. A closed accordion panel styled
    // 'content-visibility: hidden; contain-intrinsic-size: auto 900px' — the
    // recommended pairing, and the very pattern the neutraliser above is
    // careful NOT to override — has a BOX (from contain-intrinsic-size), has no
    // boxed children (its contents are skipped), and still answers
    // 'textContent'. So it looked exactly like a render-skipped section: a
    // layout leaf full of ink over 900px of correctly-blank pixels.
    //
    // Measured on a support-page fixture: gapShare 0.727 on a page whose
    // capture is perfect. That is a PERMANENT rejection — the site would retry
    // every 6h forever, freeze its last good image, and show the customer
    // nothing wrong. A false refusal is worse than the blank capture it
    // replaces, because the blank capture was at least visible enough that
    // somebody complained.
    //
    // 'visibility' and 'content-visibility: hidden' are STABLE states: hidden
    // to the visitor and to the capture alike, whatever the scroll position.
    // Opacity is deliberately NOT in this list — a scroll-reveal holds content
    // at opacity 0 and IS the hazard we exist to catch (the reveal-and-rehide
    // fixture scores 0.704 on exactly that).
    const cs = getComputedStyle(el)
    if (cs.visibility !== 'visible' || cs.contentVisibility === 'hidden') {
      hiddenInk += (el.textContent || '').trim().length
      continue
    }
    let childHasBox = false
    for (const k of el.children) {
      const kr = k.getBoundingClientRect()
      if (kr.height > 0 && kr.width > 0) { childHasBox = true; break }
    }
    if (childHasBox) continue
    const text = (el.textContent || '').trim().length
    const media = el.querySelectorAll('img,svg,video,canvas,picture').length
    const bg = cs.backgroundImage !== 'none' ? 1 : 0
    // Text spreads across the bands it occupies; a paragraph is that long.
    add(r.top + scrollY, r.height, text)
    // 🔴 MEDIA IS NOT DILUTED, and that is the difference between judging a page
    // and being blind to it. A 5000px full-bleed image is ONE thing that either
    // painted or did not, so dividing its weight across 25 bands gave each band
    // 40/25 = 1.6 against a floor of 25 — and the census reported ZERO
    // ink-expecting bands for a page that is entirely image. Image-led and
    // tall-section pages, which is much of the modern web, were structurally
    // unjudgeable. Every band a media element covers expects it.
    addUndivided(r.top + scrollY, r.height, media * 40 + bg * 20)
  }
  return { ok: true, bands, frames, hiddenInk }
})()`

// What actually painted, per band.
//
// 🔴 Run this on about:blank, NEVER on the captured page. A customer site's CSP
// can forbid a data: URL in img-src, which would make grading fail on exactly
// the security-conscious sites we most want to measure.
//
// The image is drawn 32px wide: horizontal detail is irrelevant to "did
// anything paint here", and it collapses a 1350x16000 readback to 512k pixels.
//
// ⚠️ DO NOT swap the decode for createImageBitmap(blob, {resizeWidth, resizeHeight}).
// It looks like the obvious optimisation — it would avoid materialising the
// full-resolution bitmap (1350x16000 RGBA is ~86MB) — but its resampling differs
// from drawImage's and it MOVES THE NUMBERS: measured band ranges shifted by up
// to 5 against an INK_PAINTED threshold of 6, i.e. enough to flip a verdict, for
// no measurable speed gain (67ms vs 64ms). The memory is already bounded: the
// captured page is navigated away BEFORE this runs, so the render bitmap is
// released first, and CAPTURE_MAX_HEIGHT caps the peak inside a 2Gi pod.
// The per-band figure is the RANGE (max-min) over the whole 2D block, not per
// row — a vertical gradient reads as flat row-by-row, and a 4000px gradient
// page is a legitimate design, not a broken capture (measured: the row-wise
// metric called it 100% blank).
// 🔴 deviceScaleFactor IS NOT OPTIONAL. The DOM census bands in CSS pixels and
// the image is in DEVICE pixels, so on any scale factor other than 1 the two
// sides of the comparison address different parts of the page. Measured on the
// mobile preset (412x823 @ 1.75): a 412x3045 CSS clip produced a 721x5329 image
// — 27 pixel bands against 16 DOM bands, and paintGap would have compared
// document y=200b against y=200b/1.75 in both directions. The sweep only ever
// asks for 'desktop' today, which is the only reason this was not live; nothing
// asserted it, so the band height is scaled here instead.
export function gradeExpression(dataUrl, band = GRADE_BAND_PX, deviceScaleFactor = 1) {
  return `(async () => {
    const img = new Image()
    img.src = ${JSON.stringify(dataUrl)}
    await img.decode()
    const H = img.naturalHeight, W = img.naturalWidth, SW = 32
    const c = document.createElement('canvas')
    c.width = SW; c.height = H
    const ctx = c.getContext('2d', { willReadFrequently: true })
    ctx.drawImage(img, 0, 0, SW, H)
    const d = ctx.getImageData(0, 0, SW, H).data
    // Device pixels per CSS band.
    const B = Math.max(1, Math.round(${band} * ${deviceScaleFactor}))
    const out = []
    for (let b = 0; b * B < H; b++) {
      const y0 = b * B, y1 = Math.min(H, y0 + B)
      let mn = 255, mx = 0
      for (let y = y0; y < y1; y++) {
        for (let x = 0; x < SW; x++) {
          const i = (y * SW + x) * 4
          const v = (d[i] + d[i + 1] + d[i + 2]) / 3
          if (v < mn) mn = v
          if (v > mx) mx = v
        }
      }
      out.push(+(mx - mn).toFixed(1))
    }
    return out
  })()`
}

// A band "expects ink" above this. Below it the band holds a stray word or a
// divider, and calling that a paint gap would be noise.
export const INK_EXPECTED = 25
// A band "painted nothing" below this. Not zero: webp is lossy, so a flat
// region comes back with a point or two of range.
export const INK_PAINTED = 6

// 🔑 CHROME'S OWN ANSWER, and the post-condition on the neutraliser above.
//
// checkVisibility({contentVisibilityAuto:true}) reports whether an element is
// being render-skipped RIGHT NOW. It is exact — no threshold, no calibration —
// and it is the one signal here that does not need tuning as the fleet grows.
//
// 🔴 IT IS A DIAGNOSTIC, NOT A GATE — and the reason is NOT that it reads zero
// after a successful neutralisation. That was the first explanation written here
// and it is wrong.
//
// The real reason: it reports DELIBERATE HIDING as damage. Measured on a plain
// <details>/<summary> FAQ page with no content-visibility anywhere in its CSS,
// this returns {elements: 10, bands: 5} while the neutraliser touches nothing —
// because the spec's content-visibility:hidden clause is unconditional, not
// gated by the contentVisibilityAuto option, and Chrome implements closed
// <details> content that way. Had this been wired as a gate, every
// <details>-based FAQ or docs page in the fleet would have been refused forever,
// with an error message blaming a neutraliser that correctly did nothing.
//
// It also says nothing about any mechanism other than content-visibility: the
// reveal-and-rehide fixture reports 0 here and 0.704 on the grade. And the case
// it WOULD catch — the neutraliser silently failing — the grade already covers,
// scoring 0.444 on that same fixture with neutralisation off.
//
// So the number is recorded and logged for triage, and the refusal is the
// grade's. Keep it that way.
//
// Measured 04-09-2026 on one site: 146 ink-bearing elements skipped
// before neutralisation, the first at y=2558 — the exact top of the 5,738px
// hole — and 0 after.
export const RENDER_SKIPPED_BY_BAND = `(() => {
  const BAND = ${GRADE_BAND_PX}
  // The same {ok} discipline the ink census uses, for the same reason: 'this
  // browser has no checkVisibility' and 'nothing is skipped' are different facts
  // and must not both decode to zero.
  if (typeof Element.prototype.checkVisibility !== 'function') return { ok: false, reason: 'checkVisibility unavailable' }
  const bands = new Set()
  let elements = 0
  let partial = false
  const walk = (root) => {
    for (const el of root.querySelectorAll('*')) {
      if (el.shadowRoot) walk(el.shadowRoot)
      let visible
      // A throw used to 'return', abandoning the rest of the tree and handing
      // back a partial count that read as a complete one. Skip the element and
      // record that the walk was incomplete.
      try { visible = el.checkVisibility({ contentVisibilityAuto: true }) } catch { partial = true; continue }
      if (visible) continue
      const r = el.getBoundingClientRect()
      if (r.height <= 0 || r.width <= 0) continue
      // Only content counts. A skipped 0-ink wrapper is not a missing section,
      // and counting it would make every such page look damaged.
      const ink = (el.textContent || '').trim().length
        + el.querySelectorAll('img,svg,video,canvas,picture').length * 40
      if (ink < ${INK_EXPECTED}) continue
      elements++
      const a = Math.floor((r.top + scrollY) / BAND)
      const b = Math.floor((r.top + scrollY + r.height - 1) / BAND)
      for (let i = a; i <= b; i++) bands.add(i)
    }
  }
  walk(document)
  return { ok: true, elements, bands: bands.size, partial }
})()`


// paintGap is PURE — no browser, no image. It is the whole decision, so it is
// the thing worth unit-testing.
export function paintGap(domInk, pixelBands) {
  const bands = pixelBands.length
  let expecting = 0, gaps = 0, longest = 0, run = 0
  let firstGapBand = null
  for (let b = 0; b < bands; b++) {
    const expect = domInk[b] || domInk[String(b)] || 0
    const painted = pixelBands[b]
    if (expect >= INK_EXPECTED) expecting++
    if (expect >= INK_EXPECTED && painted < INK_PAINTED) {
      gaps++
      if (firstGapBand === null) firstGapBand = b
      run++
      if (run > longest) longest = run
    } else {
      run = 0
    }
  }
  return {
    bands,
    bandsExpectingInk: expecting,
    paintGapBands: gaps,
    paintGapPx: gaps * GRADE_BAND_PX,
    longestGapPx: longest * GRADE_BAND_PX,
    // Share of the bands that SHOULD have painted and did not. A page that is
    // mostly whitespace by design has few expecting bands and scores 0, which
    // is the point — this is not a blankness metric.
    gapShare: expecting > 0 ? +(gaps / expecting).toFixed(4) : 0,
    firstGapPx: firstGapBand === null ? null : firstGapBand * GRADE_BAND_PX,
  }
}
