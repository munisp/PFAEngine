import { useEffect, useState } from 'react';
import type { Api, EmployerRow, GroupLifeCoverage, GroupLifePolicy, GroupLifeRegisterInput, PCCApplication, PenaltySettleResult } from '../api';
import { naira } from '../api';
import { Badge, Empty, ErrMsg, parseApiErr } from '../ui';

// EmployerCompliance (Wave 13 Track G): the staff UI for the Wave-12
// employer-compliance surfaces — the PenCom PCC evidence-pack lifecycle
// (list, evidence display, refresh/submit/review under dual control, and
// the pack.pdf download) and the PRA 2014 s.4(5) group-life register
// (current + history, register, staff verify, statutory 3x coverage
// check). The employer-portal derives the staff identity from the
// X-Actor header, which the gateway sets from the signed-in officer.
// Default period year for a new application (hoisted: stable across renders).
const defaultPeriodYear = new Date().getFullYear().toString();

export default function EmployerCompliance({ api }: { api: Api }) {
  const [employerId, setEmployerId] = useState('');
  // The gateway replaces X-Actor with the signed-in officer, so no
  // actor is typed here.
  const actor = '';
  const [employers, setEmployers] = useState<EmployerRow[]>();
  useEffect(() => {
    api.employers().then(r => setEmployers(r.employers ?? [])).catch(() => setEmployers([]));
  }, [api]);
  const [apps, setApps] = useState<PCCApplication[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [selected, setSelected] = useState<PCCApplication>();
  const [year, setYear] = useState(defaultPeriodYear);
  const [rejectReason, setRejectReason] = useState('');
  const [gl, setGl] = useState<{ current: GroupLifePolicy | null; history: GroupLifePolicy[] }>();
  const [coverage, setCoverage] = useState<GroupLifeCoverage>();
  const [msg, setMsg] = useState('');
  const [busy, setBusy] = useState(false);
  // pending names the in-flight action — review/submit buttons show an
  // unmistakable pending state so a dual-control decision can never be
  // double-fired by a double-click.
  const [pending, setPending] = useState('');

  async function guard(fn: () => Promise<void>, pendingKey = '') {
    setBusy(true); setPending(pendingKey); setMsg('');
    try { await fn(); } catch (e) {
      const err = parseApiErr(e);
      setMsg(`${err.status ? `${err.status} ` : ''}${err.code ? `${err.code}: ` : ''}${err.detail}`);
    } finally { setBusy(false); setPending(''); }
  }

  async function loadAll() {
    await guard(async () => {
      const [a, g, c] = await Promise.all([
        api.pccApplications(employerId),
        api.groupLifeGet(employerId, actor),
        api.groupLifeCoverage(employerId, actor),
      ]);
      setApps(a.applications ?? []);
      setLoaded(true);
      setSelected(undefined);
      setGl({ current: g.current, history: g.history ?? [] });
      setCoverage(c);
    }, 'load');
  }

  // Refetch just the PCC applications (the evidence packs carry the
  // settlement-netted penalties_outstanding_kobo — the settlement
  // section's outstanding figure refreshes through this).
  async function reloadApps() {
    const list = await api.pccApplications(employerId);
    setApps(list.applications ?? []);
  }

  async function pccAction(key: string, fn: () => Promise<{ application: PCCApplication }>) {
    await guard(async () => {
      const r = await fn();
      setSelected(r.application);
      const list = await api.pccApplications(employerId);
      setApps(list.applications ?? []);
    }, key);
  }

  async function downloadPdf(appId: string) {
    await guard(async () => {
      const blob = await api.pccPackPdf(employerId, appId, actor);
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = `pcc-pack-${appId}.pdf`;
      a.click();
      URL.revokeObjectURL(url);
    }, `pdf-${appId}`);
  }

  const ev = selected?.evidence;
  // Outstanding penalty figure for the settlement section: prefer the
  // selected application's evidence pack (the freshest netting), else the
  // highest penalties_outstanding_kobo across the loaded applications.
  const evidenceOutstanding = ev?.remittance.penalties_outstanding_kobo;
  const listOutstanding = apps.reduce((m, a) => Math.max(m, a.penalties_outstanding_kobo ?? 0), 0);
  return (
    <section>
      <h2>Employer compliance</h2>
      <p className="muted">
        Pension clearance certificate applications, with their evidence (remittances and group
        life cover), and the group life register. A second officer reviews every application.
      </p>
      <div className="toolbar">
        <label>
          Employer:{' '}
          <select value={employerId} onChange={e => setEmployerId(e.target.value)}>
            <option value="">{employers === undefined ? 'Loading employers…' : employers.length ? 'Choose an employer' : 'No employers registered'}</option>
            {(employers ?? []).map(e => (
              <option key={e.id} value={e.id}>{e.name}{e.rc_number ? ` (RC ${e.rc_number})` : ''}</option>
            ))}
          </select>
        </label>
        <button className="primary" disabled={busy || !employerId.trim()} onClick={() => void loadAll()}>
          {pending === 'load' ? 'Loading…' : 'Load'}
        </button>
      </div>
      <ErrMsg msg={msg} />
      {!loaded && !busy && (
        <Empty
          title="Nothing loaded yet"
          hint="Enter an employer ID and press Load to fetch the PCC applications and group-life register."
        />
      )}

      {apps.length > 0 && (
        <>
          <h3>Clearance certificate applications</h3>
          <div className="toolbar">
            <label>
              New application, period year:{' '}
              <input value={year} onChange={e => setYear(e.target.value)} style={{ width: 80 }} inputMode="numeric" />
            </label>
            <button disabled={busy} onClick={() => void pccAction('create', () => api.pccCreate(employerId, actor, parseInt(year, 10)))}>
              {pending === 'create' ? 'Opening…' : 'Start a new application'}
            </button>
          </div>
          <table className="table">
            <thead>
              <tr>
                <th>ID</th><th>Year</th><th>Status</th><th>Contributions</th><th>Group life</th>
                <th className="num">Penalties</th><th>Cert ref</th><th>Actions</th>
              </tr>
            </thead>
            <tbody>
              {apps.map(a => (
                <tr key={a.id} className={selected?.id === a.id ? 'selected' : undefined}>
                  <td>
                    <button className="ghost" onClick={() => setSelected(a)}>{a.id}</button>
                  </td>
                  <td>{a.period_year}</td>
                  <td><Badge label={a.status} /></td>
                  <td><Badge label={a.contributions_clear ? 'CLEAR' : 'ARREARS'} /></td>
                  <td><Badge label={a.group_life_valid ? 'VALID' : 'INVALID'} /></td>
                  <td className="num">{naira(a.penalties_outstanding_kobo)}</td>
                  <td>{a.cert_ref ?? '-'}</td>
                  <td>
                    <span className="row-actions">
                      {(a.status === 'DRAFT' || a.status === 'EVIDENCE_READY') && (
                        <button disabled={busy} onClick={() => void pccAction(`refresh-${a.id}`, () => api.pccRefresh(employerId, a.id, actor))}>
                          {pending === `refresh-${a.id}` ? 'Refreshing…' : 'Refresh'}
                        </button>
                      )}
                      {a.status === 'EVIDENCE_READY' && (
                        <button className="primary" disabled={busy} onClick={() => void pccAction(`submit-${a.id}`, () => api.pccSubmit(employerId, a.id, actor))}>
                          {pending === `submit-${a.id}` ? 'Submitting…' : 'Submit'}
                        </button>
                      )}
                      {a.status === 'SUBMITTED' && (
                        <>
                          <button
                            className="primary"
                            disabled={busy}
                            title="Dual control: the reviewer must differ from the submitter"
                            onClick={() => void pccAction(`approve-${a.id}`, () => api.pccReview(employerId, a.id, actor, 'APPROVE', ''))}
                          >
                            {pending === `approve-${a.id}` ? 'Approving…' : 'Approve'}
                          </button>
                          <button
                            className="danger"
                            disabled={busy || !rejectReason.trim()}
                            title={rejectReason.trim() ? 'Dual control: the reviewer must differ from the submitter' : 'Enter a reject reason first'}
                            onClick={() => void pccAction(`reject-${a.id}`, () => api.pccReview(employerId, a.id, actor, 'REJECT', rejectReason))}
                          >
                            {pending === `reject-${a.id}` ? 'Rejecting…' : 'Reject'}
                          </button>
                        </>
                      )}
                      <button disabled={busy} onClick={() => void downloadPdf(a.id)}>
                        {pending === `pdf-${a.id}` ? 'Downloading…' : 'pack.pdf'}
                      </button>
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
          <div className="toolbar">
            <label>
              Reject reason:{' '}
              <input value={rejectReason} onChange={e => setRejectReason(e.target.value)} style={{ width: 320 }} />
            </label>
          </div>
        </>
      )}

      {selected && (
        <>
          <h3>Evidence pack — {selected.id}</h3>
          {ev ? (
            <div className="panel" style={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: 16 }}>
              <div>
                <h4>Remittance findings ({ev.remittance.source})</h4>
                <ul>
                  <li>Clear: <Badge label={ev.remittance.clear ? 'YES' : 'NO'} /></li>
                  <li>Outstanding penalty charges: {ev.remittance.outstanding_penalty_charges}</li>
                  <li>Penalties outstanding: {naira(ev.remittance.penalties_outstanding_kobo)}</li>
                  <li>Periods with arrears: {ev.remittance.periods_with_arrears}</li>
                </ul>
                <h4>Group life ({ev.group_life.source})</h4>
                <ul>
                  <li>Valid: <Badge label={ev.group_life.valid ? 'YES' : 'NO'} /></li>
                  {ev.group_life.detail && <li>{ev.group_life.detail}</li>}
                </ul>
              </div>
              <div>
                <h4>Review trail</h4>
                <ul>
                  <li>Submitted by: {selected.submitted_by ?? '-'}</li>
                  <li>Reviewed by: {selected.reviewed_by ?? '-'}</li>
                  <li>Cert ref: {selected.cert_ref ?? '-'}</li>
                  <li>Issued: {selected.issued_at ?? '-'}</li>
                  <li>Expires: {selected.expires_at ?? '-'}</li>
                  {selected.notes && <li>Notes: {selected.notes}</li>}
                </ul>
                <h4>Findings</h4>
                <ul>
                  {(ev.findings ?? []).map((f, i) => <li key={i}>{f}</li>)}
                  {(ev.findings ?? []).length === 0 && <li className="muted">none</li>}
                </ul>
              </div>
            </div>
          ) : (
            <p className="muted">No evidence pack generated yet — refresh the application first.</p>
          )}
        </>
      )}

      {gl && (
        <>
          <h3>Late-payment penalties</h3>
          <PenaltySettleForm
            busy={busy}
            employerId={employerId}
            actor={actor}
            api={api}
            evidenceOutstanding={evidenceOutstanding}
            listOutstanding={listOutstanding}
            onRefresh={reloadApps}
          />
        </>
      )}

      {gl && (
        <>
          <h3>Group life cover</h3>
          <GroupLifeRegisterForm
            busy={busy}
            onRegister={body => void guard(async () => {
              await api.groupLifeRegister(employerId, actor, body);
              const g = await api.groupLifeGet(employerId, actor);
              setGl({ current: g.current, history: g.history ?? [] });
            }, 'gl-register')}
          />
          {gl.current ? (
            <p>
              Current policy: <strong>{gl.current.policy_number}</strong> ({gl.current.insurer_name}) —
              cover {naira(gl.current.coverage_kobo)} for {gl.current.employees_covered} employees,
              expires {gl.current.expires_on.slice(0, 10)}
              {gl.current.verified_by
                ? ` — verified by ${gl.current.verified_by}`
                : (
                  <>
                    {' '}
                    <button
                      className="primary"
                      disabled={busy}
                      onClick={() => void guard(async () => {
                        await api.groupLifeVerify(employerId, gl.current!.id, actor);
                        const g = await api.groupLifeGet(employerId, actor);
                        setGl({ current: g.current, history: g.history ?? [] });
                      }, 'gl-verify')}
                    >
                      {pending === 'gl-verify' ? 'Verifying…' : 'Verify certificate'}
                    </button>
                  </>
                )}
            </p>
          ) : (
            <Empty title="No ACTIVE group life policy on record." />
          )}
          {coverage && (
            <p>
              {coverage.data_gap ? (
                <>Cover must be at least three times each employee's yearly pay. This check runs once the
                  employer's payroll figures are in; until then it is not marked as passed.</>
              ) : (
                <>Cover must be at least three times each employee's yearly pay: yearly pay
                  {' '}{naira(coverage.annual_emolument_kobo)}, cover needed {naira(coverage.required_kobo)} —{' '}
                  {coverage.covered
                    ? <Badge label="Enough cover" tone="ok" />
                    : <Badge label={`Short by ${naira(coverage.shortfall_kobo)}`} tone="err" />}</>
              )}
              {' '}· employer status: <Badge label={coverage.compliance_state} />
            </p>
          )}
          {gl.history.length > 0 && (
            <table className="table">
              <thead>
                <tr>
                  <th>Policy</th><th>Insurer</th><th className="num">Cover</th><th className="num">Premium</th>
                  <th className="num">Employees</th><th>Starts</th><th>Expires</th><th>Status</th><th>Verified</th>
                </tr>
              </thead>
              <tbody>
                {gl.history.map(p => (
                  <tr key={p.id}>
                    <td>{p.policy_number}</td>
                    <td>{p.insurer_name}</td>
                    <td className="num">{naira(p.coverage_kobo)}</td>
                    <td className="num">{naira(p.premium_kobo)}</td>
                    <td className="num">{p.employees_covered}</td>
                    <td>{p.starts_on.slice(0, 10)}</td>
                    <td>{p.expires_on.slice(0, 10)}</td>
                    <td><Badge label={p.status} /></td>
                    <td>{p.verified_by ?? '-'}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </>
      )}
    </section>
  );
}

// PenaltySettleForm records an employer's payment of accrued PRA 2014
// s.11 late-remittance penalty charges (POST
// /v1/employers/{id}/penalties/settle). Full settlement only: the server
// nets the outstanding charges on the WORM ledger and rejects anything
// short with 400 AMOUNT_MISMATCH (the expected total comes back in the
// error detail). There is no public GET for outstanding penalties, so
// the amount field is prefilled from the PCC evidence pack's
// penalties_outstanding_kobo when one has been generated, and the 400
// mismatch is the guard otherwise. A double-settle is a 409
// ALREADY_SETTLED (idempotent — notice + refresh); without the durable
// ledger (DATABASE_URL) the route is a 503 SETTLEMENT_UNAVAILABLE.
function PenaltySettleForm({ busy, employerId, actor, api, evidenceOutstanding, listOutstanding, onRefresh }: {
  busy: boolean;
  employerId: string;
  actor: string;
  api: Api;
  evidenceOutstanding: number | undefined;
  listOutstanding: number;
  onRefresh: () => Promise<void>;
}) {
  const [period, setPeriod] = useState('');
  const [month, setMonth] = useState('');
  const [amount, setAmount] = useState('');
  const [bankRef, setBankRef] = useState('');
  const [status, setStatus] = useState<{ kind: 'ok' | 'info' | 'error'; text: string }>();
  const [result, setResult] = useState<PenaltySettleResult['settlement']>();
  const [running, setRunning] = useState(false);

  async function settle() {
    const amountKobo = Number(amount) || 0;
    const monthNum = month.trim() === '' ? 0 : Number(month) || 0;
    const scope = monthNum > 0 ? `${period} month ${monthNum}` : `${period} (whole period)`;
    // Full-settlement-only warning before any money movement.
    if (!window.confirm(
      `Settle penalty charges for ${scope}?\n\n` +
      `Amount: ${naira(amountKobo)}\nBank ref: ${bankRef.trim()}\n\n` +
      'Full settlement only — a short amount is rejected and a settled charge cannot be settled twice. Proceed?',
    )) return;
    setRunning(true); setStatus(undefined); setResult(undefined);
    try {
      const r = await api.penaltiesSettle(employerId, actor, {
        period: period.trim(), month: monthNum, amount_kobo: amountKobo, bank_ref: bankRef.trim(),
      });
      setResult(r.settlement);
      setStatus({
        kind: 'ok',
        text: `Settled ${naira(r.settlement.total_kobo)} — ${r.settlement.entries.length} WORM ledger ${r.settlement.entries.length === 1 ? 'entry' : 'entries'} posted (bank ref ${r.settlement.bank_ref}).`,
      });
      await onRefresh();
    } catch (e) {
      const err = parseApiErr(e);
      if (err.status === 409 || err.code === 'ALREADY_SETTLED') {
        setStatus({ kind: 'info', text: `Already settled: ${err.detail} — refreshing the outstanding figures.` });
        await onRefresh().catch(() => undefined);
      } else if (err.code === 'AMOUNT_MISMATCH') {
        // Detail: "amount_kobo <entered> does not equal the outstanding total <expected> (full settlement only)"
        const expected = /outstanding total (\d+)/.exec(err.detail);
        setStatus({
          kind: 'error',
          text: expected
            ? `Amount mismatch — the server expects ${naira(Number(expected[1]))} (full settlement only); you entered ${naira(amountKobo)}.`
            : `Amount mismatch: ${err.detail}`,
        });
      } else if (err.status === 503 || err.code === 'SETTLEMENT_UNAVAILABLE') {
        setStatus({ kind: 'error', text: 'Penalty settlement is unavailable: the durable ledger (DATABASE_URL) is not configured — no money can move. Contact the platform operator.' });
      } else if (err.code === 'NO_OUTSTANDING_CHARGE') {
        setStatus({ kind: 'info', text: `Nothing to settle: ${err.detail}.` });
      } else {
        setStatus({ kind: 'error', text: `${err.status || ''} ${err.detail}`.trim() });
      }
    } finally {
      setRunning(false);
    }
  }

  const disabled = busy || running || !period.trim() || !(Number(amount) > 0) || !bankRef.trim();
  return (
    <div className="panel">
      <p style={{ marginTop: 0 }}>
        Outstanding penalty figure:{' '}
        {evidenceOutstanding !== undefined ? (
          <><strong>{naira(evidenceOutstanding)}</strong> (selected evidence pack)</>
        ) : (
          <><strong>{naira(listOutstanding)}</strong> (PCC applications list — refresh an application for the live netting)</>
        )}
        {' '}
        <button type="button" onClick={() => setAmount(String(evidenceOutstanding ?? listOutstanding))}>
          Use as amount
        </button>
        . <span className="muted">The server recomputes the true outstanding total from the ledger — a short
        amount is rejected with the exact expected figure (full settlement only).</span>
      </p>
      <p style={{ display: 'flex', flexWrap: 'wrap', gap: 8, alignItems: 'center' }}>
        <input placeholder="Period YYYY-MM" value={period} onChange={e => setPeriod(e.target.value)} style={{ width: 110 }} />
        <input placeholder="Month (optional)" type="number" min={1} max={120} value={month} onChange={e => setMonth(e.target.value)} style={{ width: 130 }} title="Leave blank to settle the whole period" />
        <input placeholder="Amount in kobo (₦1 = 100)" type="number" min={1} value={amount} onChange={e => setAmount(e.target.value)} style={{ width: 140 }} />
        <input placeholder="Bank payment ref" value={bankRef} onChange={e => setBankRef(e.target.value)} style={{ width: 200 }} />
        <button className="primary" disabled={disabled} onClick={() => void settle()}>
          {running ? 'Settling…' : 'Settle penalties'}
        </button>
        {Number(amount) > 0 && <span className="muted">= {naira(Number(amount))}</span>}
      </p>
      {status && (
        <p className={status.kind === 'error' ? 'err' : status.kind === 'ok' ? 'ok' : 'muted'} role={status.kind === 'error' ? 'alert' : 'status'}>
          {status.text}
        </p>
      )}
      {result && (
        <table className="table">
          <thead>
            <tr><th>Settle reference</th><th>Ledger entry</th><th className="num">Amount</th></tr>
          </thead>
          <tbody>
            {result.entries.map(en => (
              <tr key={en.entry_id}>
                <td>{en.reference}</td>
                <td>{en.entry_id}</td>
                <td className="num">{naira(en.amount_kobo)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}

// GroupLifeRegisterForm captures a new group-life policy (registration
// auto-supersedes the prior ACTIVE policy server-side).
function GroupLifeRegisterForm({ busy, onRegister }: {
  busy: boolean;
  onRegister: (body: GroupLifeRegisterInput) => void;
}) {
  const [f, setF] = useState<GroupLifeRegisterInput>({
    insurer_name: '', insurer_licence: '', policy_number: '',
    coverage_kobo: 0, premium_kobo: 0, employees_covered: 0,
    starts_on: '', expires_on: '', evidence_ref: '',
  });
  const set = (k: keyof GroupLifeRegisterInput, v: string) =>
    setF(prev => ({ ...prev, [k]: k.endsWith('kobo') || k === 'employees_covered' ? Number(v) || 0 : v }));
  return (
    <details>
      <summary>Register a new policy</summary>
      <p style={{ display: 'flex', flexWrap: 'wrap', gap: 8 }}>
        <input placeholder="Insurer name" value={f.insurer_name} onChange={e => set('insurer_name', e.target.value)} />
        <input placeholder="NAICOM licence" value={f.insurer_licence} onChange={e => set('insurer_licence', e.target.value)} />
        <input placeholder="Policy number" value={f.policy_number} onChange={e => set('policy_number', e.target.value)} />
        <input placeholder="Coverage (kobo)" type="number" onChange={e => set('coverage_kobo', e.target.value)} />
        <input placeholder="Premium paid (kobo)" type="number" onChange={e => set('premium_kobo', e.target.value)} />
        <input placeholder="Employees covered" type="number" onChange={e => set('employees_covered', e.target.value)} />
        <input placeholder="Starts YYYY-MM-DD" value={f.starts_on} onChange={e => set('starts_on', e.target.value)} />
        <input placeholder="Expires YYYY-MM-DD" value={f.expires_on} onChange={e => set('expires_on', e.target.value)} />
        <input placeholder="Evidence doc ref" value={f.evidence_ref} onChange={e => set('evidence_ref', e.target.value)} />
        <button
          className="primary"
          disabled={busy || !f.insurer_name.trim() || !f.policy_number.trim() || !f.starts_on || !f.expires_on}
          onClick={() => onRegister(f)}
        >
          {busy ? 'Working…' : 'Register policy'}
        </button>
      </p>
    </details>
  );
}
