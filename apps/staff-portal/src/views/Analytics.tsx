import { useCallback, useEffect, useState } from 'react';
import { Api, naira } from '../api';
import { Badge, Empty, ErrMsg, Loading, Notice, Td, Th, humanApiErr, plainLabel } from '../ui';

// Analytics & lakehouse view — read-only dashboards over the lakehouse gold
// models served by analytics-svc (:8097). Deliberately self-contained: it
// does NOT extend api.ts (see INTEGRATION-analytics.md — the lead may fold
// these calls into the Api class later). Charts are hand-rolled SVG, same
// approach as Funds.tsx (no chart library in package.json).
//
// Fail-closed contract: when the lakehouse hasn't been populated yet the
// service answers 503 ANALYTICS_NOT_READY and this view shows setup
// guidance instead of invented numbers.

// Served through the api-gateway (/api/v1/analytics -> analytics-svc)
// with the officer's session, like every other staff call.


interface FunnelStage { stage: string; sessions: number }
interface Overview {
  total_members: number; total_active_members: number; members_as_of: string;
  aum_kobo: number; aum_as_of: string;
  last_contribution_month: string; last_month_gross_kobo: number; prev_month_gross_kobo: number;
  case_sla_compliance_bps: number; case_sla_month: string;
  kyc_funnel: FunnelStage[];
}
interface TSPoint { label: string; value: number; value2?: number }
interface Timeseries { metric: string; points: TSPoint[] }
interface EmployerHealth {
  employer_id: string; employer_name: string; compliance_state: string;
  schedules_total: number; schedules_posted: number; months_remitted: number;
  total_remitted_kobo: number; last_contribution_date?: string;
  remittance_health: 'HEALTHY' | 'WATCH' | 'DEFAULTING';
}
interface FundAUM {
  fund_id: string; fund_name: string; as_of: string;
  price_kobo: number; units_raw: number; aum_kobo: number;
}

class NotReadyError extends Error {}

async function afetch<T>(api: Api, path: string): Promise<T> {
  const res = await fetch(api.base + '/api' + path, {
    headers: { 'X-Tenant-ID': api.tenantId, ...(api.token ? { Authorization: `Bearer ${api.token}` } : {}) },
  });
  if (res.status === 503) throw new NotReadyError('ANALYTICS_NOT_READY');
  if (!res.ok) throw new Error(`${res.status}: ${await res.text()}`);
  return res.json();
}

