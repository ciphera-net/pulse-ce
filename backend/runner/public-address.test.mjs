import { test } from 'node:test'
import assert from 'node:assert/strict'
import { isBlockedAddress, expandIPv6 } from './public-address.mjs'

test('public IPv4 passes', () => {
  for (const ip of ['1.1.1.1', '8.8.8.8', '179.237.92.73', '93.184.215.14', '100.63.255.255', '100.128.0.0', '172.15.255.255', '172.32.0.0', '198.17.255.255', '198.20.0.0', '223.255.255.255']) {
    assert.equal(isBlockedAddress(ip, 4), false, ip)
  }
})

test('every non-public IPv4 range the review names is refused (C3)', () => {
  for (const ip of [
    '0.0.0.0', '0.1.2.3', '10.0.0.1', '10.5.3.17', '10.96.0.1', '100.64.0.1', '100.127.255.255', '127.0.0.1',
    '169.254.169.254', '172.16.0.1', '172.20.2.193', '172.31.255.255', '192.0.0.8', '192.0.2.1', '192.88.99.1',
    '192.168.1.1', '198.18.0.1', '198.19.255.255', '198.51.100.7', '203.0.113.9', '224.0.0.1', '239.1.1.1',
    '240.0.0.1', '255.255.255.255',
  ]) {
    assert.equal(isBlockedAddress(ip, 4), true, ip)
  }
})

test('anything that is not an address is refused, never guessed', () => {
  for (const ip of ['', 'example.com', '1.2.3', '1.2.3.4.5', '256.1.1.1', '01.2.3.4x', undefined]) {
    assert.equal(isBlockedAddress(ip, 4), true, String(ip))
    assert.equal(isBlockedAddress(ip, 6), true, String(ip))
  }
})

test('IPv6 text expands to eight groups', () => {
  assert.deepEqual(expandIPv6('::1'), [0, 0, 0, 0, 0, 0, 0, 1])
  assert.deepEqual(expandIPv6('2a00:1450:4001:80b::200e'), [0x2a00, 0x1450, 0x4001, 0x80b, 0, 0, 0, 0x200e])
  assert.deepEqual(expandIPv6('::ffff:10.0.0.1'), [0, 0, 0, 0, 0, 0xffff, 0x0a00, 1])
  assert.deepEqual(expandIPv6('64:ff9b::8.8.8.8'), [0x64, 0xff9b, 0, 0, 0, 0, 0x0808, 0x0808])
  assert.equal(expandIPv6('1::2::3'), null)
  assert.equal(expandIPv6('12345::'), null)
  assert.equal(expandIPv6('1:2:3:4:5:6:7:8:9'), null)
})

test('public IPv6 passes, IPv4 inside IPv6 is judged as IPv4', () => {
  for (const ip of ['2a00:1450:4001:80b::200e', '2606:4700::6810:84e5', '2001:4860:4860::8888', '::ffff:8.8.8.8', '64:ff9b::8.8.8.8', '2002:0808:0808::1']) {
    assert.equal(isBlockedAddress(ip, 6), false, ip)
  }
})

test('every non-public IPv6 range is refused (C3)', () => {
  for (const ip of [
    '::', '::1', '::10.0.0.1', '::ffff:10.0.0.1', '::ffff:169.254.169.254', '::ffff:127.0.0.1', '64:ff9b::a00:1',
    '64:ff9b::169.254.169.254', '64:ff9b:1::1', '100::1', '2001::1', '2001:0:4136:e378:8000:63bf:3fff:fdd2',
    '2001:db8::1', '2002:0a00:0001::1', '2002:a9fe:a9fe::1', '3fff::1', 'fc00::1', 'fd12:3456::1', 'fe80::1',
    'fe80::1%eth0', 'febf::1', 'fec0::1', 'ff02::1',
  ]) {
    assert.equal(isBlockedAddress(ip, 6), true, ip)
  }
})

test('a refused target says its kind, and the kind never names the host', async () => {
  const { assertPublicTarget, refusalKind } = await import('./public-address.mjs')
  const answer = (records) => async () => records
  const fails = (code) => async () => {
    const err = new Error(`getaddrinfo ${code} shop.secret-site.example`)
    err.code = code
    throw err
  }
  const cases = [
    ['not a url', answer([{ address: '1.1.1.1', family: 4 }]), 'invalid'],
    ['ftp://shop.secret-site.example/', answer([{ address: '1.1.1.1', family: 4 }]), 'invalid'],
    ['https://shop.secret-site.example/', fails('ENOTFOUND'), 'dns'],
    ['https://shop.secret-site.example/', answer([]), 'dns'],
    ['https://shop.secret-site.example/', answer([{ address: '1.1.1.1', family: 4 }, { address: '10.0.0.5', family: 4 }]), 'not_public'],
  ]
  for (const [url, resolve, want] of cases) {
    await assert.rejects(assertPublicTarget(url, resolve), (err) => {
      assert.equal(refusalKind(err), want, `${url}: ${err.message}`)
      return true
    })
  }
  await assertPublicTarget('https://shop.secret-site.example/', answer([{ address: '1.1.1.1', family: 4 }, { address: '2606:4700::1', family: 6 }]))
  assert.equal(refusalKind(new Error('anything else')), 'other')
})
