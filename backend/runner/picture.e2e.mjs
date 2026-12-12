// Local harness for the site picture's job (job-child.mjs runPicture). NOT a *.test.mjs on purpose: `node --test`
// runs on node:22-alpine in CI, which has no browser, and a skipped suite reports as a pass (the capture hazards'
// rule, capture-hazards.e2e.mjs).
//
//   node picture.e2e.mjs
//   CHROME_PATH=/path/to/chrome node picture.e2e.mjs
//   RUNNER_EGRESS_PROXY=on node picture.e2e.mjs      # with the egress proxy, as the Community Edition runs
//
// It serves fixture pages on 127.0.0.1 and runs the job the way server.mjs does, in a child process. The address
// checks are server.mjs's and are not part of the job, which is why a local address can be drawn here: the job
// reports where each visit ended (`final`), and this checks both what it reports and that server.mjs's decision
// (finalPageProblem) refuses every local ending, the redirects and the script's move included.
// With the egress proxy on, see "With the egress proxy" below.
// Exit code is the number of failed expectations.

import http from 'node:http'
import { existsSync } from 'node:fs'
import { lookup } from 'node:dns/promises'
import { runInChild } from './child-job.mjs'
import { egressProxyOn } from './egress-proxy.mjs'
import { PICTURE_TOKEN, PICTURE_VIEWPORT, finalPageProblem, finalPageRule, proxiedFinalPageProblem } from './picture-page.mjs'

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
process.env.CHROME_PATH = chromePath

// The fixtures. The home page is taller than the window, so a picture of more than the first screen would show.
const seenAgents = []
const seenPaths = []
const PAGES = {
  '/': [200, `<!doctype html><title>Fixture home</title><body style="margin:0">
    <div style="height:200px;background:#c0392b"></div><h1 style="font:48px sans-serif">The fixture's home page</h1>
    <div style="height:3000px;background:linear-gradient(#fff,#2c3e50)"></div></body>`],
  '/missing/': [404, '<!doctype html><title>Not found</title><h1>Not found</h1>'],
  // An image that never finishes keeps the load event from firing: the page is drawn as it stands.
  '/slow/': [200, '<!doctype html><title>Slow</title><h1>Slow page</h1><img src="/never.png">'],
  // The review's note: a visit that ends on this pod's own loopback, by a redirect or by a script after the load.
  '/to-localhost/': [302, '', () => ({ Location: `http://localhost:${port}/landed/` })],
  '/to-local-name/': [302, '', () => ({ Location: `http://runner.localhost:${port}/landed/` })],
  '/to-nip/': [302, '', () => ({ Location: `http://127-0-0-1.nip.io:${port}/landed/` })],
  '/script-moves/': [200, `<!doctype html><title>Moves</title><h1>Moves after the load</h1><script>
    addEventListener('load', () => setTimeout(() => { location.href = 'http://localhost:' + location.port + '/landed/' }, 200))
    </script>`],
  '/landed/': [200, '<!doctype html><title>Landed</title><h1>Where the visit ended</h1>'],
  // A page that answers 200 and then moves itself to a 404: the status is the drawn document's, not the first one's.
  '/moves-to-missing/': [200, `<!doctype html><title>Moves</title><h1>Moves to a missing page</h1><script>
    addEventListener('load', () => setTimeout(() => { location.href = '/missing/' }, 200))
    </script>`],
}
const serve = (req, res) => {
  seenAgents.push(req.headers['user-agent'] || '')
  seenPaths.push(req.url)
  if (req.url === '/never.png') return // never answered
  const page = PAGES[req.url]
  if (!page) { res.writeHead(404); return res.end() }
  res.writeHead(page[0], { 'Content-Type': 'text/html; charset=utf-8', ...(page[2] ? page[2]() : {}) })
  res.end(page[1])
}
// Both loopback addresses on one port, and nothing else: a redirect to localhost lands whichever Chrome tries first.
const server = http.createServer(serve)
await new Promise((r) => server.listen(0, '127.0.0.1', r))
const port = server.address().port
const server6 = http.createServer(serve)
await new Promise((r) => { server6.once('error', () => r()); server6.listen(port, '::1', r) })
const base = `http://127.0.0.1:${port}`

// The size a WebP says it has: the simple lossy form ('VP8 ') and the extended one ('VP8X').
function webpSize(buf) {
  if (buf.length < 30 || buf.toString('ascii', 0, 4) !== 'RIFF' || buf.toString('ascii', 8, 12) !== 'WEBP') return null
  const kind = buf.toString('ascii', 12, 16)
  if (kind === 'VP8 ') return { width: buf.readUInt16LE(26) & 0x3fff, height: buf.readUInt16LE(28) & 0x3fff }
  if (kind === 'VP8X') return { width: 1 + buf.readUIntLE(24, 3), height: 1 + buf.readUIntLE(27, 3) }
  if (kind === 'VP8L') {
    const b = buf.readUInt32LE(21)
    return { width: 1 + (b & 0x3fff), height: 1 + ((b >> 14) & 0x3fff) }
  }
  return null
}

