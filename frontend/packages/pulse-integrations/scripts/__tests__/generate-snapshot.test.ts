/**
 * End-to-end test for scripts/generate-snapshot.mjs — the documented, sole
 * tool for re-syncing fixtures/registry-snapshot.json ahead of a future
 * B2/B5 cutover (see notes_for_integrator / the README).
 *
 * This does NOT read the real sibling pulse-frontend checkout: that would
 * make the test depend on repo-adjacent state this package's own CI pipeline
 * never checks out (.woodpecker/test.yml clones only this repo), and would
 * mutate the committed fixtures/registry-snapshot.json on disk while other
 * test files may be reading it concurrently. Instead it builds a throwaway
 * git repo standing in for "pulse-frontend origin/main" with a minimal
 * integrations.tsx/docs.ts pair, and a throwaway run directory standing in
 * for this package's own root (so the script's `fixtures/` and bundle output
 * land there, never in the real package).
 *
 * This is what catches a real regression: before the fix, the script
 * referenced `ENTRY_SOURCE` (a `const`) above its own declaration, so EVERY
 * invocation threw `ReferenceError: Cannot access 'ENTRY_SOURCE' before
 * initialization` — the command in the README and in notes_for_integrator
 * never worked, not even once.
 */
import { afterEach, describe, expect, it } from 'vitest'
import { execFileSync } from 'node:child_process'
import {
  mkdtempSync,
  mkdirSync,
  writeFileSync,
  rmSync,
  symlinkSync,
  unlinkSync,
  readFileSync,
  readdirSync,
  existsSync,
} from 'node:fs'
import { tmpdir } from 'node:os'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const packageRoot = path.resolve(fileURLToPath(import.meta.url), '../../..')
const scriptPath = path.join(packageRoot, 'scripts/generate-snapshot.mjs')

const cleanupDirs: string[] = []

afterEach(() => {
  while (cleanupDirs.length) {
    const dir = cleanupDirs.pop()!
    // Unlink any node_modules symlink first, with unlinkSync (never follows
    // a symlink) rather than rmSync (which stats through it and throws
    // EISDIR). rmSync(recursive) itself does not follow a directory symlink
    // into its target either way (proven separately), but removing the link
    // explicitly first keeps this cleanup safe even if that ever changed.
    for (const name of ['node_modules', 'src']) {
      const link = path.join(dir, name)
      if (existsSync(link)) unlinkSync(link)
    }
    rmSync(dir, { recursive: true, force: true })
  }
})

/** Builds a throwaway git repo with an `origin/main` ref, standing in for
 * pulse-frontend's origin/main copy of lib/integrations.tsx + lib/docs.ts. */
function makeFakeUpstreamRepo() {
  const repo = mkdtempSync(path.join(tmpdir(), 'pulse-integrations-fake-upstream-'))
  cleanupDirs.push(repo)
  mkdirSync(path.join(repo, 'lib'))

  writeFileSync(
    path.join(repo, 'lib/docs.ts'),
    `export const DOCS_ORIGIN = 'https://docs.example.test'\n` +
      `export function docsUrl(p: string) { return DOCS_ORIGIN + p }\n`,
  )

  writeFileSync(
    path.join(repo, 'lib/integrations.tsx'),
    `import type { ReactNode } from 'react'\n` +
      `import { docsUrl } from '@/lib/docs'\n\n` +
      `export const categoryLabels = { framework: 'Frameworks' }\n` +
      `export const categoryOrder = ['framework']\n` +
      `export const supportTierLabels = { official: 'Official' }\n` +
      `export const supportTierDescriptions = { official: 'Maintained by Ciphera' }\n\n` +
      `export const integrations = [\n` +
      `  {\n` +
      `    id: 'fixture-app',\n` +
      `    name: 'Fixture App',\n` +
      `    category: 'framework',\n` +
      `    icon: null,\n` +
      `    snippet: { code: '<script src="https://{{DOMAIN}}/script.js"></script>', interactions: true },\n` +
      `  },\n` +
      `]\n\n` +
      `export function renderSnippet(snippet, domain, flags, interactions) {\n` +
      `  return [\n` +
      `    snippet.code.replace('{{DOMAIN}}', domain),\n` +
      `    docsUrl('/x'),\n` +
      `    JSON.stringify(flags),\n` +
      `    JSON.stringify(interactions === undefined ? 'absent' : interactions),\n` +
      `  ].join(' | ')\n` +
      `}\n`,
  )

  execFileSync('git', ['init', '--quiet', '-b', 'main', repo])
  execFileSync('git', ['-C', repo, 'config', 'user.email', 'test@example.test'])
  execFileSync('git', ['-C', repo, 'config', 'user.name', 'Test'])
  execFileSync('git', ['-C', repo, 'add', '-A'])
  execFileSync('git', ['-C', repo, 'commit', '--quiet', '-m', 'fixture'])
  // No real remote — a local ref named origin/main is enough for
  // `git show origin/main:<path>`, which is all the script ever does.
  execFileSync('git', ['-C', repo, 'update-ref', 'refs/remotes/origin/main', 'refs/heads/main'])

  return repo
}

