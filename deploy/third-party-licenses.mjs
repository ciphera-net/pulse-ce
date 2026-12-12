#!/usr/bin/env node
/**
 * third-party-licenses.mjs: writes /app/licenses/ for the Community Edition's image, the licence text of every Go
 * module and npm package built into it (THIRD-PARTY-NOTICES.md at the root of pulse-ce says where they are). The
 * image's Dockerfile runs it while the image is built, where the dashboard's node_modules/ and the server's vendor/
 * both exist:
 *
 *   node third-party-licenses.mjs --out <folder> \
 *     [--go <backend folder>]      # its vendor/modules.txt and vendor/: the Go modules the server is built from
 *     [--npm <dashboard folder>]   # its package-lock.json and node_modules/: the npm packages it is built from
 *     [--texts <folder>]           # standard licence texts, <SPDX id>.txt (deploy/licenses/, from SPDX's list)
 *     [--text <name>=<file>]...    # one more licence text to keep, such as Go's own (its standard library)
 *
 * A package that ships no licence file of its own gets the standard text of the licence its package.json names, with
 * the author and repository it names, as licence tools do. It refuses (exit 1) when a module or package has no licence
 * text to keep, or declares a licence that is not on ALLOWED, the licences compatible with the AGPL-3.0 (plan §10
 * (f)). A new dependency with an unknown or incompatible licence then stops the release build, where somebody reads
 * why, instead of shipping unnoticed.
 *
 * No dependencies of its own: it runs on the Node.js of the image's own build stage and reads only local files.
 */

