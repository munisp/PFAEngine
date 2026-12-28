// Shared UX primitives for the staff portal: human error mapping (never a
// raw exception or JSON dump), the status-badge tone scale, table cells,
// and designed loading/empty states. Every view leans on these so failures
// and queues look intentional and read consistently.
import type { ReactNode } from 'react';

/** ApiError is the unpacked shape of the Api client's "<status>: <body>"
    errors, where the body is usually a {error, code} JSON envelope
    (httpsrv.WriteError). */
export interface ApiError {
  status: number;
  code: string;
  detail: string;
}

/** parseApiErr unpacks "<status>: <body>" errors into status/code/detail.
    (For Error objects use .message — String(e) would carry an "Error: "
    prefix that never matches the status pattern.) */
export function parseApiErr(e: unknown): ApiError {
  const text = e instanceof Error ? e.message : String(e);
  const m = /^(\d{3}):\s*(.*)$/s.exec(text);
  if (!m) return { status: 0, code: '', detail: text };
  let code = '';
  let detail = m[2];
  try {
    const j = JSON.parse(m[2]) as { code?: string; error?: string };
    code = j.code ?? '';
    detail = j.error ?? m[2];
  } catch { /* non-JSON body — keep the raw text */ }
  return { status: Number(m[1]), code, detail };
}

/** humanApiErr turns any failure into staff-readable copy: the HTTP status
    and machine code are kept (staff need them for incident reports) but raw
    TypeErrors / JSON dumps never reach the screen. */
export function humanApiErr(e: unknown): string {
  const err = parseApiErr(e);
  if (!err.status && !err.code) {
    if (err.detail === 'Failed to fetch' || /NetworkError|Load failed/i.test(err.detail)) {
      return 'The service is unreachable — check your connection (or VPN) and try again.';
    }
    return 'Something went wrong — try again, and contact the platform operator if it persists.';
  }
  return `${err.status ? `${err.status} ` : ''}${err.code ? `${err.code}: ` : ''}${err.detail}`;
}

/** Tone is the five-colour status scale behind .badge-*. */
export type Tone = 'ok' | 'warn' | 'err' | 'info' | 'muted';

// Status vocabulary across the portal. Green = terminal-good / healthy,
// amber = in-flight / needs attention, red = breached / rejected / failing,
// slate = informational states, grey = archived / inactive / unknown.
const TONES: Record<string, Tone> = {
  // ok
  ACTIVE: 'ok', APPROVED: 'ok', AUTO_APPROVE: 'ok', BOOKED: 'ok', CLEAR: 'ok',
  CLEARED: 'ok', CLOSED: 'ok', CONFIRMED: 'ok', COVERED: 'ok', DONE: 'ok',
  EXECUTED: 'ok', HEALTHY: 'ok', RESOLVED: 'ok', SUBMITTED: 'ok', VALID: 'ok',
  VERIFIED: 'ok', YES: 'ok', PUBLISHED: 'ok', ACKED: 'ok',
  // warn (in-flight, needs a human)
  CHECKED_IN: 'warn', COMPUTED: 'warn', DRAFT: 'warn', EVIDENCE_READY: 'warn',
  EXPECTED: 'warn', IN_PROGRESS: 'warn', MANUAL_REVIEW: 'warn', OPEN: 'warn',
  PENDING: 'warn', PENDING_MEMBER: 'warn', REVIEWED: 'warn', UNDER_REVIEW: 'warn',
  WATCH: 'warn',
  // err (breached / rejected / failing)
  ARREARS: 'err', CONFIRMED_FRAUD: 'err', DEFAULTING: 'err', INVALID: 'err',
  LATE: 'err', NO_SHOW: 'err', REJECT: 'err', REJECTED: 'err',
  SHORTFALL: 'err', BREACHED: 'err', ESCALATED: 'err',
  // info (paused / diverted / partial, not a failure)
  CANCELLED: 'info', PARTIAL: 'info', SUSPENDED: 'info', WITHDRAWN: 'info',
  // muted (inactive / superseded)
  REVOKED: 'muted', WAIVED: 'muted',
};

/** statusTone maps a raw status string onto the badge tone scale. */
export function statusTone(status: string): Tone {
  return TONES[status.toUpperCase()] ?? 'muted';
}

