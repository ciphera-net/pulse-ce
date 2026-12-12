# Capture hazard fixtures

Five pages that reproduce, offline and deterministically, the ways a full-page
capture can come back looking healthy while being wrong — and three pages that
look wrong to a naive metric while being perfectly fine.

They exist because the real reproduction was a live customer site, and a
regression test that depends on somebody else's storefront is not a test.

| fixture | what it is | expected verdict |
|---|---|---|
| `content-visibility.html` | eight `content-visibility: auto` sections plus one `content-visibility: hidden` panel | **rejected** without the neutraliser, clean with it — and the hidden panel must NEVER paint |
| `reveal-rehide.html` | an IntersectionObserver reveal that re-hides on scroll-out | **rejected** — the neutraliser touches zero elements here, so only the grade catches it |
| `legit-minimalist.html` | a real design with two 1400px whitespace gaps | clean |
| `legit-dark-band.html` | a dark page with a legitimate 2200px solid band | clean |
| `legit-gradient.html` | one 4000px vertical gradient, no text at all | clean |

The three `legit-*` fixtures are the ones that matter for calibration. A
row-wise blankness metric calls `legit-gradient.html` **100% blank** — every row
of a vertical gradient is horizontally uniform — which is why the shipped metric
asks the DOM what should be painted instead of measuring emptiness.

## Running them

```
node capture-hazards.e2e.mjs                       # needs a local Chrome
CHROME_PATH=/path/to/chrome node capture-hazards.e2e.mjs
```

🔴 **This is a LOCAL harness, not CI coverage, and the difference is deliberate.**
`.woodpecker/runner-build.yml` runs `node --test` on `node:22-alpine`, which has
no browser, so a browser test placed there would skip — and a skipped suite
reports as a pass, which is worse than no test. The file is therefore NOT named
`*.test.mjs`: `node --test` cannot pick it up and cannot claim it ran.

What IS covered in CI is `capture-page.test.mjs`, which pins the decision
arithmetic (`paintGap`) without a browser, and `capture-hazards.test.mjs`, which
pins that these fixtures still exist and still contain the hazard they are named
for — so they cannot silently rot into empty files that the harness then
"passes".
