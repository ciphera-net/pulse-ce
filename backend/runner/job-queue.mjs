// One job at a time, with one lane that may go ahead of the others (16-11-2026).
//
// server.mjs used to serialise through a single promise chain: strict arrival order. That is still
// the rule for Lighthouse runs, captures and prints. An install check (/verify) is a person waiting
// on a settings page for about 20 seconds, while a manual Performance check queues six Lighthouse
// runs of half a minute each, so in arrival order a check could wait three minutes for nothing.
//
// So /verify takes the PRIORITY lane: it starts as soon as the job IN FLIGHT ends, ahead of every
// job still waiting. It never runs BESIDE another job. Two Chromes at once on this pod would put
// each other's CPU into a Lighthouse run's timings, which is property 1 of server.mjs and the
// reason this queue exists at all.

export function createJobQueue() {
  const lanes = { priority: [], normal: [] }
  let running = false
  let depth = 0

  function pump() {
    if (running) return
    const next = lanes.priority.shift() || lanes.normal.shift()
    if (!next) return
    running = true
    let result
    try {
      result = Promise.resolve(next.fn())
    } catch (err) {
      result = Promise.reject(err)
    }
    result.then(next.resolve, next.reject).finally(() => {
      running = false
      pump()
    })
  }

  /**
   * Runs fn when it is its turn and settles with fn's result. One failing job never blocks the next.
   * @param {() => Promise<any>} fn
   * @param {{ priority?: boolean }} [opts]
   */
  function enqueue(fn, { priority = false } = {}) {
    depth++
    return new Promise((resolve, reject) => {
      lanes[priority ? 'priority' : 'normal'].push({ fn, resolve, reject })
      pump()
    }).finally(() => {
      depth--
    })
  }

  return {
    enqueue,
    /** Jobs waiting or running: observability only (healthz). */
    get depth() {
      return depth
    },
  }
}
