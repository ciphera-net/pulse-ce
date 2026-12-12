// node --test deploy/community/third-party-licenses.test.mjs
import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'

import { allowedExpression, expressionIds, fingerprint, goModules, npmPackages, writeLicences } from './third-party-licenses.mjs'

const SCRIPT = join(dirname(fileURLToPath(import.meta.url)), 'third-party-licenses.mjs')

const MIT = 'MIT License\n\nCopyright (c) 2020 Someone\n\nPermission is hereby granted, free of charge, to any person obtaining a copy of this software'
const APACHE = '                                 Apache License\n                           Version 2.0, January 2004'
const BSD3 =
  'Redistribution and use in source and binary forms, with or without modification, are permitted. Neither the name of the copyright holder nor the names of its contributors may be used'
const BSD2 = 'Redistribution and use in source and binary forms, with or without modification, are permitted provided that'

function write(path, text) {
  mkdirSync(dirname(path), { recursive: true })
  writeFileSync(path, text)
}

function fixture() {
  const root = mkdtempSync(join(tmpdir(), 'tpl-'))
  // Go: one module with a vendored package, one listed with none, one replaced.
  write(
    join(root, 'backend/vendor/modules.txt'),
    [
      '# example.com/a v1.0.0',
      '## explicit; go 1.21',
      'example.com/a',
      '# example.com/unused v0.1.0',
      '## explicit',
      '# example.com/b v2.0.0 => example.com/fork/b v2.0.1',
      'example.com/b/sub',
      '',
    ].join('\n'),
  )
  write(join(root, 'backend/vendor/example.com/a/LICENSE'), MIT)
  write(join(root, 'backend/vendor/example.com/b/LICENSE'), APACHE)
  write(join(root, 'backend/vendor/example.com/b/NOTICE'), 'b notice')
  // npm: the root, a workspace and its link, a dev package, two production packages (one without a licence file),
  // an optional package for another platform that is not installed.
  const lock = {
    lockfileVersion: 3,
    packages: {
      '': { name: 'dashboard', workspaces: ['packages/*'] },
      'packages/ours': { name: '@x/ours', version: '1.0.0', license: 'AGPL-3.0-only' },
      'node_modules/@x/ours': { resolved: 'packages/ours', link: true },
      'node_modules/devtool': { version: '1.0.0', dev: true, license: 'MIT' },
      'node_modules/kept': { version: '2.0.0', license: 'MIT' },
      'node_modules/bare': { version: '3.0.0', license: 'BSD-2-Clause' },
      'node_modules/kept/node_modules/nested': { version: '0.1.0', license: '(MIT OR GPL-3.0-only)' },
      'node_modules/other-platform': { version: '1.0.0', optional: true, license: 'MIT' },
    },
  }
  write(join(root, 'frontend/package-lock.json'), JSON.stringify(lock))
  write(join(root, 'frontend/node_modules/kept/package.json'), JSON.stringify({ name: 'kept', version: '2.0.0', license: 'MIT' }))
  write(join(root, 'frontend/node_modules/kept/LICENSE'), MIT)
  write(
    join(root, 'frontend/node_modules/bare/package.json'),
    JSON.stringify({ name: 'bare', version: '3.0.0', license: 'BSD-2-Clause', author: 'A Person', repository: { url: 'https://example.com/bare' } }),
  )
  write(
    join(root, 'frontend/node_modules/kept/node_modules/nested/package.json'),
    JSON.stringify({ name: 'nested', version: '0.1.0', license: '(MIT OR GPL-3.0-only)' }),
  )
  write(join(root, 'frontend/node_modules/kept/node_modules/nested/LICENSE.md'), MIT)
  write(join(root, 'texts/BSD-2-Clause.txt'), BSD2)
  write(join(root, 'texts/OFL-1.1.txt'), 'SIL OPEN FONT LICENSE Version 1.1')
  return root
}

test('fingerprint names each licence by its own sentences', () => {
  assert.equal(fingerprint(MIT), 'MIT')
  assert.equal(fingerprint(APACHE), 'Apache-2.0')
  assert.equal(fingerprint(BSD3), 'BSD-3-Clause')
  assert.equal(fingerprint(BSD2), 'BSD-2-Clause')
  assert.equal(fingerprint('Permission to use, copy, modify, and/or distribute this software for any purpose with or without fee'), 'ISC')
  assert.equal(fingerprint('Mozilla Public License Version 2.0'), 'MPL-2.0')
  // Apache's text is tested first: a NOTICE that quotes MIT's sentence inside an Apache licence is still Apache.
  assert.equal(fingerprint(`${APACHE}\n${MIT}`), 'Apache-2.0')
  assert.equal(fingerprint('All rights reserved. You may not copy this.'), null)
})

test('allowedExpression reads OR, AND, WITH, brackets and the + suffix', () => {
  assert.equal(allowedExpression('MIT'), true)
  assert.equal(allowedExpression('GPL-3.0-only'), false)
  assert.equal(allowedExpression('SSPL-1.0'), false)
  assert.equal(allowedExpression('(MIT OR GPL-3.0-only)'), true)
  assert.equal(allowedExpression('MIT AND GPL-3.0-only'), false)
  assert.equal(allowedExpression('Apache-2.0 AND LGPL-3.0-or-later AND MIT'), true)
  assert.equal(allowedExpression('(AFL-2.1 OR BSD-3-Clause)'), true)
  assert.equal(allowedExpression('Apache-2.0 WITH LLVM-exception'), true)
  assert.equal(allowedExpression('LGPL-3.0+'), true)
  assert.equal(allowedExpression('SEE LICENSE IN LICENSE.md'), false)
  assert.equal(allowedExpression(''), false)
  assert.deepEqual(expressionIds('(MIT OR LGPL-3.0+) AND Zlib'), ['MIT', 'LGPL-3.0-or-later', 'Zlib'])
})