let failed = 0
const expect = (ok, what) => { console.log(`${ok ? 'ok  ' : 'FAIL'} ${what}`); if (!ok) failed++ }
const draw = (path) => runInChild(new URL('./job-child.mjs', import.meta.url), { kind: 'picture', args: [base + path] },
  { deadlineMs: 70_000 })

// With the egress proxy (RUNNER_EGRESS_PROXY=on, as the Community Edition runs): Chrome reaches every page through the
// job's own proxy, which refuses this machine's addresses, so no fixture on loopback is even reached, and the rule with
// the proxy (proxiedFinalPageProblem) decides on the proxy's record. To see fixture pages through the proxy, one that
// leaves and redirects that end on a local address, give the fixtures a name the proxy takes for a public site:
// PICTURE_E2E_FIXTURE=<name>:<address>, an address of this machine on a test network of your own, for example a
// container on a Docker network with a public subnet started with `--ip 1.2.3.10 --add-host fixture.test:1.2.3.10`.
// The fixtures then listen there too. PICTURE_E2E_PUBLIC=0 skips the public page (https://example.com/).
if (egressProxyOn()) {
  const rule = finalPageRule()
  const job = (url) => runInChild(new URL('./job-child.mjs', import.meta.url), { kind: 'picture', args: [url] },
    { deadlineMs: 70_000 })
  // What Chrome drew came from this job's own proxy: 127.0.0.1 and the port the job reports for its proxy.
  const viaProxy = (out) => out.final?.remoteIP === '127.0.0.1' && Number.isInteger(out.final?.proxy?.port) &&
    out.final.remotePort === out.final.proxy.port
  const [fixtureName, fixtureAddress] = (process.env.PICTURE_E2E_FIXTURE || '').split(':')
  let named = null
  try {
    expect(rule === proxiedFinalPageProblem, 'the rule is the one that takes the proxy as the witness')
    for (const path of ['/', '/to-localhost/', '/script-moves/']) {
      const seen = seenPaths.length
      const out = await draw(path)
      expect(seenPaths.length === seen, `${path} on loopback: the proxy kept Chrome away from it (no request reached the fixture)`)
      expect(viaProxy(out), `${path} on loopback: what Chrome drew came from this job's proxy (port ${out.final?.remotePort})`)
      expect(out.final?.proxy?.addresses?.length === 0, `${path} on loopback: the proxy has no record of its host`)
      expect(rule(out.final) === 'no proxy record', `${path} on loopback: refused (${rule(out.final)}, status ${out.status})`)
    }
    if (fixtureName && fixtureAddress) {
      named = http.createServer(serve)
      await new Promise((r, f) => { named.once('error', f); named.listen(port, fixtureAddress, r) })
      const nbase = `http://${fixtureName}:${port}`
      const home = await job(nbase + '/')
      expect(home.status === 200 && viaProxy(home) && home.final.url === nbase + '/',
        `${fixtureName}: drawn through the proxy (status ${home.status}, ${home.final?.url})`)
      expect(JSON.stringify(home.final?.proxy?.addresses) === JSON.stringify([fixtureAddress]),
        `${fixtureName}: the proxy's record is the address it connected to (${home.final?.proxy?.addresses})`)
      expect(rule(home.final) === null, `${fixtureName}: the picture may leave (${rule(home.final)})`)
      for (const [path, what] of [
        ['/to-localhost/', 'a redirect to localhost'],
        ['/to-local-name/', 'a redirect to a name under localhost'],
        ['/to-nip/', 'a redirect to a public-looking name that points at 127.0.0.1'],
        ['/script-moves/', 'a script that moves the page to localhost after the load'],
      ]) {
        const landed = seenPaths.filter((p) => p === '/landed/').length
        const out = await job(nbase + path)
        const ended = out.final?.url || ''
        expect(viaProxy(out) && !ended.startsWith(nbase) && seenPaths.filter((p) => p === '/landed/').length === landed,
          `${fixtureName}, ${what}: the visit left the fixture and never reached the local page (${ended}, status ${out.status})`)
        expect(rule(out.final) !== null, `${fixtureName}, ${what}: refused (${rule(out.final)})`)
      }
    } else {
      console.log('skip fixture pages through the proxy: PICTURE_E2E_FIXTURE is not set')
    }
    if (process.env.PICTURE_E2E_PUBLIC !== '0') {
      const pub = await job('https://example.com/')
      const addresses = pub.final?.proxy?.addresses || []
      expect(pub.status === 200 && viaProxy(pub), `https://example.com/: drawn through the proxy (status ${pub.status})`)
      expect(addresses.length > 0, `https://example.com/: the proxy's record names the address it connected to (${addresses.length})`)
      expect(rule(pub.final) === null, `https://example.com/: the picture may leave (${rule(pub.final)})`)
    }
  } catch (err) {
    expect(false, `a job threw: ${err && err.message}`)
  } finally {
    server.close()
    server6.close()
    if (named) named.close()
  }
  console.log(failed ? `${failed} failed` : 'all passed')
  process.exit(failed)
}

