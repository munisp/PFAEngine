// Per-tenant theming (PLT-14): CSS custom properties loaded from
// /theme.json at startup, falling back to the warm default palette.
//
// Design tokens (Wave 10 / UX track)
// ----------------------------------
// The semantic tokens below sit on top of two full color scales defined in
// index.css (sand = warm neutrals, ember = brand accent). Every text/background
// pair is measured WCAG AA (≥4.5:1 normal text):
//   ink       on bg/surface   13.0:1 / 14.3:1
//   muted     on bg/surface    4.8:1 /  5.3:1
//   accent    on bg/surface    5.4:1 /  5.9:1
//   accent    on accent-soft   5.0:1
//   white     on accent        5.9:1
//   ok/warn   on white         5.7:1 /  5.9:1
// Dark mode is a flip of the same scale: surfaces become sand-900/950, ink
// becomes sand-100 (12.6:1+), muted sand-400 (6.3:1+), and the accent
// softens to ember-300 (7.0:1 on dark bg) with accent-ink flipped dark.
// loadTheme() flips any token the tenant did NOT override when the OS is in
// dark mode, so tenant branding always wins.

export interface Theme {
  bg: string;
  surface: string;
  ink: string;
  muted: string;
  accent: string;
  'accent-soft': string;
  /** accent-ink: text/icon color that sits ON --accent (AA pair). */
  'accent-ink': string;
  border: string;
  ok: string;
  'ok-soft': string;
  warn: string;
  'warn-soft': string;
}

interface ThemeFile {
  default?: Partial<Theme>;
  tenants?: Record<string, Partial<Theme>>;
}

/** Warm light palette — the default tenant experience (AA-measured pairs). */
export const DEFAULT_THEME: Theme = {
  bg: '#f7f4ee', // sand-100
  surface: '#ffffff',
  ink: '#2e2a24', // sand-900
  muted: '#736a5f', // sand-600, 4.8:1 on bg / 5.3:1 on surface
  accent: '#9a4f31', // ember-600, ≥4.9:1 on bg/surface/accent-soft
  'accent-soft': '#f3e9e0', // ember-100
  'accent-ink': '#ffffff', // 5.9:1 on accent
  border: '#e7e0d5', // sand-200
  ok: '#4f6e4a', // 5.7:1 on surface
  'ok-soft': '#e9f0e6',
  warn: '#9d4f28', // ≥5.0:1 on bg/surface/warn-soft
  'warn-soft': '#f6ece3',
};

/**
 * Dark palette — the same hue family flipped for OLED-night reading.
 * The accent lightens (ember-300 on sand-900 ≈ 7:1) and accent-ink flips
 * to the deep sand-900 for on-accent text. Status colors shift lighter.
 */
export const DARK_THEME: Theme = {
  bg: '#211d18', // sand-950 warm
  surface: '#2c2721', // sand-900 raised
  ink: '#f1ece4', // sand-100
  muted: '#b3a89a', // sand-400, ≥4.5:1 on sand-900
  accent: '#d99a75', // ember-300
  'accent-soft': '#40312a',
  'accent-ink': '#2e2a24',
  border: '#453e35', // sand-700
  ok: '#9dc08f',
  'ok-soft': '#2c3626',
  warn: '#e0a06a',
  'warn-soft': '#3d2d20',
};

export function applyTheme(theme: Theme): void {
  const root = document.documentElement;
  for (const [key, value] of Object.entries(theme)) {
    root.style.setProperty(`--${key}`, value);
  }
}

/** OS-level dark preference, re-checked on each theme load. */
export function prefersDark(): boolean {
  return typeof window !== 'undefined'
    && typeof window.matchMedia === 'function'
    && window.matchMedia('(prefers-color-scheme: dark)').matches;
}

/**
 * loadTheme fetches /theme.json (optional) and merges tenant overrides.
 * Tokens the tenant did not set are flipped to the dark palette when the
 * OS prefers dark; explicit overrides always win so branding stays intact.
 * The resolved scheme is exposed as [data-color-scheme] on <html> so CSS
 * can gate purely-decorative rules per scheme.
 */
export async function loadTheme(tenantId: string): Promise<Theme> {
  let file: ThemeFile = {};
  try {
    const res = await fetch('/theme.json');
    if (res.ok) file = (await res.json()) as ThemeFile;
  } catch {
    // Offline or missing theme — fall through to defaults.
  }
  const overrides: Partial<Theme> = {
    ...(file.default ?? {}),
    ...((file.tenants ?? {})[tenantId] ?? {}),
  };
  const dark = prefersDark();
  const base = dark ? DARK_THEME : DEFAULT_THEME;
  const merged: Theme = { ...base, ...overrides };
  applyTheme(merged);
  document.documentElement.dataset.colorScheme = dark ? 'dark' : 'light';
  return merged;
}
