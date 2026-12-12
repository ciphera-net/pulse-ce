// Runs ONE job (a Lighthouse run, a capture, a PDF) in a child process that exits
// when the job is done, and supervises it.
//
// 🔴 WHY A PROCESS PER JOB (PULSE-138, 07-10-2026). Lighthouse used to run inside
// the server process, and V8 does not return a finished run's trace-processing
// memory to the OS. Measured on production: one run of ciphera.net moved the
// server's RSS from 116 MB to 252 MB and it stayed; by morning the process held
// ~700 MB, and the day's heaviest page (a 48 s desktop run) then pushed the pod
// past its 2 Gi limit — OOMKilled at the same hour two days running. A process
// that exits gives every byte back, so the server's baseline stays flat no matter
// how many runs it has done. Audit: an internal note
//
// THE THREE PROPERTIES OF server.mjs STILL HOLD ACROSS THE PROCESS BOUNDARY:
//   1. serialised — the caller still runs this inside the one mutex chain, and
//      this promise settles only once the child has EXITED, so the next job never
//      starts beside a dying one;
//   2. fresh browser per job — unchanged, the child launches and kills it;
//   3. never outlives a wedged run — the child keeps its own timeout + kill-Chrome
//      finally; this file adds an outer deadline, and if the child dies or is
//      killed without answering, it SIGKILLs the Chrome PROCESS GROUP the child
//      reported (chrome-launcher spawns Chrome detached, as a group leader), so an
//      orphaned browser cannot burn CPU under the next measurement.
//
// ⚠️ Chrome's group is killed ONLY when the child did not finish normally. On a
// normal finish the child has already killed it, and the reported PID may since
// have been reused by an unrelated process.

import { fork } from 'node:child_process'

// After the child has answered, how long it may take to exit before it is killed.
// It has nothing left to do but flush the IPC message.
const EXIT_AFTER_ANSWER_MS = 5_000

// Every job process still running, so a server that has to exit (the SIGTERM
// drain's grace ran out) can take its jobs and their browsers with it. fork()
// does NOT kill children when the parent exits: without this, a job — and its
// Chrome — would outlive the server, un-managed, until the kubelet's hard kill.
const live = new Set()

/** How many job processes are running now (0 between jobs). */
export const liveJobCount = () => live.size

/** Kill every running job process and the Chrome group it reported. Synchronous. */
export function killLiveJobs() {
  for (const stop of live) stop()
}

const defaultKillGroup = (pgid) => {
  try {
    process.kill(-pgid, 'SIGKILL')
  } catch (err) {
    // ESRCH: the group is already gone, which is the outcome we wanted.
    if (err && err.code !== 'ESRCH') throw err
  }
}

/**
 * @param {string|URL} modulePath  the child entry (job-child.mjs in production)
 * @param {{kind: string, args: unknown[]}} job
 * @param {{deadlineMs: number, killGroup?: (pgid: number) => void, log?: Function}} opts
 * @returns {Promise<unknown>} the job's result; rejects with the job's own error message,
 *   or with why the child produced none (exit code / signal / deadline)
 */
export function runInChild(modulePath, job, { deadlineMs, killGroup = defaultKillGroup, log = () => {} }) {
  return new Promise((resolve, reject) => {
    // 'advanced' serialisation carries a PDF Buffer and a multi-MB LHR without a
    // JSON round trip. stdout/stderr are inherited so the child's log lines reach
    // the pod log exactly as they did when the code ran in-process.
    const child = fork(modulePath, [], {
      serialization: 'advanced',
      stdio: ['ignore', 'inherit', 'inherit', 'ipc'],
    })

    let chromePgid = null
    let answer = null // { ok: true, result } | { ok: false, message }
    let finished = false
    let exitTimer = null

    const finish = (outcome) => {
      if (finished) return
      finished = true
      live.delete(stopNow)
      clearTimeout(deadline)
      clearTimeout(exitTimer)
      if (outcome.ok) resolve(outcome.result)
      else reject(new Error(outcome.message))
    }

    // Abnormal end: kill whatever browser the child left behind, then report.
    const abandon = (message) => {
      // Once settled, never kill again: the group may be gone and its pid reused.
      if (finished) return
      if (chromePgid !== null) {
        try {
          killGroup(chromePgid)
        } catch (err) {
          log('warn', 'could not kill an abandoned job\'s chrome', { pgid: chromePgid, error: String(err) })
        }
      }
      finish({ ok: false, message })
    }

    const deadline = setTimeout(() => {
      try { child.kill('SIGKILL') } catch { /* already gone */ }
      abandon(`job ${job.kind} exceeded ${deadlineMs} ms and was killed`)
    }, deadlineMs)

    const stopNow = () => {
      try { child.kill('SIGKILL') } catch { /* already gone */ }
      abandon(`job ${job.kind} was killed because the runner is shutting down`)
    }
    live.add(stopNow)

    child.on('message', (msg) => {
      if (!msg || typeof msg !== 'object') return
      if (msg.type === 'chrome' && Number.isInteger(msg.pid)) {
        chromePgid = msg.pid
      } else if (msg.type === 'result') {
        answer = { ok: true, result: msg.result }
      } else if (msg.type === 'error') {
        answer = { ok: false, message: String(msg.message) }
      }
      if (answer && exitTimer === null) {
        // Settle on EXIT, not on the answer, so the next job starts on an idle box.
        exitTimer = setTimeout(() => {
          try { child.kill('SIGKILL') } catch { /* already gone */ }
        }, EXIT_AFTER_ANSWER_MS)
      }
    })

    child.on('error', (err) => {
      try { child.kill('SIGKILL') } catch { /* already gone */ }
      abandon(`job process failed: ${err && err.message ? err.message : err}`)
    })

    child.on('exit', (code, signal) => {
      if (answer) {
        finish(answer)
        return
      }
      // No answer: the child crashed, was OOM-killed, or exited early.
      abandon(`job ${job.kind} process exited without an answer (code ${code}, signal ${signal})`)
    })

    child.send(job)
  })
}
