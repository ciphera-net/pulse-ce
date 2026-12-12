/**
 * Proof of Work solver for Ciphera Captcha
 * Solves SHA-256 based PoW challenges
 *
 * Runs in a Web Worker when available (non-blocking UI), falls back to the
 * main thread for SSR and environments without Worker support.
 */

// * Worker source inlined as a string so that this shared library has no
// * bundler-specific worker file references. The consuming app's bundler
// * (webpack / vite / turbopack) does not need any special worker config.
const WORKER_SOURCE = `
self.onmessage = async function(e) {
  var seed = e.data.seed;
  var difficulty = e.data.difficulty;
  var prefix = '0'.repeat(difficulty);
  var encoder = new TextEncoder();
  var nonce = 0;

  while (nonce <= 5000000) {
    var nonceStr = nonce.toString();
    var buffer = encoder.encode(seed + nonceStr);
    var hashBuffer = await crypto.subtle.digest('SHA-256', buffer);
    var hashArray = new Uint8Array(hashBuffer);
    var hashHex = Array.from(hashArray).map(function(b) {
      return b.toString(16).padStart(2, '0');
    }).join('');

    if (hashHex.startsWith(prefix)) {
      self.postMessage({ nonce: nonceStr });
      return;
    }
    nonce++;
  }

  self.postMessage({ error: 'PoW solution not found' });
};
`

function solvePoWInWorker(seed: string, difficulty: number): Promise<string> {
  return new Promise((resolve, reject) => {
    const blob = new Blob([WORKER_SOURCE], { type: 'application/javascript' })
    const url = URL.createObjectURL(blob)
    const worker = new Worker(url)

    worker.onmessage = (e: MessageEvent<{ nonce?: string; error?: string }>) => {
      worker.terminate()
      URL.revokeObjectURL(url)
      if (e.data.error) {
        reject(new Error(e.data.error))
      } else {
        resolve(e.data.nonce as string)
      }
    }

    worker.onerror = () => {
      worker.terminate()
      URL.revokeObjectURL(url)
      reject(new Error('Worker error'))
    }

    worker.postMessage({ seed, difficulty })
  })
}

async function solvePoWMainThread(seed: string, difficulty: number): Promise<string> {
  let nonce = 0
  const encoder = new TextEncoder()
  const prefix = '0'.repeat(difficulty)

  while (true) {
    const nonceStr = nonce.toString()
    // * The backend constructs data as: seed + nonce
    const buffer = encoder.encode(seed + nonceStr)
    const hashBuffer = await crypto.subtle.digest('SHA-256', buffer)
    const hashArray = Array.from(new Uint8Array(hashBuffer))
    const hashHex = hashArray.map(b => b.toString(16).padStart(2, '0')).join('')

    if (hashHex.startsWith(prefix)) {
      return nonceStr
    }

    nonce++
    if (nonce > 5000000) {
      // * Safety break
      throw new Error('PoW solution not found')
    }
  }
}

export async function solvePoW(seed: string, difficulty: number): Promise<string> {
  // * Try Web Worker first for non-blocking UI
  if (typeof Worker !== 'undefined' && typeof URL !== 'undefined' && typeof Blob !== 'undefined') {
    try {
      return await solvePoWInWorker(seed, difficulty)
    } catch {
      // * Fall back to main thread if Worker fails (e.g. CSP blocking blob URLs)
    }
  }
  return solvePoWMainThread(seed, difficulty)
}
