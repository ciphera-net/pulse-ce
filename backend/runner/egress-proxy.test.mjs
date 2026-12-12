import { test } from 'node:test'
import assert from 'node:assert/strict'
import http from 'node:http'
import net from 'node:net'
import {
  egressProxyFlags,
  egressProxyOn,
  parseConnectTarget,
  proxyHostKey,
  resolveTarget,
  startEgressProxy,
} from './egress-proxy.mjs'

test('on only with RUNNER_EGRESS_PROXY=on', () => {
  assert.equal(egressProxyOn({ RUNNER_EGRESS_PROXY: 'on' }), true)
  for (const v of [undefined, '', 'off', 'true', '1', 'ON']) assert.equal(egressProxyOn({ RUNNER_EGRESS_PROXY: v }), false)
})

test("Chrome's flags send everything through the proxy, loopback and UDP included", () => {
  const flags = egressProxyFlags(4567)
  assert.ok(flags.includes('--proxy-server=http://127.0.0.1:4567'))
  assert.ok(flags.includes('--proxy-bypass-list=<-loopback>'))
  assert.ok(flags.includes('--force-webrtc-ip-handling-policy=disable_non_proxied_udp'))
  assert.ok(flags.includes('--disable-quic'))
})

const dns = (table) => async (name) => {
  if (!(name in table)) throw new Error('ENOTFOUND')
  return table[name].map((address) => ({ address, family: net.isIP(address) }))
}

test('a target passes only when every address it resolves to is public', async () => {
  const lookup = dns({
    'site.example': ['93.184.215.14'],
    'both.example': ['93.184.215.14', '10.0.0.5'],
    'metadata.example': ['169.254.169.254'],
    'local.example': ['127.0.0.1'],
    'v6local.example': ['::1'],
    'empty.example': [],
  })
  assert.deepEqual(await resolveTarget('site.example', { lookup }), { address: '93.184.215.14', family: 4 })
  for (const host of ['both.example', 'metadata.example', 'local.example', 'v6local.example']) {
    assert.deepEqual(await resolveTarget(host, { lookup }), { refused: 'not a public address' }, host)
  }
  assert.deepEqual(await resolveTarget('missing.example', { lookup }), { refused: 'does not resolve' })
  assert.deepEqual(await resolveTarget('empty.example', { lookup }), { refused: 'does not resolve' })
  assert.deepEqual(await resolveTarget('', { lookup }), { refused: 'no host' })
  // * Address literals are checked as they are, without a lookup.
  const never = async () => assert.fail('a literal was looked up')
  assert.deepEqual(await resolveTarget('93.184.215.14', { lookup: never }), { address: '93.184.215.14', family: 4 })
  for (const host of ['127.0.0.1', '169.254.169.254', '10.1.2.3', '192.168.1.1', '[::1]', '0.0.0.0']) {
    assert.deepEqual(await resolveTarget(host, { lookup: never }), { refused: 'not a public address' }, host)
  }
})

test('CONNECT targets: host and port, nothing else', () => {
  assert.deepEqual(parseConnectTarget('site.example:443'), { host: 'site.example', port: 443 })
  assert.deepEqual(parseConnectTarget('[2001:db8::1]:8443'), { host: '[2001:db8::1]', port: 8443 })
  for (const bad of ['site.example', 'site.example:0', 'site.example:70000', 'a b:443', ':443', 'site.example:44x', '']) {
    assert.equal(parseConnectTarget(bad), null, bad)
  }
})

// The proxy over real sockets. `site.test` exists only in the injected resolver and points at a local server, so an
// answer through the proxy also proves that it connects to the address it checked and never looks the name up again.
test('through the proxy: allowed targets are carried, refused ones get 403', async (t) => {
  const seen = []
  const site = http.createServer((req, res) => {
    seen.push({ host: req.headers.host, auth: req.headers['proxy-authorization'], conn: req.headers['proxy-connection'] })
    res.end('hello from the site')
  })
  await new Promise((r) => site.listen(0, '127.0.0.1', r))
  const sitePort = site.address().port
  const refusals = []
  const resolve = async (host) =>
    host === 'site.test' ? { address: '127.0.0.1', family: 4 } : { refused: 'not a public address' }
  const proxy = await startEgressProxy({ resolve, log: (level, msg, fields) => refusals.push(fields) })
  t.after(async () => {
    await proxy.close()
    site.close()
  })

  const plain = (target, headers = {}) =>
    new Promise((done, fail) => {
      const req = http.request({ host: '127.0.0.1', port: proxy.port, path: target, headers }, (res) => {
        let body = ''
        res.on('data', (d) => (body += d))
        res.on('end', () => done({ status: res.statusCode, body }))
      })
      req.on('error', fail)
      req.end()
    })
  const ok = await plain(`http://site.test:${sitePort}/hello`, {
    host: `site.test:${sitePort}`,
    'proxy-authorization': 'Basic c2VjcmV0',
    'proxy-connection': 'keep-alive',
  })
  assert.equal(ok.status, 200)
  assert.equal(ok.body, 'hello from the site')
  assert.equal(seen.at(-1).host, `site.test:${sitePort}`)
  assert.equal(seen.at(-1).auth, undefined, 'the proxy forwarded Proxy-Authorization')
  assert.equal(seen.at(-1).conn, undefined, 'the proxy forwarded Proxy-Connection')
  assert.equal((await plain('http://169.254.169.254/latest/meta-data/')).status, 403)

  const tunnel = (target) =>
    new Promise((done, fail) => {
      const s = net.connect(proxy.port, '127.0.0.1', () => s.write(`CONNECT ${target} HTTP/1.1\r\nHost: ${target}\r\n\r\n`))
      let buf = ''
      let sent = false
      s.on('data', (d) => {
        buf += d
        if (!sent && buf.startsWith('HTTP/1.1 200')) {
          sent = true
          buf = ''
          s.write(`GET /through HTTP/1.1\r\nHost: site.test\r\nConnection: close\r\n\r\n`)
        }
      })
      s.on('end', () => done(buf))
      s.on('error', fail)
    })
  assert.match(await tunnel(`site.test:${sitePort}`), /hello from the site$/)
  assert.match(await tunnel('127.0.0.1:22'), /^HTTP\/1\.1 403/)
  assert.match(await tunnel('metadata.test:80'), /^HTTP\/1\.1 403/)
  assert.ok(refusals.length >= 3 && refusals.every((f) => f.reason && !('host' in f)), JSON.stringify(refusals))
})

