#!/usr/bin/env node
/**
 * Regenerates fixtures/registry-snapshot.json from a Pulse frontend checkout's
 * ORIGIN/MAIN copy of lib/integrations.tsx + lib/docs.ts — never from this
 * package's own copy, so the fixture always pins the upstream source of truth
 * it was extracted from, not whatever this package happens to contain today.
 *
 * Usage (from this package's root):
 *   node scripts/generate-snapshot.mjs [path-to-pulse-frontend-repo]
 *   node scripts/generate-snapshot.mjs --self
 *
 * Defaults to ../pulse-frontend (the sibling repo in the Pulse/ group dir).
 * Requires `git` and a `main`/`origin/main` ref reachable from that repo —
 * never reads or writes that repo's working tree.
 *
 * `--self` reads this package's own src/ instead. Since the extraction
 * pulse-frontend's lib/integrations.tsx only re-exports this package, so
 * from then on the registry is edited HERE and the fixture follows it: run
 * `--self` after a deliberate change to a string, a tier or a snippet, and
 * review the fixture diff — it must show exactly the change you made.
 *
 * Mirrors pulse-frontend's own scripts/run-ts.mjs pattern: bundle the file's
 * relative-import graph with esbuild, run it, discard the temp file.
 */
import { build } from 'esbuild'
import { execFileSync } from 'node:child_process'
import { pathToFileURL } from 'node:url'
import { mkdtempSync, writeFileSync, rmSync, mkdirSync } from 'node:fs'
import { tmpdir } from 'node:os'
import path from 'node:path'

const self = process.argv[2] === '--self'
const repo = self ? null : path.resolve(process.argv[2] ?? '../pulse-frontend')

function showFile(gitPath) {
  return execFileSync('git', ['-C', repo, 'show', `origin/main:${gitPath}`], {
    encoding: 'utf8',
  })
}

// Inlined rather than imported so this script has no sibling file to drift
// from the one originally used to seed fixtures/registry-snapshot.json.
// A `function` declaration (not `const`) so it is fully hoisted and callable
// before this point in the file, regardless of where it is written below.
function buildEntrySource() {
  return `
import {
  integrations,
  categoryLabels,
  categoryOrder,
  supportTierLabels,
  supportTierDescriptions,
  renderSnippet,
} from './src/integrations.tsx'

function serializeNode(node) {
  if (node == null || typeof node === 'string' || typeof node === 'number' || typeof node === 'boolean') {
    return node
  }
  if (Array.isArray(node)) return node.map(serializeNode)
  if (typeof node === 'object' && node.$$typeof) {
    const { type, props } = node
    const { children, ...rest } = props || {}
    return {
      type,
      props: rest,
      children: children !== undefined ? serializeNode(children) : undefined,
    }
  }
  return node
}

const ALL_FLAGS = ['data-no-scroll', 'data-no-outbound', 'data-no-downloads']
const DOMAIN = 'example.com'

const renderSnippets = {}
for (const i of integrations) {
  if (!i.snippet) continue
  const entry = {
    noFlags: renderSnippet(i.snippet, DOMAIN, []),
    allFlags: renderSnippet(i.snippet, DOMAIN, ALL_FLAGS),
  }
  if (i.snippet.interactions) {
    entry.interactionsNull = renderSnippet(i.snippet, DOMAIN, [], null)
    entry.interactionsEmpty = renderSnippet(i.snippet, DOMAIN, [], [])
    entry.interactionsFlagged = renderSnippet(i.snippet, DOMAIN, ALL_FLAGS, ['data-no-copy'])
  }
  renderSnippets[i.id] = entry
}

export const snapshot = {
  categoryLabels,
  categoryOrder,
  supportTierLabels,
  supportTierDescriptions,
  integrations: integrations.map((i) => ({ ...i, icon: serializeNode(i.icon) })),
  renderSnippets,
}
`
}

// A real node_modules tree is required so `react` resolves at run time — this
// package's own (this is run from the package root with its devDependencies
// installed), so the bundle is written here rather than to os.tmpdir().
const workDir = mkdtempSync(path.join(tmpdir(), 'pulse-integrations-extract-'))

// Everything that can fail after workDir exists is inside this try/finally,
// so a failed git show, a bad esbuild entry, or any other mid-run error still
// cleans up the temp directory instead of leaking it.
try {
  // `--self` bundles this package's own files in place (integrations.tsx
  // imports './docs' relatively); otherwise the upstream pair is copied out.
  const srcDir = self ? path.resolve('src') : path.join(workDir, 'src')
  if (!self) {
    mkdirSync(srcDir)
    writeFileSync(path.join(srcDir, 'integrations.tsx'), showFile('lib/integrations.tsx'))
    writeFileSync(path.join(srcDir, 'docs.ts'), showFile('lib/docs.ts'))
  }

  const entry = path.join(workDir, 'entry.mjs')
  writeFileSync(entry, buildEntrySource().replace('./src/integrations.tsx', path.join(srcDir, 'integrations.tsx')))

  const outfile = path.resolve(`.snapshot-bundle-${Date.now()}.mjs`)
  try {
    await build({
      entryPoints: [entry],
      outfile,
      bundle: true,
      platform: 'node',
      format: 'esm',
      target: 'node22',
      packages: 'external',
      jsx: 'automatic',
      jsxImportSource: 'react',
      alias: { '@/lib/docs': path.join(srcDir, 'docs.ts') },
      logLevel: 'silent',
    })

    const mod = await import(pathToFileURL(outfile).href)
    const outPath = path.resolve('fixtures/registry-snapshot.json')
    writeFileSync(outPath, JSON.stringify(mod.snapshot, null, 2) + '\n')
    console.log(`wrote ${outPath}`)
  } finally {
    rmSync(outfile, { force: true })
  }
} finally {
  rmSync(workDir, { recursive: true, force: true })
}