export default function Analytics({ api }: { api: Api }) {
  const [overview, setOverview] = useState<Overview>();
  const [growth, setGrowth] = useState<TSPoint[]>([]);
  const [contrib, setContrib] = useState<TSPoint[]>([]);
  const [employers, setEmployers] = useState<EmployerHealth[]>([]);
  const [funds, setFunds] = useState<FundAUM[]>([]);
  const [notReady, setNotReady] = useState(false);
  const [err, setErr] = useState('');
  const [loading, setLoading] = useState(true);

  const load = useCallback(async () => {
    const t = api;
    setLoading(true);
    try {
      setOverview(await afetch<Overview>(t, '/v1/analytics/overview'));
      setNotReady(false); setErr('');
    } catch (e) {
      if (e instanceof NotReadyError) { setNotReady(true); setLoading(false); return; }
      setErr(humanApiErr(e)); setLoading(false); return;
    }
    const safe = <T,>(p: Promise<T>, apply: (v: T) => void) =>
      p.then(apply).catch(() => {}); // partial panels never blank the page
    safe(afetch<Timeseries>(t, '/v1/analytics/timeseries?metric=member_growth'), r => setGrowth(r.points));
    safe(afetch<Timeseries>(t, '/v1/analytics/timeseries?metric=contribution_monthly'), r => setContrib(r.points));
    safe(afetch<{ employers: EmployerHealth[] }>(t, '/v1/analytics/employers/health'), r => setEmployers(r.employers));
    safe(afetch<{ funds: FundAUM[] }>(t, '/v1/analytics/funds/aum'), r => setFunds(r.funds));
    setLoading(false);
  }, [api]);

  useEffect(() => { void load(); }, [load]);

  if (notReady) {
    return (
      <section>
        <h2>Reports</h2>
        <Notice tone="warn">
          The reports are not ready yet. They are rebuilt every night, so please check back later.
        </Notice>
        <button onClick={() => void load()}>Retry</button>
      </section>
    );
  }

  return (
    <section>
      <h2>Reports</h2>
      <ErrMsg msg={err} />
      {loading && <Loading rows={6} label="Loading reports…" />}

      {!loading && overview && (
        <>
          <div className="stat-grid">
            {overview.aum_kobo > 0 && <Stat label="Money managed" value={naira(overview.aum_kobo)} sub={`as of ${overview.aum_as_of || '—'}`} />}
            <Stat label="Members" value={String(overview.total_members)}
              sub={`${overview.total_active_members} active · as of ${overview.members_as_of || '—'}`} />
            {overview.last_month_gross_kobo > 0 && <Stat label="Contributions (last month)" value={naira(overview.last_month_gross_kobo)}
              sub={`${overview.last_contribution_month || '—'} · month before ${naira(overview.prev_month_gross_kobo)}`} />}
            <Stat label="Cases handled on time" value={pct(overview.case_sla_compliance_bps)}
              sub={`month ${overview.case_sla_month || '—'}`} />
          </div>

          {growth.length > 1 && (<>
            <h3>Members over time</h3>
            <Line points={growth.map(p => ({ x: p.label, y: p.value2 ?? 0 }))} />
          </>)}

          {contrib.length > 0 && (<>
            <h3>Contributions each month</h3>
            <Bars points={contrib.map(p => ({ x: p.label.slice(0, 7), y: p.value }))} money />
          </>)}

          <h3>How far members get with identity checks</h3>
          <Funnel stages={overview.kyc_funnel} />
        </>
      )}

      {!loading && (
        <>
          {funds.length > 0 && (<h3>Money in each fund</h3>)}
          {funds.length > 0 ? (
            <table className="table">
              <thead><tr><Th>Fund</Th><Th>As of</Th><Th num>Unit price</Th><Th num>Units</Th><Th num>Money in the fund</Th></tr></thead>
              <tbody>
                {funds.map(f => (
                  <tr key={f.fund_id}>
                    <Td>{f.fund_name}</Td><Td>{f.as_of}</Td>
                    <Td num>{naira(f.price_kobo)}</Td>
                    <Td num>{(f.units_raw / 1e8).toLocaleString('en-NG', { maximumFractionDigits: 4 })}</Td>
                    <Td num>{naira(f.aum_kobo)}</Td>
                  </tr>
                ))}
              </tbody>
            </table>
          ) : null}

          {employers.length > 0 && (<h3>How well employers pay</h3>)}
          {employers.length > 0 ? (
            <table className="table">
              <thead><tr>
                <Th>Employer</Th><Th>Compliance</Th><Th>Schedules posted</Th>
                <Th>Months remitted</Th><Th num>Total remitted</Th><Th>Health</Th>
              </tr></thead>
              <tbody>
                {employers.map(e => (
                  <tr key={e.employer_id}>
                    <Td>{e.employer_name}</Td>
                    <Td><Badge label={e.compliance_state} /></Td>
                    <Td>{e.schedules_posted}/{e.schedules_total}</Td>
                    <Td>{e.months_remitted}</Td>
                    <Td num>{naira(e.total_remitted_kobo)}</Td>
                    <Td><Badge label={e.remittance_health} /></Td>
                  </tr>
                ))}
              </tbody>
            </table>
          ) : null}

          {(growth.length <= 1 || contrib.length === 0 || funds.length === 0 || employers.length === 0) && (
            <p className="muted">
              Charts for contributions, fund balances and employer payments appear here once those
              figures are included in the nightly reports.
            </p>
          )}
        </>
      )}
    </section>
  );
}

