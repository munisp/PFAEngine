import { useEffect, useState } from 'react';
import { Api, naira } from '../api';
import { Badge, Empty, ErrMsg, Notice, parseApiErr } from '../ui';

// DiasporaOps (Wave 33 Track 4): the staff console for the diaspora
// remittance-to-pension rail — sponsors abroad fund family RSAs in
// USD/GBP/EUR, the platform locks an FX quote, external card/wire funding
// confirms via HMAC webhook, and settlement credits the RSA in NGN kobo
// (Dr diaspora-float / Cr member-rsa:{beneficiary}, ref
// diaspora:in:{remittanceID}).
//
// Panels: FX provider status (fail-closed surface — 503 FX_UNAVAILABLE
// server-side when unconfigured), the sponsor verification queue
// (activate/suspend), the remittance ledger view with status badges +
// refund (a compensating REV: entry, never an edit), and the standing
// schedules table.
//
// Local fetch helpers in-file (the central api.ts client is owned
// elsewhere); auth headers mirror the house Api client exactly.

// --- local types (mirror internal/diaspora JSON) ---

export interface DiasporaSponsor {
  id: string; tenant_id: string; full_name: string; country: string;
  email: string; id_doc_ref: string; status: string; created_at: string;
}

export interface DiasporaRemittance {
  id: string; tenant_id: string; sponsor_id: string; link_id: string;
  beneficiary_rsa: string; currency: string; amount_cents: number;
  fx_rate_micros: number; ngn_kobo: number; ledger_ref: string;
  status: string; schedule_id?: string; due_date?: string;
  ledger_entry_id?: string; created_at: string; settled_at?: string;
}

export interface DiasporaSchedule {
  id: string; tenant_id: string; sponsor_id: string; link_id: string;
  beneficiary_rsa: string; currency: string; amount_cents: number;
  cadence: string; active: boolean; next_run: string;
  last_run_date?: string; created_at: string;
}

export interface DiasporaFXStatus {
  configured: boolean;
  provider: string;
  rates: Record<string, number>;
  non_production?: boolean;
}

// --- local fetch helpers (same base/tenant/token conventions as Api) ---

async function diasporaReq<T>(api: Api, method: string, path: string, body?: unknown): Promise<T> {
  const res = await fetch(api.base + path, {
    method,
    headers: {
      'Content-Type': 'application/json',
      'X-Tenant-ID': api.tenantId,
      ...(api.token ? { Authorization: `Bearer ${api.token}` } : {}),
    },
    body: body ? JSON.stringify(body) : undefined,
  });
  if (!res.ok) throw new Error(`${res.status}: ${await res.text()}`);
  return res.json() as Promise<T>;
}

const listSponsors = (api: Api, status: string) =>
  diasporaReq<{ sponsors: DiasporaSponsor[] }>(api, 'GET',
    `/api/v1/diaspora/sponsors${status ? `?status=${encodeURIComponent(status)}` : ''}`);
const sponsorTransition = (api: Api, id: string, action: 'activate' | 'suspend') =>
  diasporaReq<{ sponsor: DiasporaSponsor }>(api, 'POST', `/api/v1/diaspora/sponsors/${id}/${action}`, {});
const listRemittances = (api: Api, status: string) =>
  diasporaReq<{ remittances: DiasporaRemittance[] }>(api, 'GET',
    `/api/v1/diaspora/remittances${status ? `?status=${encodeURIComponent(status)}` : ''}`);
const refundRemittance = (api: Api, id: string) =>
  diasporaReq<{ remittance: DiasporaRemittance }>(api, 'POST', `/api/v1/diaspora/remittances/${id}/refund`, {});
const listSchedules = (api: Api) =>
  diasporaReq<{ schedules: DiasporaSchedule[] }>(api, 'GET', '/api/v1/diaspora/schedules');
const fxStatus = (api: Api) =>
  diasporaReq<DiasporaFXStatus>(api, 'GET', '/api/v1/diaspora/fx-status');

const fcy = (cents: number, currency: string) =>
  `${(cents / 100).toLocaleString('en-GB', { minimumFractionDigits: 2 })} ${currency}`;

