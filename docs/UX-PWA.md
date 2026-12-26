# Member PWA — UX & Design System (UX-PWA)

This document describes the member-PWA (`apps/member-pwa`) design system and
the human-centered interaction patterns shipped in the UX pass. Everything
here is implemented and tested; there is no aspirational vapor.

## 1. Design tokens

Tokens live in two layers:

- **`src/theme.ts`** — semantic color tokens (`--bg`, `--ink`, `--accent`,
  `--accent-ink`, `--ok`, `--warn`, …) with `DEFAULT_THEME` (light) and
  `DARK_THEME` (dark). Tenants override via `/theme.json`; the merge in
  `loadTheme()` flips to dark only for tokens the tenant did **not** set, so
  branding always wins. The resolved scheme is exposed as
  `[data-color-scheme]` on `<html>`.
- **`src/index.css`** — the full token set:
  - **Color scales**: warm `sand` neutrals (50–950) + `ember` brand accent
    (100/300/600), resolved through the semantic tokens above.
  - **Spacing** (`--space-1`…`--space-12`, 4px base), **radius**
    (`sm`…`xl`, `pill`), **elevation** (`--elev-1`…`--elev-3`, warm soft
    shadows), **motion** (`--dur-fast/base/slow`, `--ease-out/spring`),
    **typography ramp** (`--text-xs`…`--text-display`), `--touch-target: 44px`.

### Contrast (measured, WCAG AA)

| Pair | Ratio |
| --- | --- |
| ink on bg / surface (light) | 13.0:1 / 14.3:1 |
| muted on bg / surface (light) | 4.8:1 / 5.3:1 |
| accent on bg / surface / accent-soft | 5.4:1 / 5.9:1 / 5.0:1 |
| accent-ink (white) on accent (primary buttons) | 5.9:1 |
| ok / warn on white | 5.7:1 / 5.9:1 |
| dark scheme: ink / muted / accent on dark surfaces | 12.6:1+ / 6.3:1+ / 7.0:1 |

### Typography: the balance is the hero

Pension balances use `--font-display` (`ui-rounded` → system stack) with
`tabular-nums lining-nums`, 2.6–3rem, tight tracking. All money stays
integer kobo → `formatNaira` (₦), cents → `formatUsd` ($, never converted).

### Dark mode

Dark is a *flip of the same scale*, not a second design: sand-950/900
surfaces, sand-100 ink, ember-300 accent (7:1 on dark) with dark
accent-ink. `prefers-color-scheme` is honored end-to-end: theme tokens,
`theme-color` meta (light/dark media queries), the offline fallback page,
and `color-scheme: light dark` for native form controls.

## 2. Motion & micro-interactions

- **View transitions**: the active view remounts inside `.stage.view-enter`
  (keyed by view id) and rises in (`--dur-slow`, `--ease-out`).
- **Press feedback**: buttons/chips/rails/nav scale down on `:active`
  (`--dur-fast`); primary buttons carry a subtle lift shadow.
- **Skeleton loaders**: `.skel` shimmer blocks shaped like the incoming
  content (balance hero, list lines) replace every spinner; regions are
  marked `aria-busy` and skeletons are `aria-hidden`.
- **Celebrations**: contribution received (TopUp), claim pack complete
  (Claims), liveness recorded (Alive) pop with a spring ease plus a quiet
  `navigator.vibrate([10,40,10])` haptic where supported (Android Chrome;
  no-op elsewhere, never throws).
- **`prefers-reduced-motion: reduce`** collapses every animation/transition
  to 0.01ms and freezes the shimmer (solid placeholder). `useReducedMotion()`
  in `src/ui.tsx` exposes it to JS.
- **Deliberately not optimistic**: balances are never adjusted before the
  service confirms — money correctness beats perceived speed. The
  celebration moment is the safe delight.

## 3. Human-centered states

Every view has a designed **loading** (skeleton), **empty** (friendly copy +
next step via `EmptyState`), **error** (`ErrorState`: human copy, retry
affordance, `role="alert"`) and **offline** treatment. Raw exceptions are
never rendered — all `catch (e) { setErr(String(e)) }` sites were replaced
with `state.error.body` copy. All new copy ships in **en + pcm**
(Nigerian Pidgin) through `src/i18n.ts`.

**Offline**: the service worker keeps network-first `/api` GETs with a
CacheStorage fallback tagged `X-Pwa-Cache: hit`. On top of that,
`readSnapshot`/`writeSnapshot` in `src/api.ts` persist last-known parsed
payloads (member-scoped keys) so read views paint instantly and revalidate
(stale-while-revalidate): Dashboard (existing localStorage snapshot),
Transfers (`pfa.transfer.tracking.<member>.<id>` — snapshot stays visible if
the network fails). I-Am-Alive submissions were already queued locally when
unreachable and report "scheduled".

## 4. Accessibility

- `:focus-visible` warm double ring on every interactive element.
- `aria-current="page"` on the bottom nav; `aria-live="polite"` on balances
  and result cards; `role="status"/"alert"` on banners and states.
- Heading order: brand is the single `<h1>`; page titles are `<h2
  class="page-title">`; card headings `<h3>`.
- Touch targets ≥44px on nav, chips, rails, inputs, primary/secondary buttons.
- Claims completeness uses a real `role="progressbar"` with `aria-valuenow`.
- Chart (Project) keeps the accessible SVG + `<table>` fallback.

## 5. Install UX

`src/install.tsx` captures `beforeinstallprompt`, defers the browser
mini-infobar, and shows a human explainer ("Add PFAEngine to your home
screen — works offline"). "Not now" persists for 30 days
(`pfa.install.dismissed`); the banner never shows when the app is already
installed (standalone display-mode or iOS) and hides on `appinstalled`.

## 6. Files

| Area | Files |
| --- | --- |
| Tokens | `src/theme.ts`, `src/index.css`, `public/theme.json`, `index.html`, `public/offline.html` |
| Primitives | `src/ui.tsx` (skeletons, states, haptics, motion hooks), `src/install.tsx` |
| Copy | `src/i18n.ts` (en + pcm) |
| Deep views | Dashboard, TopUp, Transfers, Claims, Family, Alive, Login (`src/views/*`) |
| Systematic states | Grow, Funds, Home, Learn, Support, News, Forms, Bookings, Performance, Statement, Project, Kyc |
| API | `src/api.ts` — additive `readSnapshot`/`writeSnapshot` only; contract unchanged |
| Tests | `ui.test.tsx`, `install.test.tsx`, `theme.test.ts` + extensions to api/dashboard/topup/transfers tests |
| SW | `public/sw.js` — cache version bumped to `member-pwa-v2` |