// Codes whose plain wording is not just the code spelled out.
const PLAIN: Record<string, string> = {
  DOC_ANALYSIS: 'Checking document',
  DOCUMENT_CAPTURE: 'Waiting for document',
  IDENTITY_CHECK: 'Checking identity',
  MANUAL_REVIEW: 'Needs a person',
  AUTO_APPROVE: 'Approved automatically',
  REJECT: 'Rejected',
  NO_DOCUMENT_IMAGE: 'No document photo',
  DUPLICATE_IDENTITY: 'Same ID as another member',
  NIN_MISMATCH: 'NIN details differ',
  BVN_MISMATCH: 'BVN details differ',
  FACE_MISMATCH: 'Face does not match',
  LOW_LIVENESS: 'Live-person check failed',
  KYB: 'Business check',
  PENCOM_NOTICE: 'PenCom notice',
  AUDITED_RSA_FUND: 'Audited fund accounts',
  AUDITED_COMPANY: 'Audited company accounts',
  QUARTERLY_RETURNS: 'Quarterly returns',
  MONTHLY_SCHEDULE: 'Monthly contribution schedule',
  KYC: 'Identity check',
  ESCALATED: 'Passed to a senior officer',
  ACKED: 'Seen',
  AMOUNT_MISMATCH: 'Paid amount differs from the schedule',
  UNMATCHED_RECEIPT: 'Money received with no schedule line',
  UNKNOWN_PIN: 'Pension PIN not recognised',
  AMOUNT_OUTLIER_5X: 'Much larger than usual',
  VELOCITY_SPIKE: 'Many transactions in a short time',
  CHANNEL_FLIP: 'Different channel from usual',
  GEO_JUMP: 'Different state from usual',
  DORMANT_THEN_LARGE: 'Large amount after a long quiet spell',
  CONFIRMED_FRAUD: 'Confirmed fraud',
  CLEARED: 'Cleared',
  RECON_BREAK: 'Payment mismatch',
  KYC_REVIEW: 'Identity document',
  RECORD_UPDATE: 'Record update',
  PASSPORT_PHOTO: 'Passport photo',
  NIN_SLIP: 'NIN slip',
  HIGH_VALUE: 'High balance',
  MICRO_PENSION: 'Micro pension',
  PRE_RETIREMENT: 'Close to retirement',
  NEW_MEMBER: 'New member',
  AT_RISK: 'At risk of leaving',
  WHATSAPP: 'WhatsApp',
  SMS: 'SMS',
  USSD: 'USSD',
  EMAIL: 'E-mail',
  IN_APP: 'In the app',
  PENCOM: 'PenCom',
  PCC: 'PCC',
  RSA: 'RSA',
  NIN: 'NIN',
  DOC_INTEL_UNAVAILABLE: 'Automatic document check is off',
  BIOMETRICS_UNAVAILABLE: 'Automatic face check is off',
  BVN: 'BVN',
};

/** plainLabel turns a raw code (IDENTITY_CHECK, no_document_image) into
 * words a pension officer reads; ordinary text is left alone. */
export function plainLabel(raw: string): string {
  if (!raw) return raw;
  const key = raw.toUpperCase();
  if (PLAIN[key]) return PLAIN[key];
  // Only rewrite things that look like codes: one token, caps or snake_case.
  if (!/^[A-Za-z0-9]+(_[A-Za-z0-9]+)*$/.test(raw) || (raw !== key && !raw.includes('_'))) return raw;
  const words = raw.replace(/_/g, ' ').toLowerCase();
  return words.charAt(0).toUpperCase() + words.slice(1);
}

/** plainText rewrites code-like words inside a sentence (KYC_REVIEW, PASSPORT_PHOTO)
 * and drops internal reference ids such as "exc-1" from subjects. */
export function plainText(s: string): string {
  if (!s) return s;
  return s
    .replace(/\b[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+\b/g, m => plainLabel(m).toLowerCase())
    .replace(/^Recon break exc-\d+ /, 'Payment mismatch ')
    .replace(/^KYC document review:/, 'Identity document to review:');
}

/** Badge: the one status pill. Unknown statuses fall back to muted. */
export function Badge({ label, tone }: { label: string; tone?: Tone }) {
  return <span className={`badge badge-${tone ?? statusTone(label)}`}>{plainLabel(label) || '—'}</span>;
}

/** Bool: a YES/NO badge for evidence-pack facts (CLEAR/VALID etc.). */
export function BoolBadge({ value, on = 'YES', off = 'NO' }: { value: boolean; on?: string; off?: string }) {
  return <Badge label={value ? on : off} tone={value ? 'ok' : 'err'} />;
}

/** Th/Td keep table markup terse; styling lives in .table (index.css). */
export const Th = ({ children, num }: { children: ReactNode; num?: boolean }) =>
  <th className={num ? 'num' : undefined}>{children}</th>;
export const Td = ({ children, colSpan, num }: { children: ReactNode; colSpan?: number; num?: boolean }) =>
  <td colSpan={colSpan} className={num ? 'num' : undefined}>{children}</td>;

/** ErrMsg: the standard inline error line. role=alert so screen readers
    announce it immediately. */
export function ErrMsg({ msg }: { msg: string }) {
  if (!msg) return null;
  return <p className="err" role="alert">{msg}</p>;
}

/** Notice: a persistent banner (compliance flags, degraded backends). */
export function Notice({ tone = 'info', children }: { tone?: 'info' | 'ok' | 'warn' | 'danger'; children: ReactNode }) {
  return <div className={`notice ${tone}`} role={tone === 'danger' ? 'alert' : 'status'}>{children}</div>;
}

/** Loading: skeleton lines that mirror table rows. */
export function Loading({ rows = 4, label = 'Loading…' }: { rows?: number; label?: string }) {
  return (
    <div className="panel" role="status" aria-label={label}>
      {Array.from({ length: rows }, (_, i) => (
        <span key={i} className={`skel${i === rows - 1 ? ' short' : ''}`} aria-hidden="true" />
      ))}
      <span className="muted">{label}</span>
    </div>
  );
}

/** Empty: the designed "nothing here" state with an optional next step. */
export function Empty({ title, hint }: { title: string; hint?: string }) {
  return (
    <div className="empty" role="status">
      <p style={{ fontWeight: 600, color: 'var(--ink)' }}>{title}</p>
      {hint && <p>{hint}</p>}
    </div>
  );
}
