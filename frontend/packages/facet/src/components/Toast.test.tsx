import { describe, it, expect, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { Toast, toast } from './Toast'
import { Toaster } from './Toaster'

vi.mock('sonner', async (importOriginal) => {
  const actual = await importOriginal<typeof import('sonner')>()
  return {
    ...actual,
    toast: {
      ...actual.toast,
      dismiss: vi.fn(),
      custom: vi.fn(),
    },
    Toaster: () => null,
  }
})

describe('toast API shape', () => {
  it('exposes all required methods', () => {
    expect(typeof toast).toBe('function')
    expect(typeof toast.success).toBe('function')
    expect(typeof toast.error).toBe('function')
    expect(typeof toast.warning).toBe('function')
    expect(typeof toast.info).toBe('function')
    expect(typeof toast.loading).toBe('function')
    expect(typeof toast.message).toBe('function')
    expect(typeof toast.promise).toBe('function')
    expect(typeof toast.dismiss).toBe('function')
    expect(typeof toast.custom).toBe('function')
  })
})

describe('Toast component', () => {
  it('renders title and description', () => {
    render(
      <Toast t="test-id-1" title="Upload complete" description="Your file has been saved." type="success" />
    )
    expect(screen.getByText('Upload complete')).toBeTruthy()
    expect(screen.getByText('Your file has been saved.')).toBeTruthy()
  })

  it('renders without description when omitted', () => {
    render(<Toast t="test-id-2" title="Info message" type="info" />)
    expect(screen.getByText('Info message')).toBeTruthy()
  })

  it('accepts a title render function', () => {
    render(<Toast t="test-id-3" title={() => <span>Dynamic title</span>} type="warning" />)
    expect(screen.getByText('Dynamic title')).toBeTruthy()
  })

  it('has rounded-none on the outer container (sharp design)', () => {
    const { container } = render(<Toast t="test-id-4" title="Sharp" type="error" />)
    const outer = container.firstChild as HTMLElement
    expect(outer.className).toContain('rounded-none')
  })

  it('does not have rounded-lg or rounded-xl on any element', () => {
    const { container } = render(<Toast t="test-id-5" title="No rounding" type="success" />)
    expect(container.innerHTML).not.toMatch(/\brounded-lg\b/)
    expect(container.innerHTML).not.toMatch(/\brounded-xl\b/)
    expect(container.innerHTML).not.toMatch(/\brounded-2xl\b/)
  })

  it('does not have backdrop-blur on any element', () => {
    const { container } = render(<Toast t="test-id-6" title="No blur" type="info" />)
    expect(container.innerHTML).not.toMatch(/backdrop-blur/)
  })

  it('is glass (not bg-white or dual light/dark bg)', () => {
    const { container } = render(<Toast t="test-id-7" title="Glass" type="info" />)
    const panel = container.firstElementChild as HTMLElement
    expect(panel.className).toContain('facet-glass')
    expect(panel.className).not.toMatch(/(^|\s)(bg|shadow)-/)
    expect(container.innerHTML).not.toContain('bg-white')
  })

  it('dismiss button has rounded-none (not rounded-sm)', () => {
    const { container } = render(<Toast t="test-id-8" title="Dismissable" type="success" />)
    const button = container.querySelector('button') as HTMLButtonElement
    expect(button.className).toContain('rounded-none')
    expect(button.className).not.toContain('rounded-sm')
  })

  // The stripe is the outer box's first child; the icon's wrapper carries its colour.
  const parts = (container: HTMLElement) => {
    const outer = container.firstChild as HTMLElement
    return {
      stripe: outer.firstElementChild as HTMLElement,
      icon: outer.children[1]!.firstElementChild as HTMLElement,
    }
  }

  it('success takes the primary token for its stripe and icon, never green', () => {
    const { container } = render(<Toast t="test-id-10" title="Saved" type="success" />)
    const { stripe, icon } = parts(container)
    expect(stripe.classList).toContain('bg-primary')
    expect(icon.classList).toContain('text-primary')
    expect(icon.querySelector('svg')).toBeTruthy()
    expect(container.innerHTML).not.toMatch(/green/)
  })

  it('leaves the other variants as they were', () => {
    const expected = {
      error: ['bg-red-500', 'text-red-500'],
      warning: ['bg-amber-500', 'text-amber-500'],
      info: ['bg-blue-500', 'text-blue-500'],
      loading: ['bg-neutral-400', 'text-neutral-500'],
    } as const
    for (const [type, [stripeClass, iconClass]] of Object.entries(expected)) {
      const { container, unmount } = render(
        <Toast t={`test-${type}`} title={type} type={type as keyof typeof expected} />
      )
      const { stripe, icon } = parts(container)
      expect(stripe.classList).toContain(stripeClass)
      expect(icon.classList).toContain(iconClass)
      expect(container.innerHTML).not.toMatch(/\b(bg|text)-primary\b/)
      unmount()
    }
  })

  it('calls sonner dismiss when the dismiss button is clicked', async () => {
    const { toast: sonnerToast } = await import('sonner')
    const user = userEvent.setup()
    render(<Toast t="test-id-9" title="Click dismiss" type="error" />)
    const button = screen.getByRole('button')
    await user.click(button)
    expect(sonnerToast.dismiss).toHaveBeenCalledWith('test-id-9')
  })
})

describe('Toaster component', () => {
  it('renders without error', () => {
    expect(() => render(<Toaster />)).not.toThrow()
  })
})
