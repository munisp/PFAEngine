import { act, fireEvent, render, screen } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import InstallPrompt, { isDismissed } from './install'

function dispatchInstallPrompt(outcome: 'accepted' | 'dismissed' = 'accepted') {
  const ev = new Event('beforeinstallprompt') as Event & {
    prompt: () => Promise<void>;
    userChoice: Promise<{ outcome: 'accepted' | 'dismissed' }>;
  }
  ev.prompt = vi.fn(async () => {})
  ev.userChoice = Promise.resolve({ outcome })
  act(() => {
    window.dispatchEvent(ev)
  })
  return ev
}

afterEach(() => {
  vi.unstubAllGlobals()
})

beforeEach(() => {
  localStorage.clear()
})

describe('InstallPrompt', () => {
  it('shows a human explainer when the browser defers an install prompt', () => {
    render(<InstallPrompt locale="en" />)
    expect(screen.queryByText('Add My Pension to your home screen')).toBeNull()
    dispatchInstallPrompt()
    expect(screen.getByRole('dialog')).toBeTruthy()
    expect(screen.getByText('Add My Pension to your home screen')).toBeTruthy()
    expect(screen.getByText(/works|offline/i)).toBeTruthy()
  })

  it('accept forwards to the deferred native prompt', async () => {
    render(<InstallPrompt locale="en" />)
    const ev = dispatchInstallPrompt()
    fireEvent.click(screen.getByRole('button', { name: 'Add to home screen' }))
    expect(ev.prompt).toHaveBeenCalledOnce()
    await act(async () => Promise.resolve())
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('"Not now" hides the banner and persists dismissal for 30 days', () => {
    render(<InstallPrompt locale="en" />)
    dispatchInstallPrompt()
    fireEvent.click(screen.getByRole('button', { name: 'Not now' }))
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(isDismissed()).toBe(true)
    expect(isDismissed(Date.now() + 31 * 86_400_000)).toBe(false)
    // A fresh mount stays hidden even if the browser offers again.
    render(<InstallPrompt locale="en" />)
    dispatchInstallPrompt()
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('never shows inside an already-installed (standalone) app', () => {
    vi.stubGlobal('matchMedia', (query: string) => ({
      matches: query === '(display-mode: standalone)',
      media: query,
      addEventListener: () => {},
      removeEventListener: () => {},
    }))
    render(<InstallPrompt locale="en" />)
    dispatchInstallPrompt()
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('renders Pidgin copy for pcm', () => {
    render(<InstallPrompt locale="pcm" />)
    dispatchInstallPrompt()
    expect(screen.getByText('Add My Pension to your home screen')).toBeTruthy()
    expect(screen.getByText(/even when network no dey/)).toBeTruthy()
  })
})