import { existsSync, mkdirSync, readFileSync, readdirSync, statSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { pathToFileURL } from 'node:url'

// The files a project keeps its licence in. NOTICE files count: Apache-2.0 asks for them to travel with the work.
export const LICENCE_FILE = /^(licen[cs]e|copying|notice|patents|copyright|unlicense|legal)([._-][^/]*)?$/i

// SPDX identifiers whose terms are compatible with shipping inside an AGPL-3.0 work. A new identifier joins this list
// only after somebody has read its terms.
export const ALLOWED = new Set([
  '0BSD', 'AFL-2.1', 'Apache-2.0', 'BlueOak-1.0.0', 'BSD-2-Clause', 'BSD-3-Clause', 'CC-BY-4.0', 'CC0-1.0', 'ISC',
  'LGPL-2.1-or-later', 'LGPL-3.0-only', 'LGPL-3.0-or-later', 'MIT', 'MIT-0', 'MPL-2.0', 'Python-2.0', 'Unlicense',
  'Zlib',
])

// Packages whose package.json does not name an SPDX licence, read by hand. The reason is printed with the entry.
export const NPM_OVERRIDES = {
  'iso-3166-2': { licence: 'MIT', why: 'package.json names no licence; its LICENSE file is the MIT licence' },
  '@dicebear/styles': {
    licence: 'MIT AND CC0-1.0',
    why: 'the code is MIT; the dashboard draws only the Open Peeps style, CC0 1.0 (LICENSE.md lists every style)',
  },
}

// Go modules whose licence file the fingerprints below cannot name, read by hand.
export const GO_OVERRIDES = {}

/**
 * The licence a Go module's licence text names, by the sentences each licence is written with; null when none
 * matches. Apache-2.0 and MPL-2.0 are tested first because their texts quote other licences' sentences.
 */
export function fingerprint(text) {
  const t = text.replace(/\s+/g, ' ')
  if (/Apache License,? Version 2\.0/i.test(t)) return 'Apache-2.0'
  if (/Mozilla Public License,? (Version|v\.?) ?2\.0/i.test(t)) return 'MPL-2.0'
  if (/This is free and unencumbered software released into the public domain/i.test(t)) return 'Unlicense'
  if (/CC0 1\.0 Universal/i.test(t)) return 'CC0-1.0'
  if (/Permission is hereby granted, free of charge, to any person obtaining a copy/i.test(t)) return 'MIT'
  if (/Permission to use, copy, modify, and(\/or)? distribute this software for any purpose/i.test(t)) return 'ISC'
  if (/Redistribution and use in source and binary forms/i.test(t)) {
    return /(Neither the name|names of (its|the) contributors may (not )?be used|name of the copyright holder)/i.test(t)
      ? 'BSD-3-Clause'
      : 'BSD-2-Clause'
  }
  if (/altered source versions must be plainly marked/i.test(t)) return 'Zlib'
  return null
}

/**
 * Whether an SPDX expression is allowed: an OR needs one allowed side, an AND (or WITH, read as AND) needs both.
 * Brackets group. An identifier with a trailing + is read as its -or-later form.
 */
export function allowedExpression(expr) {
  const tokens = String(expr).replace(/[()]/g, (m) => ` ${m} `).trim().split(/\s+/)
  let i = 0
  const primary = () => {
    const tok = tokens[i++]
    if (tok === '(') {
      const v = orExpr()
      i++ // the closing bracket
      return v
    }
    const id = tok?.endsWith('+') ? `${tok.slice(0, -1)}-or-later` : tok
    return ALLOWED.has(id)
  }
  const andExpr = () => {
    let v = primary()
    while (tokens[i] === 'AND' || tokens[i] === 'WITH') {
      const isWith = tokens[i] === 'WITH'
      i++
      if (isWith) {
        i++ // an exception only widens what the licence allows
        continue
      }
      v = primary() && v
    }
    return v
  }
  const orExpr = () => {
    let v = andExpr()
    while (tokens[i] === 'OR') {
      i++
      v = andExpr() || v
    }
    return v
  }
  if (!tokens[0]) return false
  const v = orExpr()
  return v && i === tokens.length
}

// The licence files directly in a folder, sorted, as [name, text].
function licenceFiles(dir) {
  if (!existsSync(dir)) return []
  return readdirSync(dir)
    .filter((n) => LICENCE_FILE.test(n) && statSync(join(dir, n)).isFile())
    .sort()
    .map((n) => [n, readFileSync(join(dir, n), 'utf8')])
}

/**
 * The Go modules vendor/modules.txt names with at least one package vendored (a module with none is not compiled
 * into anything), each with its licence files from the module's own folder in vendor/.
 */
export function goModules(backendDir) {
  const lines = readFileSync(join(backendDir, 'vendor', 'modules.txt'), 'utf8').split('\n')
  const modules = []
  let current = null
  for (const line of lines) {
    const m = /^# (\S+) (\S+)(?: => (\S+)(?: (\S+))?)?$/.exec(line)
    if (m) {
      current = { path: m[1], version: m[4] ?? m[2], replacedBy: m[3] ?? null, packages: 0 }
      modules.push(current)
    } else if (current && line && !line.startsWith('#')) {
      current.packages++
    }
  }
  return modules
    .filter((m) => m.packages > 0)
    .map((m) => ({ ...m, files: licenceFiles(join(backendDir, 'vendor', ...m.path.split('/'))) }))
}

/**
 * The npm packages package-lock.json installs outside the dev tree, each with its licence files, read from the
 * node_modules/ the build installed. An optional package for another platform is not installed and is skipped; any
 * other missing package is an error, because the lockfile and the install disagree.
 */
export function npmPackages(dashboardDir) {
  const lock = JSON.parse(readFileSync(join(dashboardDir, 'package-lock.json'), 'utf8'))
  const seen = new Map()
  const errors = []
  for (const [key, entry] of Object.entries(lock.packages ?? {})) {
    // The root, the workspaces (our own packages, licensed with the rest of pulse-ce) and the links to them.
    if (!key.includes('node_modules/') || entry.link || entry.dev) continue
    const dir = join(dashboardDir, key)
    if (!existsSync(join(dir, 'package.json'))) {
      if (!entry.optional && !entry.devOptional) errors.push(`${key}: in package-lock.json but not installed`)
      continue
    }
    const pkg = JSON.parse(readFileSync(join(dir, 'package.json'), 'utf8'))
    const id = `${pkg.name}@${pkg.version}`
    if (seen.has(id)) continue
    const files = licenceFiles(dir)
    // The prebuilt libvips packages list the libraries built into them, with each one's licence, in the README.
    if (/^@img\/sharp-libvips-/.test(pkg.name) && existsSync(join(dir, 'README.md'))) {
      files.push(['README.md', readFileSync(join(dir, 'README.md'), 'utf8')])
    }
    const declared = typeof pkg.license === 'string' ? pkg.license : pkg.license?.type ?? null
    const author = typeof pkg.author === 'string' ? pkg.author : pkg.author?.name ?? null
    const repository = typeof pkg.repository === 'string' ? pkg.repository : pkg.repository?.url ?? null
    seen.set(id, { name: pkg.name, version: pkg.version, declared, author, repository, files })
  }
  return { packages: [...seen.values()].sort((a, b) => a.name.localeCompare(b.name)), errors }
}

function fence(text) {
  // A fence longer than any run of backticks in the text, so a licence that quotes Markdown cannot close it.
  const longest = Math.max(2, ...(text.match(/`+/g) ?? []).map((s) => s.length))
  return '`'.repeat(longest + 1)
}

function entryMarkdown(title, licence, note, files) {
  let md = `## ${title}\n\nLicence: ${licence}${note ? ` (${note})` : ''}\n\n`
  for (const [name, text] of files) {
    const f = fence(text)
    md += `${name}:\n\n${f}text\n${text.trimEnd()}\n${f}\n\n`
  }
  return md
}

// The SPDX identifiers an expression names, without its operators and brackets.
export function expressionIds(expr) {
  return String(expr)
    .replace(/[()]/g, ' ')
    .split(/\s+/)
    .filter((t) => t && !['AND', 'OR', 'WITH'].includes(t))
    .map((t) => (t.endsWith('+') ? `${t.slice(0, -1)}-or-later` : t))
}

/** Writes the folder and returns { counts, errors }; nothing is written when there is an error. */
export function writeLicences({ out, goDir, npmDir, textsDir, texts = [] }) {
  const standard = new Map()
  if (textsDir) {
    for (const n of readdirSync(textsDir).filter((f) => f.endsWith('.txt')).sort()) {
      standard.set(n.slice(0, -4), readFileSync(join(textsDir, n), 'utf8'))
    }
  }
  const errors = []
  const counts = {}
  const count = (l) => (counts[l] = (counts[l] ?? 0) + 1)
  const docs = {}

  if (goDir) {
    let md = '# Go modules\n\nThe modules the server is built from, with each one\'s licence files.\n\n'
    for (const m of goModules(goDir)) {
      const override = GO_OVERRIDES[m.path]
      const main = m.files.find(([n]) => !/^(notice|patents)/i.test(n))
      const licence = override?.licence ?? (main ? fingerprint(main[1]) : null)
      const title = `${m.path} ${m.version}${m.replacedBy ? ` (built from ${m.replacedBy})` : ''}`
      if (m.files.length === 0) errors.push(`go: ${m.path}: no licence file in vendor/`)
      else if (!licence) errors.push(`go: ${m.path}: its licence text matches no known licence; read it, then add it to GO_OVERRIDES`)
      else if (!allowedExpression(licence)) errors.push(`go: ${m.path}: ${licence} is not on ALLOWED`)
      else {
        count(licence)
        md += entryMarkdown(title, licence, override?.why, m.files)
      }
    }
    docs['go-modules.md'] = md
  }

  if (npmDir) {
    const { packages, errors: npmErrors } = npmPackages(npmDir)
    errors.push(...npmErrors.map((e) => `npm: ${e}`))
    let md = '# npm packages\n\nThe packages the dashboard is built from, with each one\'s licence files.\n\n'
    for (const p of packages) {
      const override = NPM_OVERRIDES[p.name]
      const licence = override?.licence ?? p.declared
      const title = `${p.name} ${p.version}`
      if (!licence || /^SEE LICEN[CS]E/i.test(licence)) errors.push(`npm: ${title}: names no SPDX licence; read it, then add it to NPM_OVERRIDES`)
      else if (!allowedExpression(licence)) errors.push(`npm: ${title}: ${licence} is not on ALLOWED`)
      else if (p.files.length === 0) {
        // The package ships no licence file: keep the standard text of what it names, with who it names.
        const missing = expressionIds(licence).filter((id) => !standard.has(id))
        if (missing.length) {
          errors.push(`npm: ${title}: ships no licence file, and --texts has no standard text for ${missing.join(', ')}`)
        } else {
          count(licence)
          const by = [p.author && `author: ${p.author}`, p.repository && `repository: ${p.repository}`].filter(Boolean)
          const note = `the package ships no licence file; texts.md holds the standard text of ${expressionIds(licence).join(' and ')}${by.length ? `; ${by.join('; ')}` : ''}`
          md += entryMarkdown(title, licence, override?.why ? `${override.why}; ${note}` : note, [])
        }
      } else {
        count(licence)
        md += entryMarkdown(title, licence, override?.why, p.files)
      }
    }
    docs['npm-packages.md'] = md
  }

  const kept = []
  for (const spec of texts) {
    const at = spec.indexOf('=')
    const [name, file] = at > 0 ? [spec.slice(0, at), spec.slice(at + 1)] : [null, null]
    if (!name || !existsSync(file)) {
      errors.push(`text: ${spec}: expected <name>=<existing file>`)
      continue
    }
    kept.push([name, readFileSync(file, 'utf8')])
  }
  if (kept.length || standard.size) {
    let md =
      '# Licence texts\n\nThe standard text of each licence the entries above and THIRD-PARTY-NOTICES.md name, from ' +
      'SPDX\'s licence list, then the licences of the tools the image is built with.\n\n'
    for (const [id, text] of standard) md += entryMarkdown(id, id, null, [[`${id}.txt`, text]])
    for (const [name, text] of kept) md += entryMarkdown(name, name, null, [['text', text]])
    docs['texts.md'] = md
  }

  if (errors.length) return { counts, errors }
  mkdirSync(out, { recursive: true })
  const summary = Object.entries(counts)
    .sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]))
    .map(([l, n]) => `- ${l}: ${n}`)
    .join('\n')
  writeFileSync(
    join(out, 'README.md'),
    '# Licences\n\nThe licence texts of the work built into this image, written when the image was built. ' +
      'THIRD-PARTY-NOTICES.md, at the root of the source repository, describes the rest.\n\n' +
      Object.keys(docs).map((f) => `- ${f}`).join('\n') +
      `\n\nModules and packages by licence:\n\n${summary}\n`,
  )
  for (const [file, md] of Object.entries(docs)) writeFileSync(join(out, file), md)
  return { counts, errors }
}

function main(argv) {
  const opts = { texts: [] }
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i]
    if (a === '--out') opts.out = argv[++i]
    else if (a === '--go') opts.goDir = argv[++i]
    else if (a === '--npm') opts.npmDir = argv[++i]
    else if (a === '--texts') opts.textsDir = argv[++i]
    else if (a === '--text') opts.texts.push(argv[++i])
    else {
      console.error(`third-party-licenses: unknown argument ${a}`)
      return 2
    }
  }
  if (!opts.out || (!opts.goDir && !opts.npmDir)) {
    console.error(
      'usage: third-party-licenses.mjs --out <folder> [--go <backend>] [--npm <dashboard>] [--texts <folder>] [--text <name>=<file>]...',
    )
    return 2
  }
  const { counts, errors } = writeLicences(opts)
  if (errors.length) {
    for (const e of errors) console.error(`third-party-licenses: ${e}`)
    console.error(`third-party-licenses: ${errors.length} problem(s), nothing written`)
    return 1
  }
  const total = Object.values(counts).reduce((a, b) => a + b, 0)
  console.log(`third-party-licenses: ${total} modules and packages in ${opts.out}`)
  return 0
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? '').href) process.exit(main(process.argv.slice(2)))
