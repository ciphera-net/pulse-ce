import { describe, expect, it } from 'vitest'
import { render, waitFor } from '@testing-library/react'
import { Avatar } from './Avatar'

describe('<Avatar>', () => {
  it('shows a same-size placeholder, then the round avatar', async () => {
    const { container } = render(<Avatar seed="u-1" size={28} />)
    const first = container.firstElementChild as HTMLElement
    expect(first.style.width).toBe('28px')
    await waitFor(() => expect(container.querySelector('img')).not.toBeNull())
    const img = container.querySelector('img') as HTMLImageElement
    expect(img.getAttribute('src')!.startsWith('data:image/svg+xml')).toBe(true)
    expect(img.width).toBe(28)
    expect(img.style.borderRadius).toBe('9999px')
    expect(img.getAttribute('alt')).toBe('')
  })

  it('redraws when the seed changes', async () => {
    const { container, rerender } = render(<Avatar seed="u-1" />)
    await waitFor(() => expect(container.querySelector('img')).not.toBeNull())
    const a = container.querySelector('img')!.getAttribute('src')
    rerender(<Avatar seed="u-2" />)
    await waitFor(() => expect(container.querySelector('img')!.getAttribute('src')).not.toBe(a))
  })
})
