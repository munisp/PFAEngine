import { useEffect, useState } from 'react';
import type { Api } from '../api';
import { naira } from '../api';
import { Badge, Empty, ErrMsg, parseApiErr } from '../ui';

// UnionAdmin (Wave 33 Track 2): the staff UI for union-anchored group
// micropension — market unions, okada/keke cooperatives and trade
// associations in the informal sector. A union anchors a roster of
// members, each with a contracted weekly micro-contribution
// (₦200–₦50,000). Market-day debit runs post Dr custody-cash /
// Cr member-rsa, idempotent per (union, member, week); every attempt is a
// WORM record (POSTED / FAILED / SKIPPED).
//
// Local fetch helpers (in-file): the view talks directly to the
// member-svc union surface — POST/GET /api/v1/unions[...] — with the
// same tenant header convention the shared Api client uses.

export interface CoopUnion {
  id: string; tenant_id: string; name: string; sector: string; state: string;
  lga: string; admin_name: string; admin_phone: string; status: string;
  created_at: string; updated_at: string;
}
export interface CoopMember {
  union_id: string; member_ref: string; weekly_amount_kobo: number;
  status: string; joined_at: string;
}
export interface DebitRun {
  union_id: string; week_start: string; member_ref: string;
  amount_kobo: number; ledger_ref: string; status: string; reason?: string;
  created_at: string;
}
export interface UnionDashboard {
  union_id: string; union_name: string; union_status: string;
  members_active: number; members_paused: number; members_exited: number;
  weekly_expected_kobo: number; attempted_kobo: number; collected_kobo: number;
  collection_rate_bps: number; runs_posted: number; runs_failed: number; runs_skipped: number;
}
interface OnboardResult { member_ref: string; status: string; reason?: string }
interface DebitSummary {
  week_start: string; posted: number; failed: number; skipped: number;
  collected_kobo: number; runs: DebitRun[];
}

type Conn = { base: string; tenant: string };

async function req<T>(c: Conn, method: string, path: string, body?: unknown): Promise<T> {
  const res = await fetch(c.base + path, {
    method,
    headers: { 'Content-Type': 'application/json', 'X-Tenant-ID': c.tenant },
    body: body ? JSON.stringify(body) : undefined,
  });
  if (!res.ok) throw new Error(`${res.status}: ${await res.text()}`);
  return res.json() as Promise<T>;
}

const listUnions = (c: Conn) =>
  req<{ unions: CoopUnion[]; dashboards: UnionDashboard[] }>(c, 'GET', '/api/v1/unions');
const createUnion = (c: Conn, body: Partial<CoopUnion>) =>
  req<{ union: CoopUnion }>(c, 'POST', '/api/v1/unions', body);
const bulkOnboard = (c: Conn, id: string, prospects: { member_ref: string; weekly_amount_kobo: number }[]) =>
  req<{ results: OnboardResult[]; summary: Record<string, number> }>(c, 'POST', `/api/v1/unions/${id}/members:bulk`, { prospects });
const runDebits = (c: Conn, id: string, weekStart: string) =>
  req<{ summary: DebitSummary }>(c, 'POST', `/api/v1/unions/${id}/debits:run`, { week_start: weekStart });
const loadDashboard = (c: Conn, id: string) =>
  req<{ dashboard: UnionDashboard; recent_runs: DebitRun[] }>(c, 'GET', `/api/v1/unions/${id}/dashboard`);

// parseProspects accepts a JSON array ([{member_ref, weekly_amount_kobo}])
// or CSV lines ("member_ref,amount_kobo").
export function parseProspects(raw: string): { member_ref: string; weekly_amount_kobo: number }[] {
  const text = raw.trim();
  if (!text) return [];
  if (text.startsWith('[')) {
    const rows = JSON.parse(text) as { member_ref?: string; weekly_amount_kobo?: number }[];
    return rows.map((r) => ({ member_ref: String(r.member_ref ?? ''), weekly_amount_kobo: Number(r.weekly_amount_kobo ?? 0) }));
  }
  return text.split('\n').map((l) => l.trim()).filter(Boolean).map((line) => {
    const [ref, amt] = line.split(',').map((s) => s.trim());
    return { member_ref: ref ?? '', weekly_amount_kobo: Number(amt ?? 0) };
  });
}

const pct = (bps: number) => `${(bps / 100).toFixed(1)}%`;

function Stat({ label, value, hint }: { label: string; value: string; hint?: string }) {
  return (
    <div className="stat">
      <div className="stat-label">{label}</div>
      <div className="stat-value">{value}</div>
      {hint && <div className="muted">{hint}</div>}
    </div>
  );
}

