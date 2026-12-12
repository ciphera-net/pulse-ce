// Which resolved addresses the runner refuses to point Chrome at (moved out of server.mjs on
// 18-11-2026 so the list is tested; review C3 in an internal note
// added the special-purpose ranges it lacked).
//
// 🔴 DEFENCE IN DEPTH ONLY. DNS can answer differently when Chrome resolves the name a moment later,
// and a redirect or a script can send Chrome anywhere. The control that holds is the egress
// NetworkPolicy (Infra/Kubernetes/workloads/lighthouse-runner/ and scan-runner/), which filters the
// packet however Chrome got to the address. This list exists for a quick, clear refusal.

// IPv4 ranges that are not the public internet (IANA's special-purpose registry, the ones that can
// carry a connection). Each is [first octets as a prefix, prefix length].
const V4_BLOCKED = [
  ['0.0.0.0', 8], // "this network"; 0.0.0.0 reaches the local host
  ['10.0.0.0', 8], // private (the pods and Services here)
  ['100.64.0.0', 10], // carrier-grade NAT
  ['127.0.0.0', 8], // loopback
  ['169.254.0.0', 16], // link-local, where cloud metadata lives
  ['172.16.0.0', 12], // private (the nodes here)
  ['192.0.0.0', 24], // IETF protocol assignments
  ['192.0.2.0', 24], // documentation
  ['192.88.99.0', 24], // the retired 6to4 relay anycast
  ['192.168.0.0', 16], // private
  ['198.18.0.0', 15], // benchmarking
  ['198.51.100.0', 24], // documentation
  ['203.0.113.0', 24], // documentation
  ['224.0.0.0', 4], // multicast
  ['240.0.0.0', 4], // reserved, and 255.255.255.255
]

function v4ToInt(ip) {
  if (typeof ip !== 'string') return null
  const p = ip.split('.')
  if (p.length !== 4) return null
  let n = 0
  for (const part of p) {
    if (!/^\d{1,3}$/.test(part)) return null
    const v = Number(part)
    if (v > 255) return null
    n = n * 256 + v
  }
  return n
}

function inV4Range(n, base, bits) {
  const size = 2 ** (32 - bits)
  const start = v4ToInt(base)
  return n >= start && n < start + size
}

function isBlockedV4(ip) {
  const n = v4ToInt(ip)
  if (n === null) return true // not an address we understand: refuse, never guess
  return V4_BLOCKED.some(([base, bits]) => inV4Range(n, base, bits))
}

/** Eight 16-bit groups, or null when the text is not an IPv6 address. Handles :: and a dotted tail. */
export function expandIPv6(text) {
  let s = String(text).toLowerCase()
  const zone = s.indexOf('%')
  if (zone !== -1) s = s.slice(0, zone)
  let tail = []
  const dotted = s.match(/^(.*:)(\d{1,3}(?:\.\d{1,3}){3})$/)
  if (dotted) {
    const n = v4ToInt(dotted[2])
    if (n === null) return null
    tail = [Math.floor(n / 65536), n % 65536]
    s = dotted[1].endsWith('::') ? dotted[1] : dotted[1].slice(0, -1)
  }
  const halves = s.split('::')
  if (halves.length > 2) return null
  const parse = (part) => (part === '' ? [] : part.split(':').map((h) => (/^[0-9a-f]{1,4}$/.test(h) ? parseInt(h, 16) : NaN)))
  const head = parse(halves[0])
  const rest = halves.length === 2 ? parse(halves[1]) : []
  const groups = halves.length === 2
    ? [...head, ...Array(8 - head.length - rest.length - tail.length).fill(0), ...rest, ...tail]
    : [...head, ...tail]
  if (groups.length !== 8 || groups.some((g) => !Number.isInteger(g) || g < 0 || g > 0xffff)) return null
  return groups
}

const v4FromGroups = (hi, lo) => `${hi >> 8}.${hi & 255}.${lo >> 8}.${lo & 255}`

