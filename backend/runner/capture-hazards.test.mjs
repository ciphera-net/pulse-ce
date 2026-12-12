import test from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync, readdirSync } from 'node:fs'

// The hazard fixtures are exercised by capture-hazards.e2e.mjs, which needs a
// browser and therefore cannot run in CI (see testdata/hazards/README.md). What
// CAN run here is a check that the fixtures still contain the hazard they are
// named for — because the failure mode of a fixture nobody runs in CI is that it
// quietly rots into a file the harness then reports as passing.

const dir = new URL('./testdata/hazards/', import.meta.url)
const read = (name) => readFileSync(new URL(name, dir), 'utf8')

// 🔴 A SOURCE-TEXT GUARD MUST STRIP COMMENTS FIRST. These fixtures EXPLAIN
// themselves in prose, and the prose names the very properties the assertions
// look for — the first version of the reveal-rehide check below failed on its
// own fixture's comment ("Neutralising content-visibility does nothing for
// this"), not on any CSS. Assertions about what a file DOES must read only the
// parts that do something.
const code = (name) =>
  read(name)
    .replace(/<!--[\s\S]*?-->/g, '')   // HTML comments
    .replace(/\/\*[\s\S]*?\*\//g, '') // CSS + JS block comments
    .replace(/^\s*\/\/.*$/gm, '')     // JS line comments

test('every hazard fixture is present', () => {
  const files = readdirSync(dir).filter((f) => f.endsWith('.html')).sort()
  assert.deepEqual(files, [
    'containment.html',
    'content-visibility.html',
    'legit-accordion-hidden.html',
    'legit-dark-band.html',
    'legit-details-faq.html',
    'legit-gradient.html',
    'legit-minimalist.html',
    'reveal-rehide.html',
  ])
})

test('the content-visibility fixture still carries BOTH the auto sections and the hidden panel', () => {
  const html = code('content-visibility.html')
  // The auto sections are the bug being reproduced.
  assert.match(html, /content-visibility\s*:\s*auto/, 'must still set content-visibility: auto')
  assert.match(html, /contain-intrinsic-size/, 'the box must still survive its skipped contents')
  // The hidden panel is the SAFETY half: a blanket `*{content-visibility:visible
  // !important}` paints this, and the shipped targeted neutraliser must not.
  assert.match(html, /content-visibility\s*:\s*hidden/, 'must still carry a deliberately hidden panel')
  assert.match(html, /SECRET/, 'the hidden panel needs a marker the harness can look for')
  // Sparse fixtures do not reproduce the bug: an early version of this file had
  // ~9 characters per section, scored zero ink-expecting bands, and "passed"
  // while being just as broken.
  assert.ok(html.length > 4000, 'the fixture must be content-dense enough to expect ink')
})

test('the reveal-rehide fixture re-hides, which is the whole point of it', () => {
  const html = code('reveal-rehide.html')
  assert.match(html, /IntersectionObserver/, 'must still be observer-driven')
  // toggle(..., isIntersecting) is what makes it RE-HIDE on the way back up. A
  // one-way `add('on')` reveal is fixed by the pre-scroll and reproduces nothing.
  assert.match(html, /toggle\(\s*'on'\s*,\s*e\.isIntersecting\s*\)/, 'must re-hide on scroll-out, not just reveal')
  // The colon form, on comment-stripped source: this asserts the fixture does not
  // USE the property, which is the claim. Matching the bare name would also match
  // the fixture's own explanation of why it does not use it.
  assert.doesNotMatch(code('reveal-rehide.html'), /content-visibility\s*:/, 'this fixture must NOT be a content-visibility case — it exists to prove the grade catches what the neutraliser cannot')
})

test('the hidden-content fixtures still hide content the way real sites do', () => {
  // These two exist because the census USED to count deliberately hidden content
  // as content that failed to paint, scoring 0.727 on a perfect page. If either
  // fixture loses its hiding mechanism it stops testing anything.
  const acc = code('legit-accordion-hidden.html')
  assert.match(acc, /content-visibility\s*:\s*hidden/, 'the accordion panel must still be content-visibility:hidden')
  assert.match(acc, /contain-intrinsic-size/, 'it must still keep a box while hiding its contents — that is what made it look like damage')
  assert.doesNotMatch(acc, /content-visibility\s*:\s*auto/, 'this fixture must NOT be a content-visibility:auto case')
  const faq = code('legit-details-faq.html')
  assert.match(faq, /<details>/, 'the FAQ must still use real <details> elements')
  assert.doesNotMatch(faq, /content-visibility/, 'the point is that Chrome reports these as hidden with NO content-visibility in the CSS')
})

test('the containment fixture still has content that ESCAPES when containment is stripped', () => {
  const c = code('containment.html')
  assert.match(c, /content-visibility\s*:\s*auto/, 'the section must still be content-visibility:auto')
  assert.match(c, /position\s*:\s*fixed/, 'a fixed child is what escapes to the viewport top')
  assert.match(c, /position\s*:\s*absolute/, 'an absolutely positioned child needs the containing block')
  // If the section became position:relative it would be its own containing block
  // and the fixture would stop reproducing anything.
  assert.doesNotMatch(c, /section\{[^}]*position\s*:\s*relative/, 'the section must NOT be position:relative or the fixture tests nothing')
})

test('the legit fixtures stay legitimately sparse, or they stop being false-positive tests', () => {
  assert.match(read('legit-gradient.html'), /linear-gradient/, 'the gradient page is the row-wise-metric trap')
  assert.doesNotMatch(read('legit-gradient.html'), /<p|<h2/, 'it must carry no text, or it would legitimately expect ink')
  assert.match(read('legit-minimalist.html'), /height:1400px/, 'the whitespace gaps are the point')
  assert.match(read('legit-dark-band.html'), /height:2200px/, 'the solid band is the point')
})