test('goModules keeps only modules with a vendored package, and reads replacements', () => {
  const root = fixture()
  try {
    const mods = goModules(join(root, 'backend'))
    assert.deepEqual(
      mods.map((m) => [m.path, m.version, m.replacedBy, m.files.map(([n]) => n)]),
      [
        ['example.com/a', 'v1.0.0', null, ['LICENSE']],
        ['example.com/b', 'v2.0.1', 'example.com/fork/b', ['LICENSE', 'NOTICE']],
      ],
    )
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
})

test('npmPackages skips the root, workspaces, links, dev packages and absent optional ones', () => {
  const root = fixture()
  try {
    const { packages, errors } = npmPackages(join(root, 'frontend'))
    assert.deepEqual(errors, [])
    assert.deepEqual(
      packages.map((p) => [p.name, p.version, p.declared, p.files.length]),
      [
        ['bare', '3.0.0', 'BSD-2-Clause', 0],
        ['kept', '2.0.0', 'MIT', 1],
        ['nested', '0.1.0', '(MIT OR GPL-3.0-only)', 1],
      ],
    )
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
})

test('npmPackages reports a production package the install is missing', () => {
  const root = fixture()
  try {
    rmSync(join(root, 'frontend/node_modules/bare'), { recursive: true })
    const { errors } = npmPackages(join(root, 'frontend'))
    assert.deepEqual(errors, ['node_modules/bare: in package-lock.json but not installed'])
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
})

test('writeLicences writes every entry, and the standard text for a package without a licence file', () => {
  const root = fixture()
  const out = join(root, 'out')
  try {
    const { counts, errors } = writeLicences({
      out,
      goDir: join(root, 'backend'),
      npmDir: join(root, 'frontend'),
      textsDir: join(root, 'texts'),
    })
    assert.deepEqual(errors, [])
    assert.deepEqual(counts, { MIT: 2, 'Apache-2.0': 1, 'BSD-2-Clause': 1, '(MIT OR GPL-3.0-only)': 1 })
    const npm = readFileSync(join(out, 'npm-packages.md'), 'utf8')
    assert.match(npm, /## bare 3\.0\.0\n\nLicence: BSD-2-Clause \(the package ships no licence file; texts\.md holds the standard text of BSD-2-Clause; author: A Person; repository: https:\/\/example\.com\/bare\)/)
    const go = readFileSync(join(out, 'go-modules.md'), 'utf8')
    assert.match(go, /## example\.com\/b v2\.0\.1 \(built from example\.com\/fork\/b\)/)
    assert.match(go, /NOTICE:\n\n```text\nb notice\n```/)
    const texts = readFileSync(join(out, 'texts.md'), 'utf8')
    assert.match(texts, /## BSD-2-Clause/)
    assert.match(texts, /## OFL-1\.1/)
    assert.match(readFileSync(join(out, 'README.md'), 'utf8'), /- MIT: 2/)
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
})

test('writeLicences refuses, and writes nothing, on a gap or a licence off the list', () => {
  const cases = [
    ['no standard text for a bare package', (root) => rmSync(join(root, 'texts/BSD-2-Clause.txt')), /npm: bare 3\.0\.0: ships no licence file, and --texts has no standard text for BSD-2-Clause/],
    ['a Go module without a licence file', (root) => rmSync(join(root, 'backend/vendor/example.com/a/LICENSE')), /go: example\.com\/a: no licence file in vendor\//],
    ['a Go licence nobody can name', (root) => writeFileSync(join(root, 'backend/vendor/example.com/a/LICENSE'), 'All rights reserved.'), /go: example\.com\/a: its licence text matches no known licence/],
    [
      'an npm licence off the list',
      (root) => {
        const p = join(root, 'frontend/node_modules/kept/package.json')
        writeFileSync(p, JSON.stringify({ name: 'kept', version: '2.0.0', license: 'SSPL-1.0' }))
      },
      /npm: kept 2\.0\.0: SSPL-1\.0 is not on ALLOWED/,
    ],
  ]
  for (const [name, breakIt, expected] of cases) {
    const root = fixture()
    const out = join(root, 'out')
    try {
      breakIt(root)
      const { errors } = writeLicences({ out, goDir: join(root, 'backend'), npmDir: join(root, 'frontend'), textsDir: join(root, 'texts') })
      assert.ok(errors.some((e) => expected.test(e)), `${name}: ${errors.join(' | ')}`)
      assert.equal(existsSync(out), false, `${name}: wrote ${out} despite an error`)
    } finally {
      rmSync(root, { recursive: true, force: true })
    }
  }
})

test('the command exits 2 on bad usage, 1 on a gap, 0 when every entry has its licence', () => {
  const root = fixture()
  try {
    const run = (...args) => spawnSync(process.execPath, [SCRIPT, ...args], { encoding: 'utf8' })
    assert.equal(run('--out', join(root, 'o1')).status, 2)
    assert.equal(run('--bogus').status, 2)
    const ok = run('--out', join(root, 'o2'), '--go', join(root, 'backend'), '--npm', join(root, 'frontend'), '--texts', join(root, 'texts'), '--text', `Extra=${join(root, 'texts/OFL-1.1.txt')}`)
    assert.equal(ok.status, 0, ok.stderr)
    assert.match(readFileSync(join(root, 'o2/texts.md'), 'utf8'), /## Extra/)
    rmSync(join(root, 'texts/BSD-2-Clause.txt'))
    const gap = run('--out', join(root, 'o3'), '--npm', join(root, 'frontend'), '--texts', join(root, 'texts'))
    assert.equal(gap.status, 1)
    assert.match(gap.stderr, /1 problem\(s\), nothing written/)
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
})
