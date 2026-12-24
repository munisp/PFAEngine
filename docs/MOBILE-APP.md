# Mobile — member Flutter app

`apps/member_flutter` is the member-facing iOS/Android app (one codebase,
§3.1), at feature parity with the member PWA (`apps/member-pwa`).

## Architecture

```
lib/
  main.dart               entry point: auth gate → login | onboarding → MainShell
  session.dart            Session model + persistence (flutter_secure_storage;
                          MemorySessionStore for tests)
  api/
    client.dart           ApiClient — typed gateway client (see below)
    cache.dart            last-good-response cache for offline tolerance
  theme/tenant_theme.dart white-label tenant theming (PLT-14)
  screens/
    login.dart            RSA PIN + phone sign-in (PWA parity)
    onboarding.dart       5-step wizard: details → NIN → BVN → liveness → RSA open
    shell.dart            NavigationBar shell: Home / Grow / Funds / Family / More
    dashboard.dart        balance card, fund badge + unit price, last contribution
    contributions.dart    full contribution history
    statement.dart        quarterly statement + holdings + QR verify code (FR-501)
    claims.dart           fast-track claim pack + benefit application submit
    funds.dart            glidepath status/election/registration + fund performance
    family.dart           next-of-kin nominations (versioned) + G13 staleness nudge
    grow.dart             projection calculator, auto-escalation, round-ups
    projection.dart       "Wetin my pension go be?" — slider/chips → sustainable
                          monthly pension + widget-built bar chart (Wave 9)
    topup.dart            instant PPP top-up: Paystack card / OPay USSD / NIP
                          transfer + EFCC note at ₦5m+ (Wave 9)
    transfer_tracking.dart RSA transfer milestone timeline + ETD countdown (Wave 9)
    support.dart          cases: raise, track SLA, CSAT rating
    updates.dart          category-filtered news feed, pinned first
```

Dashboard (Wave 9): "All my pension money" card (naira RSA + legacy
entitlements + NSITF credit + total; the FCY USD leg is shown separately in
dollars and never converted) and, for diaspora members, a "My dollar
account" card with the source account type (NRNOA/Domiciliary) and the NFIU
reporting note. The one-view and FCY calls are best-effort: the cards hide
silently when the member has no such legs.

## API client (`lib/api/client.dart`)

- Base URL and tenant injected via `--dart-define=API_BASE=… --dart-define=TENANT_ID=…`.
- Headers on every call: `Content-Type: application/json`, `X-Tenant-ID`,
  and `Authorization: Bearer <token>` when the gateway has issued a token.
  The app never sends `X-Actor` headers.
- Error mapping: `401` → `SessionExpiredException` + `onUnauthorized`
  callback (the app drops the session and forces re-login); `422` →
  `ValidationException` with per-field errors; socket/timeout →
  `OfflineException` (screens serve cached data or an offline banner).
- Retry: idempotent GETs retry with exponential backoff on network errors
  and 5xx (default 2 retries); mutations are never retried.
- Money is integer kobo end-to-end; `formatNaira` renders at the edge only.

## Auth model

The OpenAPI surface has no standalone login endpoint; like the PWA, the app
verifies an RSA PIN by reading the member balance under the tenant, then
persists a `Session{memberId, name, phone, tenantId, token?}` in secure
storage. When the gateway/identity rollout starts issuing bearer tokens they
are captured onto the session and attached by `ApiClient`; a later `401`
invalidates the session automatically.

## Offline tolerance

Dashboard and statement screens cache the last good response (secure
storage) and re-render it with a staleness banner ("Offline — saved data
from …") when the network is unreachable. Support/grow screens keep their
last in-memory state on errors (offline-first, PWA parity).

## Build & test

```
flutter pub get
flutter analyze
flutter test            # 30 tests: API client unit + widget tests (mock gateway)
flutter build apk --dart-define=API_BASE=https://gateway.example \
                    --dart-define=TENANT_ID=demo-pfa
```

Wave 9 screens are driven against the member-svc contract
(`retirement-projection`, `retirement-view`, `transfers/{id}/tracking`,
`contributions/instant`, `fcy/balance`); see docs/MEMBER-CHANNELS.md for the
cross-channel feature matrix (PWA / Flutter / WhatsApp / USSD).

Known SDK note: Flutter 3.50 pre-release marks `package:flutter/material.dart`
deprecated in favour of `package:material_ui/material_ui.dart` (info-level
diagnostics in every file). The app compiles and all tests pass on the
shipped SDK; migrate imports wholesale when the SDK removes `material.dart`.