export default function DiasporaOps({ api }: { api: Api }) {
  const [fx, setFx] = useState<DiasporaFXStatus>();
  const [sponsors, setSponsors] = useState<DiasporaSponsor[]>([]);
  const [remittances, setRemittances] = useState<DiasporaRemittance[]>([]);
  const [schedules, setSchedules] = useState<DiasporaSchedule[]>([]);
  const [sponsorFilter, setSponsorFilter] = useState('PENDING_VERIFICATION');
  const [remitFilter, setRemitFilter] = useState('');
  const [loaded, setLoaded] = useState(false);
  const [msg, setMsg] = useState('');
  const [ok, setOk] = useState('');
  const [busy, setBusy] = useState('');
  const [refundTarget, setRefundTarget] = useState<DiasporaRemittance>();

  async function guard(key: string, fn: () => Promise<void>) {
    setBusy(key); setMsg(''); setOk('');
    try { await fn(); } catch (e) {
      const err = parseApiErr(e);
      setMsg(`${err.status ? `${err.status} ` : ''}${err.code ? `${err.code}: ` : ''}${err.detail}`);
    } finally { setBusy(''); }
  }

  // FX status loads on mount — the rail is fail-closed, so ops must see
  // provider health before touching the queue.
  useEffect(() => {
    void guard('fx', async () => { setFx(await fxStatus(api)); });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  async function loadAll() {
    await guard('load', async () => {
      const [sp, rm, sc] = await Promise.all([
        listSponsors(api, sponsorFilter), listRemittances(api, remitFilter), listSchedules(api),
      ]);
      setSponsors(sp.sponsors ?? []);
      setRemittances(rm.remittances ?? []);
      setSchedules(sc.schedules ?? []);
      setLoaded(true);
    });
  }

  async function transition(id: string, action: 'activate' | 'suspend') {
    await guard(`${action}:${id}`, async () => {
      const r = await sponsorTransition(api, id, action);
      setOk(`Sponsor ${r.sponsor.id} is now ${r.sponsor.status}.`);
      const sp = await listSponsors(api, sponsorFilter);
      setSponsors(sp.sponsors ?? []);
    });
  }

  async function refund(rem: DiasporaRemittance) {
    await guard(`refund:${rem.id}`, async () => {
      const r = await refundRemittance(api, rem.id);
      setOk(`Refunded ${r.remittance.id} — reversal ${'REV:' + r.remittance.ledger_ref} posted; status ${r.remittance.status}.`);
      setRefundTarget(undefined);
      const rm = await listRemittances(api, remitFilter);
      setRemittances(rm.remittances ?? []);
    });
  }

  return (
    <section>
      <h2>Diaspora remittances</h2>
      <p className="muted">
        Sponsors abroad fund family RSAs in USD/GBP/EUR. FX is locked at quote time; settlement
        credits the RSA in naira once the external card/wire funding confirms. Refunds post a
        compensating reversal — remittance history is never rewritten.
      </p>
      {ok && <p className="ok" role="status">{ok}</p>}
      <ErrMsg msg={msg} />

      <h3>FX provider</h3>
      {!fx ? (
        <p className="muted">{busy === 'fx' ? 'Checking provider…' : 'Provider status unavailable.'}</p>
      ) : !fx.configured ? (
        <Notice tone="danger">
          FX provider UNAVAILABLE — every quote fails closed (503 FX_UNAVAILABLE). Set
          DIASPORA_FX_URL (production rate feed) before go-live.
        </Notice>
      ) : (
        <div className="panel" data-testid="fx-status-card">
          <p style={{ marginTop: 0 }}>
            <Badge label={fx.non_production ? 'NON-PRODUCTION' : 'CONFIGURED'} tone={fx.non_production ? 'warn' : 'ok'} />{' '}
            <strong>{fx.provider}</strong>
          </p>
          {fx.non_production && (
            <Notice tone="warn">
              Static test provider (DIASPORA_FX_STATIC) — rates never move with the market. Dev/test
              only; never enable in production.
            </Notice>
          )}
          {Object.keys(fx.rates ?? {}).length > 0 && (
            <table className="table">
              <thead><tr><th>Pair</th><th className="num">Rate (NGN per unit)</th></tr></thead>
              <tbody>
                {Object.entries(fx.rates).map(([pair, micros]) => (
                  <tr key={pair}>
                    <td>{pair.replace('_', ' → ')}</td>
                    <td className="num">{(micros / 1_000_000).toLocaleString('en-NG', { minimumFractionDigits: 6 })}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      )}

      <h3>Sponsor queue</h3>
      <div className="toolbar">
        <select value={sponsorFilter} onChange={e => setSponsorFilter(e.target.value)} aria-label="Sponsor status filter">
          <option value="PENDING_VERIFICATION">PENDING_VERIFICATION</option>
          <option value="ACTIVE">ACTIVE</option>
          <option value="SUSPENDED">SUSPENDED</option>
          <option value="">All</option>
        </select>
        <button className="primary" disabled={busy !== ''} onClick={() => void loadAll()}>
          {busy === 'load' ? 'Loading…' : 'Load queue'}
        </button>
      </div>
      {loaded && (sponsors.length === 0 ? (
        <Empty title="No sponsors in this state" hint="Registrations arrive via ops intake (POST /api/v1/diaspora/sponsors)." />
      ) : (
        <table className="table">
          <thead>
            <tr><th>ID</th><th>Name</th><th>Country</th><th>Email</th><th>ID doc</th><th>Status</th><th>Action</th></tr>
          </thead>
          <tbody>
            {sponsors.map(s => (
              <tr key={s.id}>
                <td>{s.id}</td>
                <td>{s.full_name}</td>
                <td>{s.country}</td>
                <td>{s.email}</td>
                <td>{s.id_doc_ref || '—'}</td>
                <td><Badge label={s.status} /></td>
                <td>
                  {s.status !== 'ACTIVE' && (
                    <button disabled={busy !== ''} onClick={() => void transition(s.id, 'activate')}>
                      {busy === `activate:${s.id}` ? 'Activating…' : 'Activate'}
                    </button>
                  )}{' '}
                  {s.status === 'ACTIVE' && (
                    <button disabled={busy !== ''} onClick={() => void transition(s.id, 'suspend')}>
                      {busy === `suspend:${s.id}` ? 'Suspending…' : 'Suspend'}
                    </button>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      ))}

      {loaded && (
        <>
          <h3>Remittances</h3>
          <div className="toolbar">
            <select value={remitFilter} onChange={e => setRemitFilter(e.target.value)} aria-label="Remittance status filter">
              <option value="">All statuses</option>
              <option value="INITIATED">INITIATED</option>
              <option value="SETTLED">SETTLED</option>
              <option value="FAILED">FAILED</option>
              <option value="REFUNDED">REFUNDED</option>
            </select>
            <button className="primary" disabled={busy !== ''} onClick={() => void loadAll()}>Refresh</button>
          </div>
          {remittances.length === 0 ? (
            <Empty title="No remittances" hint="Initiated rows appear after a sponsor quote is funded." />
          ) : (
            <table className="table">
              <thead>
                <tr>
                  <th>ID</th><th>Sponsor</th><th>Beneficiary RSA</th><th className="num">FCY</th>
                  <th className="num">NGN</th><th>Status</th><th>Created</th><th></th>
                </tr>
              </thead>
              <tbody>
                {remittances.map(rem => (
                  <tr key={rem.id}>
                    <td>{rem.id}{rem.schedule_id && <><br /><small className="muted">via {rem.schedule_id}</small></>}</td>
                    <td>{rem.sponsor_id}</td>
                    <td>{rem.beneficiary_rsa}</td>
                    <td className="num">{fcy(rem.amount_cents, rem.currency)}</td>
                    <td className="num">{naira(rem.ngn_kobo)}</td>
                    <td><Badge label={rem.status} /></td>
                    <td>{rem.created_at.slice(0, 10)}</td>
                    <td>
                      {rem.status === 'SETTLED' && (
                        <button disabled={busy !== ''} onClick={() => setRefundTarget(rem)}>Refund</button>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}

          <h3>Standing schedules</h3>
          {schedules.length === 0 ? (
            <Empty title="No schedules" hint="Weekly/monthly standing remittances appear here." />
          ) : (
            <table className="table">
              <thead>
                <tr><th>ID</th><th>Sponsor</th><th>RSA</th><th className="num">Amount</th><th>Cadence</th><th>Next run</th><th>Active</th></tr>
              </thead>
              <tbody>
                {schedules.map(sc => (
                  <tr key={sc.id}>
                    <td>{sc.id}</td>
                    <td>{sc.sponsor_id}</td>
                    <td>{sc.beneficiary_rsa}</td>
                    <td className="num">{fcy(sc.amount_cents, sc.currency)}</td>
                    <td><Badge label={sc.cadence} tone="info" /></td>
                    <td>{sc.next_run.slice(0, 10)}</td>
                    <td><Badge label={sc.active ? 'ACTIVE' : 'PAUSED'} tone={sc.active ? 'ok' : 'muted'} /></td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </>
      )}

      {refundTarget && (
        <div className="panel" role="dialog" aria-label="Confirm refund">
          <p>
            Refund <strong>{refundTarget.id}</strong> ({fcy(refundTarget.amount_cents, refundTarget.currency)},{' '}
            {naira(refundTarget.ngn_kobo)})? This posts the exact ledger reversal
            (REV:{refundTarget.ledger_ref}) and marks the row REFUNDED — history is kept.
          </p>
          <button className="primary" disabled={busy !== ''} onClick={() => void refund(refundTarget)}>
            {busy === `refund:${refundTarget.id}` ? 'Refunding…' : 'Confirm refund'}
          </button>{' '}
          <button disabled={busy !== ''} onClick={() => setRefundTarget(undefined)}>Cancel</button>
        </div>
      )}
    </section>
  );
}
