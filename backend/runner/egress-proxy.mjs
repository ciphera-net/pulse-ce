// The Community Edition's egress control for Chrome (review F2 in
// an internal note).
//
// In Cloud the egress NetworkPolicy filters every packet Chrome sends, so the address check in public-address.mjs is
// defence in depth only. A self-hosted install has no such policy: from the runner's network Chrome can reach the
// Docker host's own addresses and a cloud provider's metadata address. So when RUNNER_EGRESS_PROXY=on (the CE's
// compose sets it), each job runs this proxy on loopback and Chrome sends every request through it
// (--proxy-server, with --proxy-bypass-list=<-loopback> so not even loopback goes direct). The proxy resolves each
// host itself, refuses the connection when ANY address the name resolves to is not public, and connects to the
// address it checked. A redirect, a script, a subresource or a DNS answer that changes between two lookups all meet
// the same check at the moment of connecting, which is what the NetworkPolicy gives Cloud.
//
// Off in Cloud: the NetworkPolicy already holds there, and the proxy would only add a hop to every measured page load.

import http from 'node:http'
import net from 'node:net'
import { lookup as dnsLookup } from 'node:dns/promises'
import { isBlockedAddress } from './public-address.mjs'

export const EGRESS_PROXY_ENV = 'RUNNER_EGRESS_PROXY'

/** Whether this runner sends Chrome's traffic through the proxy. Only the exact value "on" turns it on. */
export function egressProxyOn(env = process.env) {
  return env[EGRESS_PROXY_ENV] === 'on'
}

/** Chrome's flags for a proxy on 127.0.0.1:port: every request through it, loopback included, and no UDP around it. */
export function egressProxyFlags(port) {
  return [
    `--proxy-server=http://127.0.0.1:${port}`,
    // * Chrome bypasses a proxy for loopback AND link-local addresses by default; this rule removes both, so a page
    // * that sends Chrome to 127.0.0.1 (the runner's own server) or 169.254.169.254 (a cloud's metadata) meets the
    // * proxy's refusal. Without it Chrome went to both directly (egress-proxy.e2e.mjs, 08-12-2026).
    '--proxy-bypass-list=<-loopback>',
    // * WebRTC can send UDP around a proxy; with this it sends none that the proxy does not carry.
    '--force-webrtc-ip-handling-policy=disable_non_proxied_udp',
    // * QUIC is UDP too: Chrome does not use it through an HTTP proxy, and this says so outright.
    '--disable-quic',
  ]
}

/**
 * Where a connection to `host` may go: { address, family } (the address the proxy will connect to, one it checked), or
 * { refused } with a fixed reason that names no address. An IP literal is checked as it is. A name must resolve, and
 * every address it resolves to must be public: a mixed answer is refused, so an answer that mixes a public and a
 * private address cannot pass on the public one.
 */
export async function resolveTarget(host, { lookup = dnsLookup, blocked = isBlockedAddress } = {}) {
  const name = String(host || '').replace(/^\[(.*)\]$/, '$1')
  if (!name) return { refused: 'no host' }
  const literal = net.isIP(name)
  let answers
  if (literal) {
    answers = [{ address: name, family: literal }]
  } else {
    try {
      answers = await lookup(name, { all: true, verbatim: true })
    } catch {
      return { refused: 'does not resolve' }
    }
  }
  if (!Array.isArray(answers) || answers.length === 0) return { refused: 'does not resolve' }
  if (answers.some((a) => blocked(a.address, a.family))) return { refused: 'not a public address' }
  return { address: answers[0].address, family: answers[0].family }
}

/** host:port of a CONNECT request line, or null. A port must be 1 to 65535. */
export function parseConnectTarget(target) {
  const m = /^(\[[0-9a-fA-F:.]+\]|[^:[\]\s]+):(\d{1,5})$/.exec(String(target || ''))
  if (!m) return null
  const port = Number(m[2])
  if (port < 1 || port > 65535) return null
  return { host: m[1], port }
}

// Headers that belong to the hop between Chrome and this proxy, never forwarded to the site.
const HOP_HEADERS = new Set(['proxy-connection', 'proxy-authorization', 'connection', 'keep-alive', 'te', 'trailer',
  'transfer-encoding', 'upgrade'])

/** The name the proxy files a host under: brackets, letter case and one trailing dot do not make another host. */
export function proxyHostKey(host) {
  return String(host || '').replace(/^\[(.*)\]$/, '$1').toLowerCase().replace(/\.$/, '')
}

