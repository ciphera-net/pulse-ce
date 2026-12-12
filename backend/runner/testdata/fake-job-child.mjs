// A stand-in for job-child.mjs, driven by job.kind, for child-job.test.mjs.
// It speaks the same protocol and needs no Chrome or Lighthouse.
import { spawn } from 'node:child_process'

process.once('message', (job) => {
  const send = (msg) => new Promise((r) => process.send(msg, () => r()))
  switch (job.kind) {
    case 'ok':
      send({ type: 'result', result: { echo: job.args, pid: process.pid } }).then(() => process.exit(0))
      break
    case 'fail':
      send({ type: 'error', message: 'navigation failed: net::ERR_CERT_COMMON_NAME_INVALID' }).then(() => process.exit(0))
      break
    case 'ok-with-chrome':
      // Reports a "chrome" pid and still finishes normally: the supervisor must NOT kill it.
      send({ type: 'chrome', pid: job.args[0] })
        .then(() => send({ type: 'result', result: 'done' }))
        .then(() => process.exit(0))
      break
    case 'die':
      // Like an OOM kill mid-run: a chrome pid is known, no answer ever comes.
      send({ type: 'chrome', pid: job.args[0] }).then(() => process.exit(3))
      break
    case 'hang':
      send({ type: 'chrome', pid: job.args[0] })
      setInterval(() => {}, 1000) // never answers, never exits
      break
    case 'die-with-real-group': {
      // A real detached process standing in for Chrome: a group leader, as
      // chrome-launcher spawns it. The supervisor's default killGroup must end it.
      const fake = spawn('sleep', ['30'], { detached: true, stdio: 'ignore' })
      fake.unref()
      send({ type: 'chrome', pid: fake.pid }).then(() => process.exit(1))
      break
    }
    case 'answer-then-linger':
      // Answers, then refuses to exit: the supervisor kills it and still resolves.
      send({ type: 'result', result: 'late' })
      setInterval(() => {}, 1000)
      break
  }
})
