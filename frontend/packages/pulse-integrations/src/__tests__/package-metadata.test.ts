/**
 * Guards the package.json fields that matter for a PUBLIC, Apache-2.0,
 * GitHub-Packages-published package in this ecosystem (pulse-astro,
 * pulse-nuxt, pulse-docusaurus, …) — as opposed to a Private/UNLICENSED
 * sibling like facet, whose package.json this one was scaffolded from.
 *
 * `publishConfig.access: "restricted"` and a missing `sideEffects` both
 * build, lint and test clean, so nothing else would catch either regressing
 * back to facet's private defaults.
 */
import { describe, it, expect } from 'vitest'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import path from 'node:path'

const packageRoot = path.resolve(fileURLToPath(import.meta.url), '../../..')
const pkg = JSON.parse(readFileSync(path.join(packageRoot, 'package.json'), 'utf8'))

describe('package.json (public-package metadata)', () => {
  it('declares the Apache-2.0 license this public package ships', () => {
    expect(pkg.license).toBe('Apache-2.0')
  })

  it('publishes as a public GitHub Packages scope, not facet\'s restricted default', () => {
    expect(pkg.publishConfig.access).toBe('public')
  })

  it('declares no side effects, so consumers can tree-shake unused exports', () => {
    expect(pkg.sideEffects).toBe(false)
  })
})
