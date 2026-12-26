import { fireEvent, render, screen } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  EmptyState,
  ErrorState,
  OfflineBanner,
  Skeleton,
  SkeletonBalance,
  haptic,
  prefersReducedMotion,
  useReducedMotion,
} from './ui'

function stubMatchMedia(matches: boolean) {
  const listeners: ((e: MediaQueryListEvent) => void)[] = []
  vi.stubGlobal('matchMedia', (query: string) => ({
    matches,
    media: query,
    addEventListener: (_: string, cb: (e: MediaQueryListEvent) => void) => listeners.push(cb),
    removeEventListener: () => {},
    addListener: () => {},
    removeListener: () => {},
    onchange: null,
    dispatchEvent: () => true,
  } as unknown as MediaQueryList))
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('Skeleton loaders', () => {
  it('renders an aria-hidden shimmer block', () => {
    const { container } = render(<Skeleton className="skel-line" />)
    const el = container.querySelector('.skel')
    expect(el).toBeTruthy()
    expect(el?.getAttribute('aria-hidden')).toBe('true')
  })

  it('SkeletonBalance renders amount-shaped placeholders', () => {
    const { container } = render(<SkeletonBalance />)
    expect(container.querySelector('.skel-amount')).toBeTruthy()
    expect(container.querySelectorAll('.skel').length).toBeGreaterThan(2)
  })
})

describe('ErrorState', () => {
  it('renders human copy with an alert role and a working retry', () => {
    const onRetry = vi.fn()
    render(<ErrorState locale="en" body="Please check your connection and try again." onRetry={onRetry} />)
    expect(screen.getByRole('alert')).toBeTruthy()
    expect(screen.getByText('Something didn’t work')).toBeTruthy()
    // Raw technical errors must never leak through.
    expect(screen.queryByText(/TypeError|fetch failed|undefined/)).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
    expect(onRetry).toHaveBeenCalledOnce()
  })

  it('renders Pidgin copy for pcm', () => {
    render(<ErrorState locale="pcm" />)
    expect(screen.getByText('Something no work')).toBeTruthy()
  })
})

describe('EmptyState', () => {
  it('renders title, body and an optional action', () => {
    const onAction = vi.fn()
    render(
      <EmptyState
        locale="en"
        title="Nothing here yet"
        body="When something arrives it will show here."
        actionLabel="Refresh"
        onAction={onAction}
      />,
    )
    expect(screen.getByRole('status')).toBeTruthy()
    expect(screen.getByText('Nothing here yet')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    expect(onAction).toHaveBeenCalledOnce()
  })
})

describe('OfflineBanner', () => {
  it('announces itself politely', () => {
    render(<OfflineBanner locale="en" />)
    expect(screen.getByRole('status')).toBeTruthy()
    expect(screen.getByText(/offline/i)).toBeTruthy()
  })
})

describe('haptic', () => {
  it('calls navigator.vibrate where supported and stays silent otherwise', () => {
    const vibrate = vi.fn()
    Object.defineProperty(window.navigator, 'vibrate', { value: vibrate, configurable: true })
    haptic([10, 40, 10])
    expect(vibrate).toHaveBeenCalledWith([10, 40, 10])
    // No vibrate support → no throw.
    Object.defineProperty(window.navigator, 'vibrate', { value: undefined, configurable: true })
    expect(() => haptic()).not.toThrow()
  })
})

describe('reduced motion', () => {
  function Probe() {
    const reduced = useReducedMotion()
    return <span data-testid="reduced">{String(reduced)}</span>
  }

  it('is false by default and true when the OS asks for reduced motion', () => {
    expect(prefersReducedMotion()).toBe(false)
    stubMatchMedia(true)
    expect(prefersReducedMotion()).toBe(true)
    render(<Probe />)
    expect(screen.getByTestId('reduced').textContent).toBe('true')
  })
})