/** A throwaway stand-in for this package's own root: `fixtures/` lives here
 * so the script never touches the real, committed fixture, and a symlinked
 * node_modules lets esbuild's `packages: 'external'` react import resolve at
 * runtime (the script writes its bundle relative to CWD on purpose). */
function makeFakeRunDir() {
  const dir = mkdtempSync(path.join(tmpdir(), 'pulse-integrations-script-run-'))
  cleanupDirs.push(dir)
  mkdirSync(path.join(dir, 'fixtures'))
  symlinkSync(path.join(packageRoot, 'node_modules'), path.join(dir, 'node_modules'), 'dir')
  return dir
}

function tmpLeaks() {
  return readdirSync(tmpdir()).filter((name) => name.startsWith('pulse-integrations-extract-'))
}

describe('scripts/generate-snapshot.mjs', () => {
  it('runs end to end and writes the expected snapshot shape', () => {
    const upstream = makeFakeUpstreamRepo()
    const runDir = makeFakeRunDir()
    const leaksBefore = tmpLeaks()

    execFileSync('node', [scriptPath, upstream], { cwd: runDir, encoding: 'utf8' })

    const outPath = path.join(runDir, 'fixtures/registry-snapshot.json')
    expect(existsSync(outPath)).toBe(true)
    const snapshot = JSON.parse(readFileSync(outPath, 'utf8'))

    expect(snapshot.categoryLabels).toEqual({ framework: 'Frameworks' })
    expect(snapshot.categoryOrder).toEqual(['framework'])
    expect(snapshot.integrations).toHaveLength(1)
    expect(snapshot.integrations[0].id).toBe('fixture-app')
    expect(snapshot.renderSnippets['fixture-app'].noFlags).toContain('https://example.com/script.js')
    expect(snapshot.renderSnippets['fixture-app'].allFlags).toContain(
      '["data-no-scroll","data-no-outbound","data-no-downloads"]',
    )
    // The fixture's integration declares `interactions: true` on its
    // snippet, so the interactions-specific variants must be present too.
    expect(snapshot.renderSnippets['fixture-app']).toHaveProperty('interactionsNull')
    expect(snapshot.renderSnippets['fixture-app']).toHaveProperty('interactionsEmpty')
    expect(snapshot.renderSnippets['fixture-app']).toHaveProperty('interactionsFlagged')

    // No leaked temp dir from a successful run.
    expect(tmpLeaks()).toEqual(leaksBefore)
  })

  it('--self rebuilds the committed fixture from this package\'s own src', () => {
    const runDir = makeFakeRunDir()
    // The script reads ./src from its working directory; point it at the real
    // one so the real registry is what gets bundled, and the output still lands
    // in the throwaway fixtures/ rather than the committed file.
    symlinkSync(path.join(packageRoot, 'src'), path.join(runDir, 'src'), 'dir')
    const leaksBefore = tmpLeaks()

    execFileSync('node', [scriptPath, '--self'], { cwd: runDir, encoding: 'utf8' })

    const written = JSON.parse(readFileSync(path.join(runDir, 'fixtures/registry-snapshot.json'), 'utf8'))
    const committed = JSON.parse(readFileSync(path.join(packageRoot, 'fixtures/registry-snapshot.json'), 'utf8'))
    expect(written).toEqual(committed)
    expect(tmpLeaks()).toEqual(leaksBefore)
  })

  it('cleans up its temp directory even when the upstream repo is unreadable', () => {
    const runDir = makeFakeRunDir()
    const leaksBefore = tmpLeaks()
    const badRepo = path.join(tmpdir(), 'pulse-integrations-does-not-exist')

    expect(() =>
      execFileSync('node', [scriptPath, badRepo], { cwd: runDir, encoding: 'utf8', stdio: 'pipe' }),
    ).toThrow()

    expect(tmpLeaks()).toEqual(leaksBefore)
  })
})