export default function UnionAdmin({ api }: { api?: Api }) {
  const conn: Conn = { base: api?.base ?? '', tenant: api?.tenantId ?? 't1' };
  const [unions, setUnions] = useState<CoopUnion[]>([]);
  const [dashboards, setDashboards] = useState<UnionDashboard[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [selected, setSelected] = useState('');
  const [detail, setDetail] = useState<UnionDashboard | null>(null);
  const [runs, setRuns] = useState<DebitRun[]>([]);
  const [bulkText, setBulkText] = useState('');
  const [bulkResults, setBulkResults] = useState<OnboardResult[]>([]);
  const [weekStart, setWeekStart] = useState('');
  const [msg, setMsg] = useState('');
  const [ok, setOk] = useState('');
  const [busy, setBusy] = useState(false);
  const [pending, setPending] = useState('');
  // Create form.
  const [name, setName] = useState('');
  const [sector, setSector] = useState('MARKET_TRADERS');
  const [state, setState] = useState('');
  const [lga, setLga] = useState('');
  const [adminName, setAdminName] = useState('');
  const [adminPhone, setAdminPhone] = useState('');

  async function guard(fn: () => Promise<void>, pendingKey = '') {
    setBusy(true); setPending(pendingKey); setMsg(''); setOk('');
    try { await fn(); } catch (e) {
      const err = parseApiErr(e);
      setMsg(`${err.status ? `${err.status} ` : ''}${err.code ? `${err.code}: ` : ''}${err.detail}`);
    } finally { setBusy(false); setPending(''); }
  }

  async function refresh() {
    await guard(async () => {
      const r = await listUnions(conn);
      setUnions(r.unions ?? []);
      setDashboards(r.dashboards ?? []);
      setLoaded(true);
    }, 'load');
  }

  async function select(id: string) {
    setSelected(id); setBulkResults([]); setDetail(null); setRuns([]);
    await guard(async () => {
      const r = await loadDashboard(conn, id);
      setDetail(r.dashboard);
      setRuns(r.recent_runs ?? []);
    }, 'select');
  }

  useEffect(() => { void refresh(); /* mount load */ }, []); // eslint-disable-line react-hooks/exhaustive-deps

  async function create() {
    await guard(async () => {
      const r = await createUnion(conn, { name, sector, state, lga, admin_name: adminName, admin_phone: adminPhone });
      setOk(`Registered union ${r.union.id} (${r.union.name}).`);
      setName(''); setState(''); setLga(''); setAdminName(''); setAdminPhone('');
      const list = await listUnions(conn);
      setUnions(list.unions ?? []);
      setDashboards(list.dashboards ?? []);
      setLoaded(true);
    }, 'create');
  }

  async function upload() {
    const id = selected;
    await guard(async () => {
      const prospects = parseProspects(bulkText);
      const r = await bulkOnboard(conn, id, prospects);
      setBulkResults(r.results ?? []);
      const s = r.summary ?? {};
      setOk(`Bulk onboarding: ${s.ONBOARDED ?? 0} onboarded, ${s.DUPLICATE ?? 0} duplicates skipped, ${s.REJECTED ?? 0} rejected.`);
    }, 'upload');
  }

  async function triggerRun() {
    const id = selected;
    await guard(async () => {
      const r = await runDebits(conn, id, weekStart);
      const s = r.summary;
      setOk(`Debit run ${s.week_start}: ${s.posted} posted (${naira(s.collected_kobo)}), ${s.failed} failed, ${s.skipped} skipped. Re-running the same week is idempotent.`);
      const d = await loadDashboard(conn, id);
      setDetail(d.dashboard);
      setRuns(d.recent_runs ?? []);
    }, 'run');
  }

  const totals = dashboards.reduce((a, d) => ({
    active: a.active + d.members_active,
    expected: a.expected + d.weekly_expected_kobo,
    attempted: a.attempted + d.attempted_kobo,
    collected: a.collected + d.collected_kobo,
  }), { active: 0, expected: 0, attempted: 0, collected: 0 });
  const rateBps = totals.attempted > 0 ? Math.round((totals.collected * 10000) / totals.attempted) : 0;

  return (
    <section>
      <h2>Union micropension — informal sector</h2>
      <p className="muted">
        Group micropension through market unions, okada/keke cooperatives and trade associations.
        Weekly market-day debits are idempotent per (union, member, week); a SUSPENDED union halts
        future debits but never loses history.
      </p>
      {ok && <p className="ok" role="status">{ok}</p>}
      <ErrMsg msg={msg} />

      <div className="stat-grid">
        <Stat label="Unions" value={String(unions.length)} />
        <Stat label="Active members" value={String(totals.active)} />
        <Stat label="Weekly expected" value={naira(totals.expected)} />
        <Stat label="Collection rate" value={pct(rateBps)}
          hint={`${naira(totals.collected)} collected of ${naira(totals.attempted)} attempted`} />
      </div>

      <h3>Register a union</h3>
      <div className="toolbar">
        <input aria-label="Union name" placeholder="Union name" value={name} onChange={(e) => setName(e.target.value)} />
        <select aria-label="Sector" value={sector} onChange={(e) => setSector(e.target.value)}>
          <option value="MARKET_TRADERS">Market traders</option>
          <option value="TRANSPORT">Transport (okada/keke)</option>
          <option value="ARTISAN">Artisan / trade</option>
          <option value="OTHER">Other</option>
        </select>
        <input aria-label="State" placeholder="State" value={state} onChange={(e) => setState(e.target.value)} />
        <input aria-label="LGA" placeholder="LGA" value={lga} onChange={(e) => setLga(e.target.value)} />
        <input aria-label="Admin name" placeholder="Union admin name" value={adminName} onChange={(e) => setAdminName(e.target.value)} />
        <input aria-label="Admin phone" placeholder="Union admin phone" value={adminPhone} onChange={(e) => setAdminPhone(e.target.value)} />
        <button className="primary" disabled={busy || !name.trim()} onClick={() => void create()}>
          {pending === 'create' ? 'Registering…' : 'Create union'}
        </button>
        <button disabled={busy} onClick={() => void refresh()}>
          {pending === 'load' ? 'Loading…' : 'Refresh'}
        </button>
      </div>

      <h3>Unions</h3>
      {loaded && unions.length === 0 && <Empty title="No unions yet" hint="Register the first union above." />}
      {unions.length > 0 && (
        <table className="table">
          <thead><tr><th>ID</th><th>Name</th><th>Sector</th><th>State / LGA</th><th>Status</th><th className="num">Active</th><th className="num">Weekly expected</th><th className="num">Collection</th><th></th></tr></thead>
          <tbody>
            {unions.map((u) => {
              const d = dashboards.find((x) => x.union_id === u.id);
              return (
                <tr key={u.id} className={u.id === selected ? 'selected' : undefined}>
                  <td>{u.id}</td><td>{u.name}</td><td>{u.sector}</td>
                  <td>{u.state}{u.lga ? ` / ${u.lga}` : ''}</td>
                  <td><Badge label={u.status} /></td>
                  <td className="num">{d?.members_active ?? 0}</td>
                  <td className="num">{naira(d?.weekly_expected_kobo ?? 0)}</td>
                  <td className="num">{pct(d?.collection_rate_bps ?? 0)}</td>
                  <td><button disabled={busy} onClick={() => void select(u.id)}>Manage</button></td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}

      {selected && detail && (
        <div className="panel">
          <h3>{detail.union_name} <Badge label={detail.union_status} /></h3>
          <div className="stat-grid">
            <Stat label="Active" value={String(detail.members_active)} />
            <Stat label="Paused" value={String(detail.members_paused)} />
            <Stat label="Weekly expected" value={naira(detail.weekly_expected_kobo)} />
            <Stat label="Collection rate" value={pct(detail.collection_rate_bps)}
              hint={`${naira(detail.collected_kobo)} of ${naira(detail.attempted_kobo)}`} />
          </div>

          <h4>Bulk onboarding</h4>
          <p className="muted">
            Paste a JSON array or CSV lines (member_ref,amount_kobo). Duplicates are skipped
            idempotently; unknown or non-consenting members are rejected per row.
          </p>
          <div className="toolbar">
            <textarea aria-label="Bulk roster" rows={5} value={bulkText} onChange={(e) => setBulkText(e.target.value)}
              placeholder={'PEN1234567,50000\nPEN2345678,100000'} />
            <button className="primary" disabled={busy || !bulkText.trim()} onClick={() => void upload()}>
              {pending === 'upload' ? 'Uploading…' : 'Upload roster'}
            </button>
          </div>
          {bulkResults.length > 0 && (
            <table className="table">
              <thead><tr><th>Member ref</th><th>Result</th><th>Reason</th></tr></thead>
              <tbody>
                {bulkResults.map((r, i) => (
                  <tr key={`${r.member_ref}-${i}`}><td>{r.member_ref || '—'}</td><td><Badge label={r.status} /></td><td>{r.reason ?? ''}</td></tr>
                ))}
              </tbody>
            </table>
          )}

          <h4>Market-day debit run</h4>
          <div className="toolbar">
            <input aria-label="Week start" type="date" value={weekStart} onChange={(e) => setWeekStart(e.target.value)} />
            <button className="primary" disabled={busy} onClick={() => void triggerRun()}>
              {pending === 'run' ? 'Running…' : 'Run weekly debits'}
            </button>
          </div>

          <h4>Debit history</h4>
          {runs.length === 0 && <Empty title="No debit runs yet" hint="Run the weekly debits above." />}
          {runs.length > 0 && (
            <table className="table">
              <thead><tr><th>Week</th><th>Member</th><th className="num">Amount</th><th>Status</th><th>Reason</th><th>Ledger ref</th></tr></thead>
              <tbody>
                {runs.map((r) => (
                  <tr key={r.ledger_ref}>
                    <td>{r.week_start}</td><td>{r.member_ref}</td>
                    <td className="num">{naira(r.amount_kobo)}</td>
                    <td><Badge label={r.status} /></td>
                    <td>{r.reason ?? ''}</td>
                    <td className="muted">{r.ledger_ref}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      )}
    </section>
  );
}
