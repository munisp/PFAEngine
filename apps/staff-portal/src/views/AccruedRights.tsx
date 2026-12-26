import { useEffect, useState } from 'react';
import type { AccruedCreateInput, AccruedRight, AccruedRun, Api, BondFundStatus } from '../api';
import { naira } from '../api';
import { Badge, Empty, ErrMsg, Notice, parseApiErr } from '../ui';

// AccruedRights (Wave 15 Track B): the actuary/staff UI for the
// accrued-rights actuarial valuation runs — pre-CPS Defined Benefits
// members carry ACCRUED PENSION RIGHTS the employer must fund (federally
// a COBRA bond; states via the RBBRFA).
//
// THE MODEL IS AN ASSUMED-MODEL: every backend response carries
// actuarial_review_required=true — these numbers are bond-documentation
// inputs pending actuary sign-off, never actuarial advice. The banner
// below is therefore permanent and prominent, not dismissible.
//
// Dual control: COMPUTED -> REVIEWED (reviewer != computer, engine-
// enforced) -> SUBMITTED (terminal; the only status the RBBRFA
// Outstanding liability seam / funded ratio counts). The actor input
// goes in the X-Actor header (honoured via the AUTH_DEV_MODE bridge;
// production takes the verified claims actor).

export default function AccruedRights({ api }: { api: Api }) {
  const [actor, setActor] = useState('staff-1');
  const [runs, setRuns] = useState<AccruedRun[]>([]);
  const [funded, setFunded] = useState<Record<string, BondFundStatus | 'unavailable'>>({});
  const [selected, setSelected] = useState<AccruedRun>();
  const [rights, setRights] = useState<AccruedRight[]>([]);
  const [outstanding, setOutstanding] = useState<{ kobo: number; note: string }>();
  const [msg, setMsg] = useState('');
  const [busy, setBusy] = useState(false);
  // pending names the in-flight action so dual-control steps (Review,
  // Submit) show an unmistakable pending state — an approval can never be
  // double-fired by a double-click.
  const [pending, setPending] = useState('');

  async function guard(fn: () => Promise<void>, pendingKey = '') {
    setBusy(true); setPending(pendingKey); setMsg('');
    try { await fn(); } catch (e) {
      const err = parseApiErr(e);
      if (err.status === 422 && /dual control/i.test(err.detail)) {
        setMsg(`Dual control: ${err.detail} — the reviewer must be a different staff actor from the computer.`);
      } else if (err.status === 409 || err.code === 'BAD_STATE') {
        setMsg(`Lifecycle conflict: ${err.detail} (COMPUTED -> REVIEWED -> SUBMITTED only).`);
      } else {
        setMsg(`${err.status ? `${err.status} ` : ''}${err.code ? `${err.code}: ` : ''}${err.detail}`);
      }
    } finally { setBusy(false); setPending(''); }
  }

  // Funded ratio per employer (RBBRFA projection, Wave 15 Track A): null
  // ratio = liability unverified — never a fabricated number.
  async function loadFunded(list: AccruedRun[]) {
    const employers = [...new Set(list.map(r => r.employer_id))];
    const entries = await Promise.all(employers.map(async emp => {
      try {
        const r = await api.bondFundStatus(emp);
        return [emp, r.status] as const;
      } catch {
        return [emp, 'unavailable'] as const;
      }
    }));
    setFunded(Object.fromEntries(entries));
  }

  async function loadRuns() {
    await guard(async () => {
      const r = await api.accruedRuns();
      const list = r.runs ?? [];
      setRuns(list);
      setSelected(undefined);
      setRights([]);
      await loadFunded(list);
    }, 'reload');
  }

  useEffect(() => { void loadRuns(); /* eslint-disable-line react-hooks/exhaustive-deps */ }, []);

  async function openDetail(run: AccruedRun) {
    await guard(async () => {
      const d = await api.accruedRun(run.id);
      setSelected(d.run);
      setRights(d.rights ?? []);
      // The Outstanding seam fails closed honestly (404 NO_SUBMITTED_RUN)
      // — surface that instead of a silent zero.
      try {
        const o = await api.accruedOutstanding(run.employer_id);
        setOutstanding({ kobo: o.outstanding_kobo, note: 'submitted-run liability' });
      } catch (e) {
        const err = parseApiErr(e);
        setOutstanding(err.code === 'NO_SUBMITTED_RUN'
          ? { kobo: 0, note: 'no SUBMITTED run — liability unverified (fails closed, never a silent zero)' }
          : { kobo: 0, note: `unavailable: ${err.detail}` });
      }
    }, `detail-${run.id}`);
  }

  async function lifecycle(key: string, fn: () => Promise<{ run: AccruedRun }>) {
    await guard(async () => {
      const r = await fn();
      setRuns(prev => prev.map(x => (x.id === r.run.id ? r.run : x)));
      if (selected?.id === r.run.id) {
        const d = await api.accruedRun(r.run.id);
        setSelected(d.run);
        setRights(d.rights ?? []);
      }
    }, key);
  }

  async function exportCsv(runId: string) {
    await guard(async () => {
      const blob = await api.accruedExportCsv(runId);
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = `accrued-${runId}.csv`;
      a.click();
      URL.revokeObjectURL(url);
    }, `csv-${runId}`);
  }

  function fundedCell(employer: string) {
    const st = funded[employer];
    if (!st) return <span className="muted">…</span>;
    if (st === 'unavailable') return <span className="muted">n/a</span>;
    if (st.funded_ratio_mille == null) {
      return <span className="muted" title={st.liability_note ?? 'liability unverified'}>unverified</span>;
    }
    return (
      <strong className={st.underfunded ? 'err' : 'ok'}>
        {st.funded_ratio_mille}‰{st.underfunded ? ' UNDERFUNDED' : ''}
      </strong>
    );
  }

  return (
    <section>
      <h2>Accrued rights — actuarial valuation</h2>
      <Notice tone="danger">
        <strong>ACTUARIAL REVIEW REQUIRED — ASSUMED-MODEL.</strong>
        <p style={{ margin: '6px 0 0' }}>
          Every valuation below is computed from per-run assumed parameters with deterministic
          factor math. These figures are bond-documentation inputs <em>pending actuary sign-off</em> —
          they are not actuarial advice and must not be published externally. The backend flags
          every response with <code>actuarial_review_required=true</code>; only a dual-controlled
          SUBMITTED run feeds the funded-ratio liability.
        </p>
      </Notice>
      <div className="toolbar">
        <label>
          Staff actor:{' '}
          <input value={actor} onChange={e => setActor(e.target.value)} style={{ width: 120 }} />
        </label>
        <button disabled={busy} onClick={() => void loadRuns()}>
          {pending === 'reload' ? 'Reloading…' : 'Reload runs'}
        </button>
      </div>
      <ErrMsg msg={msg} />

      <h3>Valuation runs</h3>
      {runs.length === 0 ? (
        <Empty
          title="No valuation runs yet"
          hint="Stage one below from the legacy ingestion books."
        />
      ) : (
        <table className="table">
          <thead>
            <tr>
              <th>ID</th><th>Employer</th><th>Status</th><th className="num">Members</th>
              <th className="num">Total accrued</th><th>Funded ratio</th><th>Computed by</th><th>Reviewed by</th><th>Actions</th>
            </tr>
          </thead>
          <tbody>
            {runs.map(r => (
              <tr key={r.id}>
                <td>
                  <button className="ghost" disabled={busy} onClick={() => void openDetail(r)}>
                    {pending === `detail-${r.id}` ? 'Opening…' : r.id}
                  </button>
                </td>
                <td>{r.employer_id}</td>
                <td><Badge label={r.status} /></td>
                <td className="num">{r.members}</td>
                <td className="num">{naira(r.total_accrued_kobo)}</td>
                <td>{fundedCell(r.employer_id)}</td>
                <td>{r.computed_by}<br /><small className="muted">{r.computed_at.slice(0, 10)}</small></td>
                <td>{r.reviewed_by ?? '-'}</td>
                <td>
                  <span className="row-actions">
                    {r.status === 'COMPUTED' && (
                      <button
                        className="primary"
                        disabled={busy || actor.trim() === r.computed_by}
                        title={actor.trim() === r.computed_by ? 'Dual control: the reviewer must differ from the computer' : 'Sign off COMPUTED -> REVIEWED'}
                        onClick={() => void lifecycle(`review-${r.id}`, () => api.accruedReview(r.id, actor.trim()))}
                      >
                        {pending === `review-${r.id}` ? 'Reviewing…' : 'Review'}
                      </button>
                    )}
                    {r.status === 'REVIEWED' && (
                      <button
                        className="primary"
                        disabled={busy}
                        title="Terminal: REVIEWED -> SUBMITTED (feeds the funded-ratio liability)"
                        onClick={() => void lifecycle(`submit-${r.id}`, () => api.accruedSubmit(r.id, actor.trim()))}
                      >
                        {pending === `submit-${r.id}` ? 'Submitting…' : 'Submit'}
                      </button>
                    )}
                    <button disabled={busy} onClick={() => void exportCsv(r.id)}>
                      {pending === `csv-${r.id}` ? 'Exporting…' : 'CSV'}
                    </button>
                  </span>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {runs.some(r => r.status === 'COMPUTED') && (
        <p>
          <small className="muted">
            Review is dual-controlled: the reviewer must differ from the run's computer
            (the button is disabled while the actor matches; the engine rejects a violation with
            422 regardless).
          </small>
        </p>
      )}

      <NewRunForm
        busy={busy}
        onCreate={body => void guard(async () => {
          const r = await api.accruedCreate(actor.trim(), body);
          const list = await api.accruedRuns();
          setRuns(list.runs ?? []);
          await loadFunded(list.runs ?? []);
          setSelected(r.run);
          setRights(r.rights ?? []);
        }, 'create')}
      />

      {selected && (
        <>
          <h3>Run {selected.id} — {selected.employer_id}</h3>
          <p>
            Status <Badge label={selected.status} />
            {' '}· {selected.members} members · total accrued <strong>{naira(selected.total_accrued_kobo)}</strong>
            {outstanding && (
              <>
                {' '}· outstanding liability:{' '}
                {outstanding.note.startsWith('submitted')
                  ? <strong>{naira(outstanding.kobo)}</strong>
                  : <em className="muted">{outstanding.note}</em>}
              </>
            )}
            <br />
            <small className="muted">
              Params: accrual {selected.params.accrual_rate_mille}‰ · salary escalation{' '}
              {selected.params.salary_escalation_bps} bps · discount {selected.params.discount_bps} bps ·
              retirement age {selected.params.retirement_age} · life expectancy{' '}
              {selected.params.life_expectancy_years}y
              {selected.notes ? ` · notes: ${selected.notes}` : ''}
            </small>
          </p>
          {rights.length > 0 && (
            <table className="table">
              <thead>
                <tr>
                  <th>Member ref</th><th>Hire</th><th>Transition</th><th className="num">Service years (‰)</th>
                  <th className="num">Terminal salary</th><th className="num">Annual pension</th>
                  <th className="num">Accrued right</th><th className="num">Redeemed</th>
                  <th>Factors (‰)</th>
                </tr>
              </thead>
              <tbody>
                {rights.map(rt => (
                  <tr key={rt.member_ref}>
                    <td>{rt.member_ref}</td>
                    <td>{rt.hire_date.slice(0, 10)}</td>
                    <td>{rt.transition_date.slice(0, 10)}</td>
                    <td className="num">{rt.service_years_mille}</td>
                    <td className="num">{naira(rt.terminal_annual_salary_kobo)}</td>
                    <td className="num">{naira(rt.annual_pension_kobo)}</td>
                    <td className="num">{naira(rt.accrued_kobo)}</td>
                    <td className="num">{naira(rt.redeemed_kobo)}</td>
                    <td>
                      <small className="muted">
                        annuity {rt.factors.annuity_factor_mille} · esc {rt.factors.escalation_factor_mille} ·
                        disc {rt.factors.discount_factor_mille}
                      </small>
                    </td>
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

// NewRunForm stages one employer's valuation batch: assumed-model params
// plus explicit member rows (never direct member-engine reads — the
// valuation is exactly reproducible from its stored payload). Rows are
// pasted one per line: member_ref,dob,hire_date,transition_date,
// terminal_annual_salary_kobo (dates YYYY-MM-DD).
function NewRunForm({ busy, onCreate }: {
  busy: boolean;
  onCreate: (body: AccruedCreateInput) => void;
}) {
  const [employerId, setEmployerId] = useState('');
  const [notes, setNotes] = useState('');
  const [accrual, setAccrual] = useState('20');        // mille (2%)
  const [escalation, setEscalation] = useState('500'); // bps
  const [discount, setDiscount] = useState('1300');    // bps
  const [retAge, setRetAge] = useState('50');
  const [lifeExp, setLifeExp] = useState('20');
  const [rowsText, setRowsText] = useState('');
  const [err, setErr] = useState('');

  function submit() {
    setErr('');
    const rows: AccruedCreateInput['rows'] = [];
    const lines = rowsText.split('\n').map(l => l.trim()).filter(Boolean);
    for (const [i, line] of lines.entries()) {
      const parts = line.split(',').map(p => p.trim());
      if (parts.length !== 5) {
        setErr(`Row ${i + 1}: expected 5 comma-separated fields (member_ref,dob,hire_date,transition_date,salary_kobo)`);
        return;
      }
      const salary = Number(parts[4]);
      if (!Number.isInteger(salary) || salary <= 0) {
        setErr(`Row ${i + 1}: terminal_annual_salary_kobo must be a positive integer`);
        return;
      }
      rows.push({
        member_ref: parts[0], dob: parts[1], hire_date: parts[2],
        transition_date: parts[3], terminal_annual_salary_kobo: salary,
      });
    }
    if (rows.length === 0) {
      setErr('At least one member row is required.');
      return;
    }
    onCreate({
      employer_id: employerId.trim(),
      notes: notes.trim() || undefined,
      params: {
        accrual_rate_mille: Number(accrual) || 0,
        salary_escalation_bps: Number(escalation) || 0,
        discount_bps: Number(discount) || 0,
        retirement_age: Number(retAge) || 0,
        life_expectancy_years: Number(lifeExp) || 0,
      },
      rows,
    });
  }

  return (
    <details className="panel">
      <summary><strong>New valuation run</strong> (assumed-model parameters — actuary sign-off pending)</summary>
      <p style={{ display: 'flex', flexWrap: 'wrap', gap: 8, alignItems: 'center' }}>
        <input placeholder="Employer ID" value={employerId} onChange={e => setEmployerId(e.target.value)} />
        <input placeholder="Accrual rate (mille)" type="number" value={accrual} onChange={e => setAccrual(e.target.value)} style={{ width: 130 }} title="Per-mille accrual rate, e.g. 20 = 2%" />
        <input placeholder="Salary esc. (bps)" type="number" value={escalation} onChange={e => setEscalation(e.target.value)} style={{ width: 120 }} />
        <input placeholder="Discount (bps)" type="number" value={discount} onChange={e => setDiscount(e.target.value)} style={{ width: 110 }} />
        <input placeholder="Retirement age" type="number" value={retAge} onChange={e => setRetAge(e.target.value)} style={{ width: 110 }} />
        <input placeholder="Life expectancy (y)" type="number" value={lifeExp} onChange={e => setLifeExp(e.target.value)} style={{ width: 130 }} />
        <input placeholder="Notes (optional)" value={notes} onChange={e => setNotes(e.target.value)} style={{ width: 220 }} />
      </p>
      <p style={{ margin: '4px 0' }} className="muted">
        Member rows — one per line: <code>member_ref,dob,hire_date,transition_date,terminal_annual_salary_kobo</code>{' '}
        (dates YYYY-MM-DD; staged from the legacy ingestion books)
      </p>
      <textarea
        value={rowsText}
        onChange={e => setRowsText(e.target.value)}
        rows={6}
        aria-label="Member rows"
        placeholder={'prs-1,1968-03-14,1990-01-06,2004-07-01,360000000'}
      />
      <p>
        <button className="primary" disabled={busy || !employerId.trim() || !rowsText.trim()} onClick={submit}>
          {busy ? 'Computing…' : 'Compute run (COMPUTED)'}
        </button>
      </p>
      <ErrMsg msg={err} />
    </details>
  );
}