const FUNNEL_LABEL: Record<string, string> = {
  started: 'Started', identity_verified: 'NIN confirmed', biometric_passed: 'Selfie taken',
  decided: 'Decided', auto_approved: 'Approved automatically', manual_review: 'Sent to a person',
  rejected: 'Rejected', approved: 'Approved',
};

const pct = (bps: number) => `${(bps / 100).toFixed(1)}%`;

function Stat({ label, value, sub }: { label: string; value: string; sub: string }) {
  return (
    <div className="stat">
      <div className="stat-label">{label}</div>
      <div className="stat-value">{value}</div>
      <div className="muted" style={{ fontSize: 11 }}>{sub}</div>
    </div>
  );
}

// Hand-rolled SVG line chart (same approach as Funds.tsx Sparkline).
function Line({ points }: { points: { x: string; y: number }[] }) {
  const W = 640, H = 160, PAD = 10;
  const ys = points.map(p => p.y);
  const min = Math.min(...ys), max = Math.max(...ys);
  const span = max - min || 1;
  const step = points.length > 1 ? (W - 2 * PAD) / (points.length - 1) : 0;
  const coords = points.map((p, i) =>
    `${(PAD + i * step).toFixed(1)},${(H - PAD - ((p.y - min) / span) * (H - 2 * PAD)).toFixed(1)}`).join(' ');
  return (
    <svg width={W} height={H} style={{ border: '1px solid var(--border)', borderRadius: 8, background: 'var(--sand-50)' }}
      role="img" aria-label="Member growth">
      <polyline points={coords} fill="none" stroke="var(--ok)" strokeWidth={2} />
      <text x={PAD} y={14} fontSize={10} fill="var(--muted)">peak {max.toLocaleString()}</text>
      <text x={PAD} y={H - 4} fontSize={10} fill="var(--muted)">{points[0].x} → {points[points.length - 1].x}</text>
    </svg>
  );
}

// Hand-rolled SVG bar chart for monthly contribution velocity.
function Bars({ points, money }: { points: { x: string; y: number }[]; money?: boolean }) {
  const W = 640, H = 160, PAD = 10;
  const max = Math.max(...points.map(p => p.y), 1);
  const bw = Math.max(4, (W - 2 * PAD) / points.length - 4);
  return (
    <svg width={W} height={H} style={{ border: '1px solid var(--border)', borderRadius: 8, background: 'var(--sand-50)' }}
      role="img" aria-label="Contribution velocity">
      {points.map((p, i) => {
        const h = (p.y / max) * (H - 2 * PAD - 14);
        const x = PAD + i * ((W - 2 * PAD) / points.length);
        return (
          <g key={p.x}>
            <rect x={x} y={H - PAD - h} width={bw} height={h} fill="var(--accent)" rx={2}>
              <title>{p.x}: {money ? naira(p.y) : p.y}</title>
            </rect>
            {points.length <= 14 && (
              <text x={x} y={H - 1} fontSize={8} fill="var(--muted)">{p.x}</text>
            )}
          </g>
        );
      })}
    </svg>
  );
}

function Funnel({ stages }: { stages: FunnelStage[] }) {
  if (!stages.length) return <Empty title="No identity checks yet." />;
  const max = Math.max(...stages.map(s => s.sessions), 1);
  return (
    <div style={{ marginBottom: 16 }}>
      {stages.map(s => (
        <div key={s.stage} style={{ display: 'flex', alignItems: 'center', gap: 8, marginBottom: 4 }}>
          <span style={{ width: 170, fontSize: 12, textAlign: 'right' }}>{FUNNEL_LABEL[s.stage] ?? plainLabel(s.stage)}</span>
          <div style={{ background: 'var(--info)', height: 16, width: `${(s.sessions / max) * 60}%`, borderRadius: 3, minWidth: 2 }} />
          <span style={{ fontSize: 12 }}>{s.sessions.toLocaleString()}</span>
        </div>
      ))}
    </div>
  );
}
