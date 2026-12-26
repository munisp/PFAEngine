import { useState } from 'react';
import type { Api, IspoComplianceReport, IspoInstrument, IspoRegisterInput } from '../api';
import { naira } from '../api';

// IspoAdmin (Wave 15 Track C): the staff UI for Irrevocable Standing
// Payment Orders — employer-signed standing orders deducting pension
// contributions AT SOURCE from the employer's allocations (e.g. FAAC),
// adopted by e.g. Ondo State under its amended pension law.
//
// Register: one ACTIVE instrument per employer — registration atomically
// REVOKES/supersedes the prior. Waive: dual-controlled (waver !=
// registrar, 409 DUAL_CONTROL — surfaced below; the waver identity is
// the verified claims actor, X-Actor via the AUTH_DEV_MODE bridge).
// Compliance: the per-mille score over the unexcused deductions;
// SHORTFALL rows flag ISPO-provenance arrears for the PRA s.11 penalty
// accrual path (jobPenaltiesAccrue — not duplicated here).

const instColor: Record<string, string> = { ACTIVE: 'green', SUSPENDED: '#8a6d00', REVOKED: '#666' };
const dedColor: Record<string, string> = {
  EXECUTED: 'green', PARTIAL: '#0b5cad', SHORTFALL: 'crimson', WAIVED: '#666', EXPECTED: '#8a6d00',
};

function Badge({ label }: { label: string }) {
  const color = { ...instColor, ...dedColor }[label] ?? 'inherit';
  return (
    <strong style={{ color, border: `1px solid ${color}`, borderRadius: 3, padding: '0 4px', fontSize: '0.85em' }}>
      {label}
    </strong>
  );
}

// api errors arrive as "<status>: <body>" with a {error, code} JSON body
// (httpsrv.WriteError) — same convention as PenaltySettleForm.
function parseApiErr(e: unknown): { status: number; code: string; detail: string } {
  const m = /^(\d{3}):\s*(.*)$/s.exec(String(e));
  if (!m) return { status: 0, code: '', detail: String(e) };
  let code = '';
  let detail = m[2];
  try {
    const j = JSON.parse(m[2]) as { code?: string; error?: string };
    code = j.code ?? '';
    detail = j.error ?? m[2];
  } catch { /* non-JSON body — keep the raw text */ }
  return { status: Number(m[1]), code, detail };
}

