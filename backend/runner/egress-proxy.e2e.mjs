// Local harness for the egress proxy with a real Chrome (egress-proxy.mjs, review F2). NOT a *.test.mjs on purpose:
// `node --test` runs on node:22-alpine in CI, which has no browser, and a skipped suite reports as a pass.
//
//   node egress-proxy.e2e.mjs
//   CHROME_PATH=/path/to/chrome node egress-proxy.e2e.mjs
//   EGRESS_E2E_PUBLIC=0 node egress-proxy.e2e.mjs     # without the internet: skips the public page
//
// It serves a fixture page on 127.0.0.1 and asks Chrome for it twice: without the proxy (the control: the page is
// there) and with the proxy's flags (Chrome must not get it: loopback is not bypassed, and the proxy refuses it). Then
// a name that resolves to loopback, the cloud metadata address, and a public https page (CONNECT carried). Every run
// uses a fresh, throwaway profile. Exit code is the number of failed expectations.

import http from 'node:http'
import { spawn } from 'node:child_process'
import { existsSync, mkdtempSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { egressProxyFlags, startEgressProxy } from './egress-proxy.mjs'

const CHROME_CANDIDATES = [
  process.env.CHROME_PATH,
  '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
  '/usr/bin/google-chrome',
  '/usr/bin/chromium',
  '/usr/bin/chromium-browser',
].filter(Boolean)
const chromePath = CHROME_CANDIDATES.find((p) => existsSync(p))
if (!chromePath) {
  console.error('no Chrome found. Set CHROME_PATH. Tried:\n  ' + CHROME_CANDIDATES.join('\n  '))
  process.exit(2)
}

const MARK = 'egress-fixture-7d41'
const fixture = http.createServer((_req, res) => {
  res.writeHead(200, { 'Content-Type': 'text/html' })
  res.end(`<!doctype html><title>${MARK}</title><h1>${MARK}</h1>`)
})
await new Promise((r) => fixture.listen(0, '127.0.0.1', r))
const fixturePort = fixture.address().port

const refusals = []
const proxy = await startEgressProxy({ log: (_level, _msg, fields) => refusals.push(fields) })

// Chrome prints the page's DOM. Its own error page names neither the fixture's mark nor the public page's heading, so
// the DOM alone says what Chrome got. Through a proxy, headless Chrome prints the DOM and then does not always exit by
// itself (measured 08-12-2026, Chrome 145 on macOS), so the run ends as soon as the DOM is complete; the runner's jobs
// close Chrome themselves and are not affected.
function dumpDom(url, flags) {
  const profile = mkdtempSync(join(tmpdir(), 'egress-e2e-'))
  return new Promise((resolve) => {
    // * Its own process group, so ending a run ends Chrome's helpers too.
    // * --no-sandbox on Linux, as the runner's own jobs start Chrome (job-child.mjs): in a container without user
    // * namespaces Chrome's sandbox cannot start and Chrome exits at once ("No usable sandbox"), the control included.
    const child = spawn(chromePath, ['--headless=new', ...(process.platform === 'linux' ? ['--no-sandbox'] : []),
      '--disable-gpu', '--no-first-run', '--no-default-browser-check',
      `--user-data-dir=${profile}`, ...flags, '--dump-dom', url], { stdio: ['ignore', 'pipe', 'ignore'], detached: true })
    const started = Date.now()
    let out = ''
    let done = false
    const finish = (how) => {
      if (done) return
      done = true
      clearTimeout(timer)
      try {
        process.kill(-child.pid, 'SIGKILL')
      } catch {}
      rmSync(profile, { recursive: true, force: true })
      console.log(`      (${url}: ${how} after ${((Date.now() - started) / 1000).toFixed(1)} s)`)
      resolve(out)
    }
    const timer = setTimeout(() => finish('timed out'), 45_000)
    child.stdout.on('data', (d) => {
      out += d
      if (/<\/html>\s*$/i.test(out)) finish('DOM complete')
    })
    child.on('exit', () => setTimeout(() => finish('Chrome exited'), 500))
  })
}

let failed = 0
function expect(ok, what) {
  console.log(`${ok ? 'ok  ' : 'FAIL'}  ${what}`)
  if (!ok) failed++
}

const local = `http://127.0.0.1:${fixturePort}/`
expect((await dumpDom(local, [])).includes(MARK), 'control: without the proxy, Chrome gets the loopback fixture')
const viaProxy = egressProxyFlags(proxy.port)
expect(!(await dumpDom(local, viaProxy)).includes(MARK), 'with the proxy, Chrome does not get the loopback fixture')
expect(!(await dumpDom(`http://localhost:${fixturePort}/`, viaProxy)).includes(MARK),
  'with the proxy, Chrome does not get it through a name that resolves to loopback')
await dumpDom('http://169.254.169.254/latest/meta-data/', viaProxy)
expect(refusals.some((f) => f.reason === 'not a public address' && f.port === fixturePort),
  'the proxy refused the loopback fixture itself (Chrome did not bypass it)')
expect(refusals.some((f) => f.reason === 'not a public address' && f.port === 80),
  'the proxy refused the metadata address')
if (process.env.EGRESS_E2E_PUBLIC !== '0') {
  expect((await dumpDom('https://example.com/', viaProxy)).includes('Example Domain'),
    'with the proxy, Chrome gets a public https page (CONNECT carried)')
}
console.log(`refusals logged: ${JSON.stringify(refusals)}`)

await proxy.close()
fixture.close()
process.exit(failed)