test('a host is filed under one name however it is written', () => {
  assert.equal(proxyHostKey('Example.COM.'), 'example.com')
  assert.equal(proxyHostKey('example.com'), 'example.com')
  assert.equal(proxyHostKey('[2001:DB8::1]'), '2001:db8::1')
  assert.equal(proxyHostKey(''), '')
  assert.equal(proxyHostKey(undefined), '')
})

// The picture's witness (picture-page.mjs, proxiedFinalPageProblem): where the proxy connected for each host. `site.test`
// exists only in the injected resolver and points at a local server, as in the test above.
test('the proxy files the address it connected to for each host, at connect time, and never looks a name up again', async (t) => {
  const site = http.createServer((_req, res) => res.end('hello from the site'))
  await new Promise((r) => site.listen(0, '127.0.0.1', r))
  const sitePort = site.address().port
  // A port nothing listens on: the proxy checks the name, then fails to connect.
  const closed = net.createServer()
  await new Promise((r) => closed.listen(0, '127.0.0.1', r))
  const closedPort = closed.address().port
  await new Promise((r) => closed.close(r))
  let lookups = 0
  const resolve = async (host) => {
    lookups++
    const key = proxyHostKey(host)
    return key === 'site.test' || key === 'closed.test' ? { address: '127.0.0.1', family: 4 } : { refused: 'not a public address' }
  }
  const proxy = await startEgressProxy({ resolve })
  t.after(async () => {
    await proxy.close()
    site.close()
  })

  const plain = (target) =>
    new Promise((done, fail) => {
      const req = http.request({ host: '127.0.0.1', port: proxy.port, path: target, agent: false }, (res) => {
        res.resume()
        res.on('end', () => done(res.statusCode))
      })
      req.on('error', fail)
      req.end()
    })
  const tunnel = (target) =>
    new Promise((done, fail) => {
      const s = net.connect(proxy.port, '127.0.0.1', () => s.write(`CONNECT ${target} HTTP/1.1\r\nHost: ${target}\r\n\r\n`))
      let buf = ''
      s.on('data', (d) => {
        buf += d
        if (/\r\n\r\n/.test(buf)) s.end()
      })
      s.on('close', () => done(buf.split('\r\n')[0]))
      s.on('error', fail)
    })

  assert.deepEqual(proxy.connectedTo('site.test'), [], 'nothing is filed before a connection')
  assert.equal(await plain(`http://site.test:${sitePort}/`), 200)
  assert.deepEqual(proxy.connectedTo('site.test'), ['127.0.0.1'], 'a plain request files the address it went to')
  assert.equal(await tunnel(`SITE.TEST.:${sitePort}`), 'HTTP/1.1 200 Connection Established')
  assert.deepEqual(proxy.connectedTo('Site.Test.'), ['127.0.0.1'], 'one host, one record, however it is written')

  // A refused host, and one whose connection failed, have no record.
  assert.equal(await plain('http://metadata.test/latest/meta-data/'), 403)
  assert.match(await tunnel('127.0.0.1:22'), /^HTTP\/1\.1 403/)
  assert.match(await tunnel(`closed.test:${closedPort}`), /^HTTP\/1\.1 502/)
  assert.equal(await plain(`http://closed.test:${closedPort}/`), 502)
  for (const host of ['metadata.test', '127.0.0.1', 'closed.test', 'elsewhere.test']) {
    assert.deepEqual(proxy.connectedTo(host), [], host)
  }

  // Reading the record looks nothing up, and a copy cannot change it.
  const before = lookups
  const copy = proxy.connectedTo('site.test')
  copy.push('10.0.0.1')
  assert.deepEqual(proxy.connectedTo('site.test'), ['127.0.0.1'])
  assert.equal(lookups, before)
})
