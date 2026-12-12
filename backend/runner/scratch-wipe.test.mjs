import { test } from 'node:test'
import assert from 'node:assert/strict'
import { mkdtempSync, mkdirSync, writeFileSync, readdirSync, symlinkSync, existsSync, rmSync, readFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { wipeRequested, wipeScratch, SCRATCH_DIRS } from './scratch-wipe.mjs'

test('the scratch space is emptied only when RUNNER_WIPE_TMP is exactly 1', () => {
  assert.equal(wipeRequested({ RUNNER_WIPE_TMP: '1' }), true)
  for (const v of [undefined, '', '0', 'true', 'yes', ' 1', '1 ']) {
    assert.equal(wipeRequested({ RUNNER_WIPE_TMP: v }), false, String(v))
  }
  assert.deepEqual(SCRATCH_DIRS, ['/tmp', '/dev/shm'])
})

test('every entry goes, the directories stay, and a link goes without what it points at', (t) => {
  const root = mkdtempSync(join(tmpdir(), 'wipe-test-'))
  t.after(() => rmSync(root, { recursive: true, force: true }))
  const scratch = join(root, 'scratch')
  const shm = join(root, 'shm')
  const outside = join(root, 'outside')
  for (const d of [scratch, shm, outside]) mkdirSync(d)
  writeFileSync(join(outside, 'keep.txt'), 'kept')
  // What a killed job or a page could leave: a Chrome profile tree, a hidden file, a link out of the directory.
  mkdirSync(join(scratch, 'lighthouse.12345', 'Default', 'Service Worker'), { recursive: true })
  writeFileSync(join(scratch, 'lighthouse.12345', 'Default', 'Cookies'), 'x')
  writeFileSync(join(scratch, '.hidden'), 'x')
  symlinkSync(outside, join(scratch, 'link-out'))
  writeFileSync(join(shm, '.org.chromium.Chromium.abc'), 'x')

  const removed = wipeScratch([scratch, shm, join(root, 'missing')])
  assert.equal(removed, 4)
  assert.deepEqual(readdirSync(scratch), [])
  assert.deepEqual(readdirSync(shm), [])
  assert.ok(existsSync(scratch) && existsSync(shm), 'the directories themselves stay: they are mount points')
  assert.equal(readFileSync(join(outside, 'keep.txt'), 'utf8'), 'kept', 'a link is removed, never followed')
  // * Nothing to do is nothing to report.
  assert.equal(wipeScratch([scratch, shm]), 0)
})

test('a scratch directory that cannot be read stops the start', () => {
  // A file where a directory should be: reading it fails with ENOTDIR, which is not "absent".
  const root = mkdtempSync(join(tmpdir(), 'wipe-test-'))
  try {
    const notADir = join(root, 'file')
    writeFileSync(notADir, 'x')
    assert.throws(() => wipeScratch([notADir]), /ENOTDIR/)
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
})

test('server.mjs empties the scratch space before it takes work, and stops when it cannot', () => {
  const src = readFileSync(new URL('./server.mjs', import.meta.url), 'utf8')
  const wipe = src.indexOf('if (wipeRequested(process.env)) {')
  assert.ok(wipe > 0, 'server.mjs asks wipeRequested')
  assert.ok(wipe < src.indexOf('server.listen('), 'before it listens')
  assert.ok(wipe < src.indexOf('runInChild('), 'before any job can start')
  const block = src.slice(wipe, src.indexOf('\n}\n', wipe))
  assert.match(block, /wipeScratch\(\)/)
  assert.match(block, /process\.exit\(1\)/)
})
