# UX — Staff Portal (apps/staff-portal)

Systematic UX pass (Wave 25, UX track): the staff portal now shares the
member PWA's layered-token design language, tuned for a dense operations
surface. This document records the system and the per-view decisions so
future views stay consistent.

## Design system

`apps/staff-portal/src/index.css` carries the same token architecture as
`apps/member-pwa/src/index.css`:

```
color scale (sand / ember) → semantic tokens → components
```

- **Palette** — the PWA's warm sand/ember scale, so member and staff
  surfaces read as one product. Light-only: the old stylesheet shipped a
  broken auto-dark theme (purple accent, `text-align: center` root); we
  ship one measured light theme instead of two unmeasured ones
  (`color-scheme: light`).
- **Status tones** — five pairs, every ink measured ≥ 4.5:1 on its soft
  background (WCAG AA for small bold text):

  | tone  | ink     | soft bg | ratio |
  |-------|---------|---------|-------|
  | ok    | #4f6e4a | #e9f0e6 | 4.94  |
  | warn  | #9d4f28 | #f6ece3 | 5.03  |
  | err   | #a02c22 | #fbe9e6 | 6.22  |
  | info  | #3c5a78 | #e7eef5 | 6.13  |
  | muted | #665e52 | #efebe3 | 5.37  |

- **Density** — staff portals are dense: base type 0.95rem, tables
  0.85rem, touch targets 36px (the member PWA stays at 44px per WCAG
  2.5.8 guidance for a consumer mobile surface).
- **Focus** — one `:focus-visible` ring (`--focus-ring`) on every
  interactive element; inputs get a border + soft ring on `:focus`.
- **Motion** — fast 120ms transitions only; the
  `prefers-reduced-motion` media query collapses all animation
  (skeletons freeze to a static block).

## Shared primitives (`src/ui.tsx`)

- `parseApiErr` / `humanApiErr` — unpack the Api client's
  `"<status>: <body>"` errors (the `{error, code}` envelope from
  `httpsrv.WriteError`) into staff-readable copy. Machine codes are kept
  (staff need them for incident reports); raw `TypeError`s and JSON
  dumps never reach the screen. **Fix vs. before:** the old per-view
  copies of `parseApiErr` matched against `String(e)`, which carries an
  `"Error: "` prefix for real `Error` objects — the status regex never
  matched, so mapped errors (dual control, ALREADY_SETTLED, …) fell
  through to the raw dump. `parseApiErr` now reads `e.message`.
- `Badge` + `statusTone` — one status pill; the whole portal status
  vocabulary (COMPUTED→warn, SHORTFALL→err, REVOKED→muted, PARTIAL→info,
  …) maps onto the five tones. Unknown statuses degrade to muted, never
  to an unstyled raw string.
- `Th` / `Td` — terse table cells styled by `.table` (uppercase muted
  headers, hover rows, `.selected` / `.flag` row states, `.num` numeric
  columns with tabular figures).
- `ErrMsg`, `Notice`, `Loading` (skeleton), `Empty` — designed
  loading/empty/error states; errors are `role="alert"`, info
  `role="status"`.

## Interaction rules (every view)

1. **One mutation at a time.** Every submit/action button disables while
   its request is in flight **and shows its pending state** (`Approving…`,
   `Settling…`, `Waiving…`). Dual-control actions (AccruedRights
   Review/Submit, PCC review Approve/Reject, ISPO waive, audit export,
   claims decision, eKYC/KYB override, NAV publish, penalty settle) can
   never be double-fired by a double-click.
2. **Human error copy.** No view renders `String(e)` or `e.message`
   directly; all failures pass through `humanApiErr` or a domain-mapped
   message (e.g. `AMOUNT_MISMATCH` renders the expected settlement total
   in naira).
3. **Money is always formatted** with `naira()` (integer kobo → `₦`
   grouping) and sits in `.num` columns.
4. **Designed states.** Main views render a skeleton `Loading`, a
   designed `Empty` with a next step, or an `ErrMsg` — never a blank
   panel or a raw red string.
5. **Every button does something real.** The dead Vite-template
   `App.css` (unreferenced hero/counter styles) was removed; no dead
   controls remain.

## Per-view summary (before → after)

- **App shell** — raw inline-styled login + unstyled nav row → styled
  `login-card` with labelled fields, busy `Signing in…` state and human
  401 copy; `.staff-nav` with `.active` pill and `aria-current="page"`.
- **AccruedRights** — hardcoded status colors, `border=1` tables,
  silent busy → `Badge` statuses, `.table`, actuarial warning as
  `Notice.danger`, per-action pending labels on Review/Submit/CSV/detail,
  designed empty state, funded-ratio via `ok`/`err` text classes.
- **IspoAdmin** — local color maps and duplicate `parseApiErr` → shared
  `Badge`/`ui`; `Registering…`/`Waiving…`/`Running…` pending states;
  dual-control warning promoted to a `Notice`; compliance score uses
  `ok/warn/err` text scale.
- **EmployerCompliance** (+ `PenaltySettleForm`) — raw tables and
  crimson/green text → `.table`, `Badge`s for application and coverage
  statuses, designed pre-load empty state, pending labels on every PCC
  action and on `Settle penalties` (`Settling…`), status lines as
  `ok/err/muted` with `role="alert"/"status"`.
- **Cases** — inline-styled stats/table/panel → `.stat-grid`, `.table`
  with `.selected`/`.flag` rows, badges for status/type/priority, shared
  `busy` guard so sweep/assign/resolve/escalate can't double-fire, human
  errors.
- **DocReview / KycOps / KYB** — hex-colored buttons and badge spans →
  `primary`/`danger` hierarchy with `Approving…`/`Rejecting…` pending
  states, `Badge` decisions/statuses, sidecar health as `Notice`.
- **ReconQueue / FraudCases / Agents / Compliance** — added
  loading/empty states, per-row `Working…` pending on resolutions,
  human error copy, `.num` money columns, `danger` on Confirm-fraud.
- **ClaimsQueue / AuditExport** — added busy/pending + disabled states
  on the dual-control decision buttons, dual-control-aware error copy,
  `ok` confirmations.
- **Content / Branches / Funds / Analytics / BranchMap / LegacyIngest /
  CRM** — class-based tables and badges, pending labels on mutations,
  `Notice` WORM/degraded banners, skeleton loading, hand-rolled SVG
  charts re-tinted to the token palette (`var(--accent)`, `var(--ok)`,
  `var(--info)`).

## Verification

Built in a `/tmp` copy (workspace is noexec):

```
cd /tmp/staff && npm install --no-bin-links
node node_modules/typescript/bin/tsc -b      # 0 errors
node node_modules/vitest/vitest.mjs run      # 9/9 (ui helpers, tones, naira)
node node_modules/vite/bin/vite.js build     # clean
```

A minimal vitest seam was added (dev-only dependency, same stack as the
member PWA) covering `parseApiErr`, `humanApiErr`, `statusTone` and the
`naira` money formatter. **Gap:** no device/browser visual testing was
performed; contrast ratios are computed values, and keyboard/screen-
reader behavior was reviewed in code only.