try {
  let t = Date.now()
  const home = await draw('/')
  const homeMs = Date.now() - t
  const bytes = Buffer.from(home.data, 'base64')
  const size = webpSize(bytes)
  expect(home.status === 200, `the home page answers 200 (got ${home.status})`)
  expect(size && size.width === PICTURE_VIEWPORT.width && size.height === PICTURE_VIEWPORT.height,
    `the picture is the first screen only, 1280 by 800 (got ${JSON.stringify(size)})`)
  expect(bytes.length > 1_000 && bytes.length < 300_000, `the picture is a WebP under 300 KB (${bytes.length} bytes, ${homeMs} ms)`)
  expect(home.width === 1280 && home.height === 800, 'the answer names the window it drew')
  const agent = seenAgents.find((a) => a.includes('PulseSitePicture')) || seenAgents[0] || ''
  expect(agent.endsWith(PICTURE_TOKEN) && !agent.includes('HeadlessChrome'),
    `the page saw Chrome's user agent with the picture named at the end (${agent.slice(-60)})`)

  const missing = await draw('/missing/')
  expect(missing.status === 404, `a page that answers 404 says so, for pulse-backend to refuse (got ${missing.status})`)

  t = Date.now()
  const slow = await draw('/slow/')
  const slowMs = Date.now() - t
  expect(slow.status === 200 && webpSize(Buffer.from(slow.data, 'base64'))?.width === 1280,
    `a page whose load event never fires is drawn as it stands (${slowMs} ms)`)
  expect(slowMs < 25_000, 'and inside the picture budget')

  // Where each visit ended: what the job reports, and server.mjs's decision on it.
  const home2 = home.final || {}
  expect(home2.url === base + '/' && home2.remoteIP === '127.0.0.1' && home2.moved === false,
    `the job reports where the visit ended, the address Chrome used and no move (${JSON.stringify(home2)})`)
  expect(finalPageProblem(home.final) === 'an address, not a name',
    `a fixture on 127.0.0.1 is drawn by the job but would never leave server.mjs (${finalPageProblem(home.final)})`)
  // Without the proxy (Cloud) the job reports what it always has, and server.mjs applies finalPageProblem itself.
  expect(JSON.stringify(Object.keys(home2)) === '["url","remoteIP","moved"]' && finalPageRule() === finalPageProblem,
    `without the proxy the job reports url, remoteIP and moved only, and the rule is finalPageProblem (${Object.keys(home2)})`)
  expect(missing.final?.remoteIP === '127.0.0.1', 'the 404 is reported from the document drawn')
  const moved = await draw('/moves-to-missing/')
  expect(moved.status === 404 && moved.final?.url === base + '/missing/',
    `a page that moves itself to a 404 after its load reports the 404 it ended on (status ${moved.status}, ${moved.final?.url})`)

  const endings = [
    ['/to-localhost/', 'a redirect to localhost', 'localhost', 'a local name'],
    ['/to-local-name/', 'a redirect to a name under localhost', 'runner.localhost', 'a local name'],
    ['/script-moves/', 'a script that moves the page to localhost after the load', 'localhost', 'a local name'],
  ]
  let nip = null
  try {
    nip = (await lookup('127-0-0-1.nip.io', { family: 4 })).address
  } catch { /* no DNS here */ }
  if (nip === '127.0.0.1') {
    endings.push(['/to-nip/', 'a redirect to a public-looking name that points at 127.0.0.1', '127-0-0-1.nip.io',
      'not a public address'])
  } else {
    console.log('skip a redirect to a public-looking name that points at 127.0.0.1: 127-0-0-1.nip.io does not resolve here')
  }
  for (const [path, what, host, reason] of endings) {
    const out = await draw(path)
    const final = out.final || {}
    let landed = ''
    try { landed = new URL(final.url).hostname } catch { /* reported below */ }
    const local = final.remoteIP === '127.0.0.1' || final.remoteIP === '::1' || final.remoteIP === '[::1]'
    expect(out.status === 200 && landed === host && final.url.endsWith('/landed/') && local,
      `${what}: the job reports the page it ended on (${JSON.stringify(final)}, status ${out.status})`)
    expect(finalPageProblem(out.final) === reason, `${what}: refused as "${reason}" (${finalPageProblem(out.final)})`)
  }
} catch (err) {
  expect(false, `a job threw: ${err && err.message}`)
} finally {
  server.close()
  server6.close()
}
console.log(failed ? `${failed} failed` : 'all passed')
process.exit(failed)
