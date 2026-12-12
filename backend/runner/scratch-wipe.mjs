// Empty scratch space when the process starts (05-12-2026; an internal note,
// notes). A runner that loads pages strangers chose exits after a number of jobs so that Kubernetes starts a fresh
// container (the scan's review C7), but /tmp and /dev/shm are emptyDir volumes, which live with the POD: the fresh
// container would start on whatever the last one left there (a Chrome profile a killed job did not remove, a file a
// page got written). With RUNNER_WIPE_TMP=1 the process empties both before it does anything else, when nothing else
// in the container uses them. Set by the picture runner's manifest (Infra picture-runner.yaml, since 05-12-2026) and the
// scan runner's (scan-runner.yaml, since 10-12-2026).

import { readdirSync, rmSync } from 'node:fs'
import { join } from 'node:path'

export const SCRATCH_DIRS = ['/tmp', '/dev/shm']

/** RUNNER_WIPE_TMP=1 exactly: anything else leaves the directories alone. */
export function wipeRequested(env) {
  return env.RUNNER_WIPE_TMP === '1'
}

/**
 * Empties each directory, never the directory itself (it is a mount point), and answers how many entries went. A
 * symbolic link goes as a link: what it points at is left alone. A directory that does not exist is skipped; an entry
 * that cannot be removed throws, so the process does not start on scratch space it could not clear.
 */
export function wipeScratch(dirs = SCRATCH_DIRS) {
  let removed = 0
  for (const dir of dirs) {
    let names
    try {
      names = readdirSync(dir)
    } catch (err) {
      if (err && err.code === 'ENOENT') continue
      throw err
    }
    for (const name of names) {
      rmSync(join(dir, name), { recursive: true, force: true })
      removed++
    }
  }
  return removed
}
