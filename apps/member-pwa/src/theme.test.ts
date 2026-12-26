import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { DARK_THEME, DEFAULT_THEME, applyTheme, loadTheme, prefersDark } from './theme'

function stubScheme(dark: boolean) {
  vi.stubGlobal('matchMedia', (query: string) => ({
    matches: query === '(prefers-color-scheme: dark)' ? dark : false,
    media: query,
    addEventListener: () => {},
    removeEventListener: () => {},
  }))
}

function stubThemeFetch(file: unknown, ok = true) {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify(file), {
    status: ok ? 200 : 404,
    headers: { 'content-type': 'application/json' },
  })))
}

afterEach(() => vi.unstubAllGlobals())

beforeEach(() => {
  document.documentElement.removeAttribute('style')
  delete document.documentElement.dataset.colorScheme
})

describe('theme loading', () => {
  it('applies the light defaults and exposes the scheme', async () => {
    stubScheme(false)
    stubThemeFetch({})
    const theme = await loadTheme('demo-pfa')
    expect(theme).toEqual(DEFAULT_THEME)
    expect(document.documentElement.dataset.colorScheme).toBe('light')
    expect(document.documentElement.style.getPropertyValue('--accent')).toBe(DEFAULT_THEME.accent)
  })

  it('flips to the dark palette when the OS prefers dark', async () => {
    stubScheme(true)
    stubThemeFetch({})
    expect(prefersDark()).toBe(true)
    const theme = await loadTheme('demo-pfa')
    expect(theme).toEqual(DARK_THEME)
    expect(document.documentElement.dataset.colorScheme).toBe('dark')
    expect(theme.bg).not.toBe(DEFAULT_THEME.bg)
  })

  it('tenant overrides always win, even in dark mode', async () => {
    stubScheme(true)
    stubThemeFetch({ tenants: { acme: { accent: '#005522', bg: '#123456' } } })
    const theme = await loadTheme('acme')
    expect(theme.accent).toBe('#005522')
    expect(theme.bg).toBe('#123456')
    // Untouched tokens still flip dark.
    expect(theme.ink).toBe(DARK_THEME.ink)
    expect(theme.surface).toBe(DARK_THEME.surface)
  })

  it('falls back to defaults when theme.json is missing', async () => {
    stubScheme(false)
    vi.stubGlobal('fetch', vi.fn(async () => { throw new Error('offline') }))
    const theme = await loadTheme('demo-pfa')
    expect(theme).toEqual(DEFAULT_THEME)
  })

  it('applyTheme writes every token as a CSS custom property', () => {
    applyTheme(DEFAULT_THEME)
    const style = document.documentElement.style
    expect(style.getPropertyValue('--bg')).toBe(DEFAULT_THEME.bg)
    expect(style.getPropertyValue('--accent-ink')).toBe(DEFAULT_THEME['accent-ink'])
    expect(style.getPropertyValue('--ok-soft')).toBe(DEFAULT_THEME['ok-soft'])
  })
})
