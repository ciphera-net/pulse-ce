/// <reference lib="webworker" />
// Web Worker for PoW solving.
// This file exists for editor intellisense only — the actual worker runs from
// the inlined string in pow.ts (WORKER_SOURCE). It is NOT imported at runtime.

self.onmessage = async (e: MessageEvent<{ seed: string; difficulty: number }>) => {
  const { seed, difficulty } = e.data
  const prefix = '0'.repeat(difficulty)
  const encoder = new TextEncoder()
  let nonce = 0

  while (nonce <= 5000000) {
    const nonceStr = nonce.toString()
    const buffer = encoder.encode(seed + nonceStr)
    const hashBuffer = await crypto.subtle.digest('SHA-256', buffer)
    const hashArray = new Uint8Array(hashBuffer)
    const hashHex = Array.from(hashArray)
      .map(b => b.toString(16).padStart(2, '0'))
      .join('')

    if (hashHex.startsWith(prefix)) {
      self.postMessage({ nonce: nonceStr })
      return
    }
    nonce++
  }

  self.postMessage({ error: 'PoW solution not found' })
}