export default function IspoAdmin({ api }: { api: Api }) {
  const [actor, setActor] = useState('staff-1');
  const [employerFilter, setEmployerFilter] = useState('');
  const [instruments, setInstruments] = useState<IspoInstrument[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [msg, setMsg] = useState('');
  const [busy, setBusy] = useState(false);

  async function guard(fn: () => Promise<void>) {
    setBusy(true); setMsg('');
    try { await fn(); } catch (e) {
      const err = parseApiErr(e);
      setMsg(`${err.status ? `${err.status} ` : ''}${err.code ? `${err.code}: ` : ''}${err.detail}`);
    } finally { setBusy(false); }
  }

  async function load() {
    await guard(async () => {
      const r = await api.ispoInstruments(employerFilter);
      setInstruments(r.instruments ?? []);
      setLoaded(true);
    });
  }

  async function register(body: IspoRegisterInput) {
    await guard(async () => {
      const r = await api.ispoRegister(actor.trim(), body);
      const list = await api.ispoInstruments(employerFilter);
      setInstruments(list.instruments ?? []);
      if (r.superseded) {
        setMsg(`Registered ${r.instrument.id} — prior instrument ${r.superseded.id} was REVOKED (superseded).`);
      }
    });
  }

  return (
    <section>
      <h2>ISPO — standing payment orders</h2>
      <p>
        Irrevocable Standing Payment Orders deduct pension contributions at source from employer
        allocations. One ACTIVE instrument per employer; a new registration supersedes (revokes)
        the prior. Waivers are dual-controlled — the waver must differ from the registrar.
      </p>
      <p>
        Staff actor:{' '}
        <input value={actor} onChange={e => setActor(e.target.value)} style={{ width: 120 }} />
        {' '}Employer filter:{' '}
        <input value={employerFilter} onChange={e => setEmployerFilter(e.target.value)} placeholder="(all employers)" />
        {' '}<button disabled={busy} onClick={() => void load()}>Load register</button>
      </p>
      {msg && <p style={{ color: 'crimson', whiteSpace: 'pre-wrap' }}>{msg}</p>}

      {loaded && (
        <>
          <h3>Instrument register</h3>
          {instruments.length === 0 ? (
            <p>No instruments on record.</p>
          ) : (
            <table style={{ width: '100%', borderCollapse: 'collapse' }} border={1} cellPadding={4}>
              <thead>
                <tr>
                  <th>ID</th><th>Employer</th><th>Issuer ref</th><th>Kind</th><th>Amount / schedule</th>
                  <th>Signed</th><th>Effective</th><th>Registrar</th><th>Status</th>
                </tr>
              </thead>
              <tbody>
                {instruments.map(i => (
                  <tr key={i.id}>
                    <td>{i.id}</td>
                    <td>{i.employer_id}</td>
                    <td>{i.issuer_ref}</td>
                    <td>{i.kind}</td>
                    <td>
                      {i.kind === 'FIXED_AMOUNT'
                        ? (i.amount_kobo != null ? `${naira(i.amount_kobo)} / period` : '-')
                        : (i.payroll_schedule_ref ?? '-')}
                    </td>
                    <td>{i.signed_on.slice(0, 10)}</td>
                    <td>{i.effective_from.slice(0, 10)}</td>
                    <td>{i.registered_by ?? '-'}</td>
                    <td>
                      <Badge label={i.status} />
                      {i.revoked_on && <><br /><small>revoked {i.revoked_on.slice(0, 10)}</small></>}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </>
      )}

      <RegisterForm busy={busy} onRegister={register} />
      <WaiveForm busy={busy} actor={actor.trim()} api={api} instruments={instruments} />
      <CompliancePanel busy={busy} api={api} />
    </section>
  );
}

// RegisterForm captures a new standing order. FIXED_AMOUNT carries
// amount_kobo; SCHEDULE_LINKED derives the deduction from the employer's
// payroll schedule gross (payroll_schedule_ref) — the server rejects a
// kind with the wrong companion field set.
function RegisterForm({ busy, onRegister }: {
  busy: boolean;
  onRegister: (body: IspoRegisterInput) => void;
}) {
  const [employerId, setEmployerId] = useState('');
  const [issuerRef, setIssuerRef] = useState('');
  const [kind, setKind] = useState<'FIXED_AMOUNT' | 'SCHEDULE_LINKED'>('FIXED_AMOUNT');
  const [amount, setAmount] = useState('');
  const [scheduleRef, setScheduleRef] = useState('');
  const [signedOn, setSignedOn] = useState('');
  const [effectiveFrom, setEffectiveFrom] = useState('');

  const valid = employerId.trim() && issuerRef.trim() && signedOn && effectiveFrom &&
    (kind === 'FIXED_AMOUNT' ? Number(amount) > 0 : scheduleRef.trim());

  function submit() {
    onRegister({
      employer_id: employerId.trim(),
      issuer_ref: issuerRef.trim(),
      kind,
      ...(kind === 'FIXED_AMOUNT' ? { amount_kobo: Number(amount) } : { payroll_schedule_ref: scheduleRef.trim() }),
      signed_on: signedOn,
      effective_from: effectiveFrom,
    });
  }

  return (
    <details style={{ margin: '16px 0', border: '1px solid #ccc', padding: 12 }}>
      <summary><strong>Register instrument</strong> (supersedes the employer's prior ACTIVE order)</summary>
      <p style={{ display: 'flex', flexWrap: 'wrap', gap: 8, alignItems: 'center' }}>
        <input placeholder="Employer ID" value={employerId} onChange={e => setEmployerId(e.target.value)} />
        <input placeholder="Issuer ref (standing-order ref)" value={issuerRef} onChange={e => setIssuerRef(e.target.value)} style={{ width: 200 }} />
        <select value={kind} onChange={e => setKind(e.target.value as 'FIXED_AMOUNT' | 'SCHEDULE_LINKED')}>
          <option value="FIXED_AMOUNT">FIXED_AMOUNT</option>
          <option value="SCHEDULE_LINKED">SCHEDULE_LINKED</option>
        </select>
        {kind === 'FIXED_AMOUNT' ? (
          <input placeholder="Amount (kobo) / period" type="number" min={1} value={amount} onChange={e => setAmount(e.target.value)} style={{ width: 150 }} />
        ) : (
          <input placeholder="Payroll schedule ref" value={scheduleRef} onChange={e => setScheduleRef(e.target.value)} style={{ width: 180 }} />
        )}
        <input placeholder="Signed YYYY-MM-DD" value={signedOn} onChange={e => setSignedOn(e.target.value)} style={{ width: 150 }} />
        <input placeholder="Effective YYYY-MM-DD" value={effectiveFrom} onChange={e => setEffectiveFrom(e.target.value)} style={{ width: 160 }} />
        <button disabled={busy || !valid} onClick={submit}>Register</button>
        {kind === 'FIXED_AMOUNT' && Number(amount) > 0 && <span>= {naira(Number(amount))}</span>}
      </p>
    </details>
  );
}

// WaiveForm waives one SHORTFALL/PARTIAL deduction under dual control —
// the waver must differ from the instrument's registrar (the server
// enforces it with 409 DUAL_CONTROL; surfaced as a distinct notice).
function WaiveForm({ busy, actor, api, instruments }: {
  busy: boolean;
  actor: string;
  api: Api;
  instruments: IspoInstrument[];
}) {
  const [instrumentId, setInstrumentId] = useState('');
  const [period, setPeriod] = useState('');
  const [reason, setReason] = useState('');
  const [status, setStatus] = useState<{ kind: 'ok' | 'error'; text: string }>();
  const [running, setRunning] = useState(false);

  const registrar = instruments.find(i => i.id === instrumentId.trim())?.registered_by;
  const sameActor = registrar !== undefined && registrar !== '' && registrar === actor;

  async function waive() {
    setRunning(true); setStatus(undefined);
    try {
      const r = await api.ispoWaive(actor, instrumentId.trim(), period.trim(), reason.trim());
      setStatus({
        kind: 'ok',
        text: `Waived ${r.deduction.instrument_id} period ${r.deduction.period} by ${r.deduction.waived_by ?? actor} — status ${r.deduction.status}.`,
      });
    } catch (e) {
      const err = parseApiErr(e);
      if (err.code === 'DUAL_CONTROL') {
        setStatus({
          kind: 'error',
          text: `Dual control violation: ${err.detail}. The waver (${actor || 'claims actor'}) must differ from the registrar${registrar ? ` (${registrar})` : ''} — have another staff officer perform the waiver.`,
        });
      } else if (err.code === 'CONFLICT') {
        setStatus({ kind: 'error', text: `Not waivable: ${err.detail} — only SHORTFALL or PARTIAL deductions can be waived.` });
      } else if (err.status === 404) {
        setStatus({ kind: 'error', text: `Not found: ${err.detail} — check the instrument ID and YYYY-MM period.` });
      } else {
        setStatus({ kind: 'error', text: `${err.status ? `${err.status} ` : ''}${err.code ? `${err.code}: ` : ''}${err.detail}` });
      }
    } finally {
      setRunning(false);
    }
  }

  return (
    <details style={{ margin: '16px 0', border: '1px solid #ccc', padding: 12 }}>
      <summary><strong>Waive deduction</strong> (dual control: waver ≠ registrar)</summary>
      <p style={{ display: 'flex', flexWrap: 'wrap', gap: 8, alignItems: 'center' }}>
        <input
          placeholder="Instrument ID"
          value={instrumentId}
          onChange={e => setInstrumentId(e.target.value)}
          list="ispo-instrument-ids"
          style={{ width: 180 }}
        />
        <datalist id="ispo-instrument-ids">
          {instruments.map(i => <option key={i.id} value={i.id}>{i.employer_id}</option>)}
        </datalist>
        <input placeholder="Period YYYY-MM" value={period} onChange={e => setPeriod(e.target.value)} style={{ width: 120 }} />
        <input placeholder="Reason (required)" value={reason} onChange={e => setReason(e.target.value)} style={{ width: 260 }} />
        <button
          disabled={busy || running || !instrumentId.trim() || !period.trim() || !reason.trim() || sameActor}
          title={sameActor ? `Dual control: the waver must differ from the registrar (${registrar})` : undefined}
          onClick={() => void waive()}
        >
          Waive
        </button>
      </p>
      {sameActor && (
        <p style={{ color: 'crimson' }}>
          Dual control: the current actor ({actor}) is this instrument's registrar — a different
          staff officer must perform the waiver.
        </p>
      )}
      {status && (
        <p style={{ color: status.kind === 'error' ? 'crimson' : 'green', whiteSpace: 'pre-wrap' }}>{status.text}</p>
      )}
    </details>
  );
}

// CompliancePanel renders the employer's ISPO compliance report: the
// per-mille score over the UNEXCUSED deductions (waived excused, EXPECTED
// not yet due). SHORTFALL rows are the ISPO-provenance arrears flag the
// PRA s.11 penalty accrual path consumes.
function CompliancePanel({ busy, api }: { busy: boolean; api: Api }) {
  const [employerId, setEmployerId] = useState('');
  const [from, setFrom] = useState('');
  const [to, setTo] = useState('');
  const [report, setReport] = useState<IspoComplianceReport>();
  const [err, setErr] = useState('');
  const [running, setRunning] = useState(false);

  async function load() {
    setRunning(true); setErr(''); setReport(undefined);
    try {
      const r = await api.ispoCompliance(employerId.trim(), from, to);
      setReport(r.report);
    } catch (e) {
      const p = parseApiErr(e);
      setErr(`${p.status ? `${p.status} ` : ''}${p.code ? `${p.code}: ` : ''}${p.detail}`);
    } finally {
      setRunning(false);
    }
  }

  const mille = report?.compliance_mille ?? 0;
  const pct = (mille / 10).toFixed(1);
  return (
    <>
      <h3>Compliance report</h3>
      <p style={{ display: 'flex', flexWrap: 'wrap', gap: 8, alignItems: 'center' }}>
        <input placeholder="Employer ID" value={employerId} onChange={e => setEmployerId(e.target.value)} />
        <input placeholder="From YYYY-MM" value={from} onChange={e => setFrom(e.target.value)} style={{ width: 110 }} />
        <input placeholder="To YYYY-MM" value={to} onChange={e => setTo(e.target.value)} style={{ width: 110 }} />
        <button disabled={busy || running || !employerId.trim()} onClick={() => void load()}>Run report</button>
      </p>
      {err && <p style={{ color: 'crimson' }}>{err}</p>}
      {report && (
        <div style={{ border: '1px solid #ccc', padding: 12 }}>
          <p style={{ marginTop: 0 }}>
            <strong>{report.employer_id}</strong>{' '}
            {report.from_period || '…'} → {report.to_period || '…'} · compliance{' '}
            <strong style={{ color: mille >= 900 ? 'green' : mille >= 500 ? '#8a6d00' : 'crimson', fontSize: '1.2em' }}>
              {mille}‰ ({pct}%)
            </strong>
          </p>
          <table border={1} cellPadding={4} style={{ borderCollapse: 'collapse' }}>
            <thead>
              <tr><th>Periods</th><th>EXECUTED</th><th>PARTIAL</th><th>SHORTFALL</th><th>WAIVED (excused)</th></tr>
            </thead>
            <tbody>
              <tr>
                <td>{report.periods}</td>
                <td><Badge label="EXECUTED" /> {report.executed}</td>
                <td><Badge label="PARTIAL" /> {report.partial}</td>
                <td><Badge label="SHORTFALL" /> {report.shortfall}</td>
                <td><Badge label="WAIVED" /> {report.waived}</td>
              </tr>
            </tbody>
          </table>
          {report.shortfall > 0 && (
            <p style={{ color: 'crimson' }}>
              {report.shortfall} SHORTFALL period(s) — ISPO-provenance arrears flagged for the
              PRA 2014 s.11 penalty accrual path.
            </p>
          )}
        </div>
      )}
    </>
  );
}