function isBlockedV6(ip) {
  const g = expandIPv6(ip)
  if (!g) return true
  const zeroThrough = (k) => g.slice(0, k).every((x) => x === 0)
  if (zeroThrough(6)) return true // ::, ::1 and the retired IPv4-compatible ::a.b.c.d
  // An IPv4 address carried inside IPv6 is judged as that IPv4 address.
  if (zeroThrough(5) && g[5] === 0xffff) return isBlockedV4(v4FromGroups(g[6], g[7])) // ::ffff:a.b.c.d
  if (g[0] === 0x64 && g[1] === 0xff9b && g[2] === 0 && g[3] === 0 && g[4] === 0 && g[5] === 0) {
    return isBlockedV4(v4FromGroups(g[6], g[7])) // 64:ff9b::/96, NAT64
  }
  if (g[0] === 0x2002) return isBlockedV4(v4FromGroups(g[1], g[2])) // 6to4
  if (g[0] === 0x64 && g[1] === 0xff9b && g[2] === 1) return true // 64:ff9b:1::/48, local NAT64
  if (g[0] === 0x100 && g[1] === 0 && g[2] === 0 && g[3] === 0) return true // 100::/64, discard
  if (g[0] === 0x2001 && g[1] < 0x200) return true // 2001::/23, IETF assignments (Teredo among them)
  if (g[0] === 0x2001 && g[1] === 0xdb8) return true // documentation
  if ((g[0] & 0xfff0) === 0x3ff0) return true // 3fff::/20, documentation
  if ((g[0] & 0xfe00) === 0xfc00) return true // fc00::/7, unique local
  if ((g[0] & 0xffc0) === 0xfe80) return true // fe80::/10, link-local
  if ((g[0] & 0xffc0) === 0xfec0) return true // fec0::/10, the retired site-local
  if ((g[0] & 0xff00) === 0xff00) return true // multicast
  return false
}

/** True when Chrome must not be pointed at `ip`. `family` is 4 or 6, as dns.lookup reports it. */
export function isBlockedAddress(ip, family) {
  return family === 6 ? isBlockedV6(ip) : isBlockedV4(ip)
}

/**
 * A target the runner refuses before any browser opens it. kind is what a log line carries (10-12-2026): the message
 * names the host, so it travels only in the answer to pulse-backend, which logs the class too.
 *   invalid     the URL does not parse, or its scheme is not http(s)
 *   dns         the name did not resolve (no answer, no record)
 *   not_public  it resolves to an address that is not the public internet
 */
export class TargetRefused extends Error {
  constructor(kind, message) {
    super(message)
    this.name = 'TargetRefused'
    this.kind = kind
  }
}

/**
 * Refuses (throws TargetRefused) a URL whose host is not a public address: every record the lookup answers must be
 * public, because one private answer in a round-robin set is enough for Chrome to reach it. resolve is the lookup
 * (node:dns/promises lookup with { all: true }); a test hands in its own.
 */
export async function assertPublicTarget(raw, resolve) {
  let parsed
  try {
    parsed = new URL(raw)
  } catch {
    throw new TargetRefused('invalid', 'url is not parseable')
  }
  if (parsed.protocol !== 'https:' && parsed.protocol !== 'http:') {
    throw new TargetRefused('invalid', `url scheme ${parsed.protocol} is not allowed`)
  }
  let records
  try {
    records = await resolve(parsed.hostname, { all: true })
  } catch (err) {
    throw new TargetRefused('dns', `dns lookup failed for ${parsed.hostname}: ${err.code || err.message}`)
  }
  if (!records.length) throw new TargetRefused('dns', `dns lookup returned no records for ${parsed.hostname}`)
  for (const { address, family } of records) {
    if (isBlockedAddress(address, family)) {
      throw new TargetRefused('not_public', `refusing to render ${parsed.hostname}: resolves to non-public address`)
    }
  }
}

/** The kind of a refusal for a log line: the TargetRefused kind, or other for anything else. */
export function refusalKind(err) {
  return err instanceof TargetRefused ? err.kind : 'other'
}
