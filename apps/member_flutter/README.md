# pfaengine_member

Member-facing Flutter app (iOS + Android, one codebase, §3.1) for the
PFAEngine multi-tenant pension platform — feature parity with the member
PWA (`../member-pwa`). See `../../docs/MOBILE-APP.md` for architecture,
auth model, offline behaviour and build flags.

## Quick start

```
flutter pub get
flutter test
flutter run --dart-define=API_BASE=http://localhost:8080 --dart-define=TENANT_ID=demo-pfa
```

- `API_BASE` — edge gateway base URL (routes live under `/api/v1/*`).
- `TENANT_ID` — white-label tenant; sent as `X-Tenant-ID` on every call
  (PLT-14).