/**
 * Starts the proxy on 127.0.0.1 (a port the system picks) and answers { port, close, connectedTo }. The server is
 * unref'd: it never keeps the job's process alive. `log(level, message, fields)` gets one line per refusal, with the
 * reason and the port only. `resolve` is resolveTarget, replaceable in tests.
 *
 * `connectedTo(host)` answers the addresses the proxy connected to for that host, in the order it first used them:
 * each one the address it had checked as public, filed when the connection to it was made. It never looks a name up
 * again, and a host it refused has none. Through the proxy Chrome sees every page come from 127.0.0.1, so this record
 * is the witness of where a page came from (picture-page.mjs, proxiedFinalPageProblem).
 */
export function startEgressProxy({ resolve = resolveTarget, log = () => {}, connectTimeoutMs = 30_000 } = {}) {
  // * Every socket the proxy holds, Chrome's side and the sites' side, so close() ends them all: server.close() alone
  // * waits for kept-alive and tunnelled connections, which never end on their own.
  const sockets = new Set()
  const hold = (s) => {
    sockets.add(s)
    s.once('close', () => sockets.delete(s))
  }
  const connected = new Map()
  const note = (host, address) => {
    const key = proxyHostKey(host)
    const list = connected.get(key) ?? []
    if (!list.includes(address)) list.push(address)
    connected.set(key, list)
  }
  const server = http.createServer(async (req, res) => {
    // * A plain http request through a proxy carries the absolute address in its request line.
    let url
    try {
      url = new URL(req.url)
    } catch {
      res.writeHead(400).end()
      return
    }
    if (url.protocol !== 'http:') {
      res.writeHead(400).end()
      return
    }
    const port = Number(url.port || 80)
    const target = await resolve(url.hostname)
    if (target.refused) {
      log('warn', 'egress refused', { reason: target.refused, port })
      res.writeHead(403, { 'Content-Type': 'text/plain' }).end('refused by the runner')
      return
    }
    const headers = {}
    for (const [k, v] of Object.entries(req.headers)) if (!HOP_HEADERS.has(k.toLowerCase())) headers[k] = v
    headers.host = url.host
    const upstream = http.request(
      { host: target.address, family: target.family, port, method: req.method, path: url.pathname + url.search, headers,
        setHost: false, timeout: connectTimeoutMs },
      (up) => {
        const out = {}
        for (const [k, v] of Object.entries(up.headers)) if (!HOP_HEADERS.has(k.toLowerCase())) out[k] = v
        res.writeHead(up.statusCode || 502, out)
        up.pipe(res)
      },
    )
    // * Filed when the socket to the checked address connects, or at once for a kept-alive socket the agent reuses: its
    // * pool is keyed by that address and port, so a reused socket is a connection to the same address.
    upstream.on('socket', (s) => {
      hold(s)
      if (s.connecting) s.once('connect', () => note(url.hostname, target.address))
      else note(url.hostname, target.address)
    })
    upstream.on('timeout', () => upstream.destroy(new Error('timeout')))
    upstream.on('error', () => {
      if (!res.headersSent) res.writeHead(502)
      res.end()
    })
    res.on('close', () => upstream.destroy())
    req.pipe(upstream)
  })

  server.on('connect', async (req, socket, head) => {
    socket.on('error', () => {})
    const t = parseConnectTarget(req.url)
    if (!t) {
      socket.end('HTTP/1.1 400 Bad Request\r\n\r\n')
      return
    }
    const target = await resolve(t.host)
    if (target.refused) {
      log('warn', 'egress refused', { reason: target.refused, port: t.port })
      socket.end('HTTP/1.1 403 Forbidden\r\n\r\n')
      return
    }
    const upstream = net.connect({ host: target.address, family: target.family, port: t.port })
    hold(upstream)
    upstream.setTimeout(connectTimeoutMs, () => upstream.destroy())
    upstream.once('connect', () => {
      upstream.setTimeout(0)
      note(t.host, target.address)
      socket.write('HTTP/1.1 200 Connection Established\r\n\r\n')
      if (head && head.length) upstream.write(head)
      upstream.pipe(socket)
      socket.pipe(upstream)
    })
    upstream.on('error', () => {
      if (!socket.destroyed) socket.end('HTTP/1.1 502 Bad Gateway\r\n\r\n')
    })
    socket.on('close', () => upstream.destroy())
  })

  // * A plain http upgrade (a WebSocket on ws:// sent without CONNECT) is refused: Chrome tunnels WebSockets with
  // * CONNECT, which the check above covers.
  server.on('upgrade', (_req, socket) => socket.destroy())
  server.on('connection', hold)

  return new Promise((done, fail) => {
    server.once('error', fail)
    server.listen(0, '127.0.0.1', () => {
      server.unref()
      done({
        port: server.address().port,
        close: () =>
          new Promise((r) => {
            server.close(() => r())
            for (const s of sockets) s.destroy()
          }),
        connectedTo: (host) => [...(connected.get(proxyHostKey(host)) ?? [])],
      })
    })
  })
}
