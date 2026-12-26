# UX — Native Mobile (apps/member_flutter)

Mobile UX track for the PFAEngine member app. This document records the
design system, the human-centered behavior baked into the app, and what
still needs CI/device verification.

## Design system (`lib/theme.dart`)

Tokens mirror the member PWA (`apps/member-pwa/src/index.css`): a warm,
low-saturation neutral ramp (#F7F4EE background, #FFFFFF surface, #2E2A24
ink, terracotta accent #A65A3A), 4dp spacing scale, radius sm/md/lg =
8/12/20dp (PWA cards are 1.25rem), and motion durations fast/medium/slow =
150/300/500ms with `easeOutCubic` / `easeInOutCubic`.

One deliberate deviation from the PWA: secondary text ("muted") is
**#6F675C, not the PWA's #8A8177** — #8A8177 on #F7F4EE only reaches a
3.5:1 contrast ratio (fails WCAG AA); #6F675C reaches 5.1:1. All text
color pairs in both light and dark themes are asserted ≥ 4.5:1 in
`test/ux_test.dart` (computed WCAG ratios, not eyeballing).

* Light + dark themes: `buildLightTheme` / `buildDarkTheme`
  (`ThemeMode.system`). Tenants still inject only brand colors via
  `TenantTheme` (PLT-14); surfaces/typography/motion stay consistent.
* Material 3 throughout. Route transitions use `PageTransitionsTheme`
  (zoom on Android/desktop, native swipe-back on iOS/macOS).
* Buttons have ≥ 48dp minimum touch targets (theme-level, no per-screen
  exceptions).

## Motion & feel

* **Hero**: the dashboard RSA balance card flies into the statement
  detail screen (shared tag `rsa-balance-card`).
* **Implicit animation**: the balance counts up/down with
  `TweenAnimationBuilder` on every refresh instead of snapping.
* **Skeleton shimmer** (`lib/ux/skeleton.dart`) replaces spinners on
  dashboard, contributions, funds, statements, and news; it honors the OS
  reduce-motion setting (static blocks when `disableAnimations` is set).
* **Pull-to-refresh** exists on every list screen: dashboard, grow,
  funds, family, contributions, statements (via period change), news,
  support, transfer tracking (re-polls the loaded timeline), projection
  (re-runs the current inputs).
* **Haptics** (`lib/ux/haptics.dart`): light impact on successful
  payments/saves, selection ticks on chips/tabs, medium impact on sign
  out. All routed through one class so the **Settings → Haptic feedback**
  toggle silences everything app-wide.

## Human-centered states

`lib/ux/states.dart` provides shared `StateView`s (empty / offline /
error) with plain-language copy in the app's English+Pidgin voice and a
real retry action — no dead controls, no raw exception strings as the
primary UI. `OfflineBanner` annotates stale-but-shown data with its
capture time.

## Offline-first

* Last-good-response cache (`lib/api/cache.dart`) for dashboard and
  statements, re-served with a staleness banner. The policy decision
  (`decideSwr`, `isStale`, 15-minute freshness window) lives in
  `lib/api/intent_queue.dart` and is unit-tested.
* **Queued top-up intent** (`TopUpIntentQueue`): POST
  `/api/v1/contributions/instant` is a money movement with **no
  idempotency key in the API contract**, so the app never auto-retries
  it. When the transport reports `OfflineException` (request never
  completed), the member is offered "Save for later"; the intent is
  replayed only by the member pressing the real submit button again —
  exact same `{member_id, amount_kobo, rail}` payload as the contract.
  The dashboard surfaces the pending intent with a "Finish am" banner
  that pre-fills the top-up form. A second save replaces the first (the
  member always finishes the last thing they asked for).

## Security UX (biometric lock seam)

* `lib/security/bio_gate.dart` — abstract `BioGate` + `NoOpBioGate`
  default + pure `shouldRequireLock` rule + `BiometricLockScreen`
  (auto-prompts on show, offers "Sign out instead", never a dead end).
  The lock engages on app start **and on resume** (lifecycle observer),
  only when the member opted in AND the device can authenticate — the
  member can never be locked out by a device without biometrics.
* `lib/security/local_auth_gate.dart` — the ONLY file importing
  `local_auth` (added to `pubspec.yaml` as `local_auth: ^2.3.0`).
  Removing the plugin = swapping one line in `main.dart` back to
  `const NoOpBioGate()`; the rest of the app depends only on the
  abstraction. Biometric enroll with device-credential fallback
  (`biometricOnly: false`).
* Settings toggle verifies device capability before enabling and explains
  in plain language if the phone has no biometric set up.

## Accessibility

* WCAG AA contrast asserted in tests (see Design system).
* OS text scaling honored but clamped to 0.85–1.30 at the app root
  (`clampTextScaler`) so fixed-height rows never clip while low-vision
  members still get larger text.
* `Semantics` labels on the balance figure, chart (`ProjectionScreen`
  bars carry tooltips + a summary label), offline banner is a live
  region, decorative check icons carry `semanticLabel`s.
* 48dp minimum touch targets; focus order follows visual order
  (single-column `ListView` layouts); full-screen states are reachable
  and readable.

## Verified

* `flutter pub get` — resolves cleanly, including the new `local_auth`
  (pubspec.lock updated).
* `flutter analyze` — 0 errors, 0 warnings. Remaining infos: the
  framework deprecates `package:flutter/material.dart` in favor of the
  new `material_ui` package (post-3.47); migrating is a deliberate
  follow-up, not done in this pass.
* `flutter test` — **47/47 passing** (30 pre-existing + 17 new in
  `test/ux_test.dart` covering haptic gating, SWR policy, intent queue
  round-trip, bio-gate logic + lock screen flow, settings persistence,
  AA contrast, button sizes, text-scaler clamp).
* `flutter build web --release` — compiles cleanly.

## Needs CI / device verification

* `flutter build apk` / `flutter build ios` — not run here (no Android/
  Xcode toolchain in the authoring sandbox). CI should build both.
* `local_auth` on real devices: Face ID / fingerprint enrollment paths,
  and the lock-on-resume behavior with `stickyAuth`.
* Haptic intensity on hardware (values chosen: `lightImpact` success,
  `selectionClick` select, `mediumImpact` warning).
* Hero flight + shimmer smoothness on low-end Android (target: Tecno/
  Itel-class devices) — profile with `--profile` build.

## Known limitations

* The biometric lock is per-app-launch/resume; there is no idle timeout
  (deliberate — documented for a future hardening pass).
* The top-up queue holds one intent by design; multi-intent history is a
  backend feature (needs an idempotency key in the API contract first).
* Migration off deprecated `package:flutter/material.dart` to
  `material_ui` is pending across the whole app.
