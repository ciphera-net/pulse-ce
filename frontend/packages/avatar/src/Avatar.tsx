import { useEffect, useLayoutEffect, useState, type CSSProperties } from 'react'

type Renderer = typeof import('./render')

// The renderer is loaded once per page and shared by every avatar on it.
let loading: Promise<Renderer> | null = null
let loaded: Renderer | null = null
let reported = false

function loadRenderer(): Promise<Renderer> {
  loading ??= import('./render').then((m) => (loaded = m))
  return loading
}

// Layout effect in the browser, so an already-loaded renderer swaps the
// placeholder before paint (no flash); a plain effect on the server.
const useIsoLayoutEffect = typeof window !== 'undefined' ? useLayoutEffect : useEffect

export interface AvatarProps {
  /** From `personAvatarSeed` or `visitorAvatarSeed` — never an email or a name. */
  seed: string
  /** Width and height in px. */
  size?: number
  className?: string
  /** Empty by default: the name beside the avatar already says who it is. */
  alt?: string
}

/**
 * A round generated avatar. Renders a quiet placeholder of the same size until
 * the renderer chunk arrives (once per page), then the avatar. Styling is
 * inline, so it needs no Tailwind classes from the consuming app.
 */
export function Avatar({ seed, size = 32, className, alt = '' }: AvatarProps) {
  // Always the placeholder on the first render, server and client alike, so
  // hydration never disagrees.
  const [src, setSrc] = useState<string | null>(null)
  useIsoLayoutEffect(() => {
    if (loaded) {
      setSrc(loaded.avatarDataUri(seed))
      return
    }
    let live = true
    loadRenderer().then(
      (m) => { if (live) setSrc(m.avatarDataUri(seed)) },
      (err) => {
        // Decorative, so the placeholder stays — but a failed chunk is said once,
        // never swallowed.
        if (!reported) { reported = true; console.error('facet-avatar: the avatar renderer failed to load', err) }
      },
    )
    return () => { live = false }
  }, [seed])

  const box: CSSProperties = { width: size, height: size, borderRadius: 9999, flex: 'none', display: 'block' }
  if (src) {
    return <img src={src} alt={alt} width={size} height={size} draggable={false} decoding="async" className={className} style={box} />
  }
  return <span aria-hidden="true" data-avatar-placeholder="" className={className} style={{ ...box, background: 'currentColor', opacity: 0.12 }} />
}
