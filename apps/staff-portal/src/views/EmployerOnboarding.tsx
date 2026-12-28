import { useEffect, useState } from 'react';
import type { Api, EmployerRow, OnbCase } from '../api';
import { Badge, Empty, ErrMsg, Loading, Td, Th, humanApiErr, parseApiErr, statusTone } from '../ui';

const STEP_LABEL: Record<string, string> = {
  rc_validate: 'Company registration number checked',
  glip_evidence: 'Group life insurance in place (at least 3 times yearly pay)',
  mandate_form: 'Remittance mandate signed',
  pssp_link: 'Payment collection set up',
  approval: 'Approved by a second officer',
};
const STATE_LABEL: Record<string, string> = { PENDING: 'Awaiting approval', COMPLIANT: 'Approved', WATCH: 'Being watched', DEFAULTING: 'Behind on payments' };
const plainState = (s: string) => STATE_LABEL[s] ?? s.toLowerCase();
const fmtDate = (s: string) => new Date(s).toLocaleString('en-NG', { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });
const kobo = (naira: string) => Math.round(Number(naira.replace(/[^0-9.]/g, '')) * 100);
const nextYear = () => { const d = new Date(); d.setFullYear(d.getFullYear() + 1); return d.toISOString().slice(0, 10); };

// Employer onboarding: register an employer, tick off each check, then a
// second officer approves it. The officer who registered an employer
// cannot approve it. Newest employers are listed first.
export default function EmployerOnboarding({ api }: { api: Api }) {
  const [list, setList] = useState<EmployerRow[]>();
  const [form, setForm] = useState({ name: '', rc_number: '', contact: '', remittance_terms: 'Monthly, by the 7th' });
  const [selId, setSelId] = useState('');
  const [onb, setOnb] = useState<{ employer: EmployerRow; case: OnbCase }>();
  const [gl, setGl] = useState({ insurer: '', policy_no: '', pay: '', cover: '', expiry: nextYear() });
  const [busy, setBusy] = useState('');
  const [msg, setMsg] = useState('');
  const [ok, setOk] = useState('');

  async function load() {
    try { setList((await api.employers()).employers ?? []); } catch (e) { setList([]); setMsg(humanApiErr(e)); }
  }
  async function open(id: string) {
    setSelId(id); setMsg(''); setOk('');
    try { setOnb(await api.employerOnboarding(id)); } catch (e) { setOnb(undefined); setMsg(humanApiErr(e)); }
  }
  useEffect(() => { void load(); }, []); // eslint-disable-line react-hooks/exhaustive-deps

  async function register(e: React.FormEvent) {
    e.preventDefault();
    setBusy('register'); setMsg(''); setOk('');
    try {
      const r = await api.registerEmployer({ ...form, name: form.name.trim(), rc_number: form.rc_number.trim(), contact: form.contact.trim() });
      setOk(`${r.employer.name} registered. Complete the checks below; a second officer then approves it.`);
      setForm({ name: '', rc_number: '', contact: '', remittance_terms: form.remittance_terms });
      await load(); await open(r.employer.id);
    } catch (err) { setMsg(humanApiErr(err)); } finally { setBusy(''); }
  }

  async function step(name: string, body: unknown = {}) {
    if (!onb) return;
    setBusy(name); setMsg(''); setOk('');
    try {
      await api.employerStep(onb.employer.id, name, body);
      await open(onb.employer.id);
    } catch (err) {
      const x = parseApiErr(err);
      setMsg(x.code === 'GLIP_INVALID' ? 'The cover is not enough or the policy has expired. Group life cover must be at least 3 times the yearly pay.' : humanApiErr(err));
    } finally { setBusy(''); }
  }

  async function approve() {
    if (!onb) return;
    setBusy('approve'); setMsg(''); setOk('');
    try {
      await api.approveEmployer(onb.employer.id);
      const name = onb.employer.name;
      await load(); await open(onb.employer.id);
      setOk(`${name} is approved and can now send contributions.`);
    } catch (err) {
      const x = parseApiErr(err);
      setMsg(/maker|checker|submitter|same/i.test(x.detail) ? 'You registered this employer, so another officer has to approve it.'
        : /pending|steps|incomplete/i.test(x.detail) ? 'Finish every check before approving.' : humanApiErr(err));
    } finally { setBusy(''); }
  }

  const steps = onb?.case.steps ?? [];
  const allDone = steps.filter(s => s.required).every(s => s.done);
  const nextStep = steps.find(s => s.required && !s.done)?.name;
  const approved = onb?.employer.compliance_state === 'COMPLIANT';
  return (
    <section>
      <h2>Employer onboarding</h2>
      <p className="muted">Register an employer, complete each check, then a second officer approves it. Business owner and director checks are in Identity checks, under Businesses.</p>
      {ok && <p className="ok" role="status">{ok}</p>}
      <ErrMsg msg={msg} />
      <form className="panel form-grid" onSubmit={e => void register(e)}>
        <label>Employer name<input required value={form.name} onChange={e => setForm({ ...form, name: e.target.value })} /></label>
        <label>Company registration number (RC)<input required value={form.rc_number} onChange={e => setForm({ ...form, rc_number: e.target.value })} /></label>
        <label>HR contact e-mail<input required type="email" value={form.contact} onChange={e => setForm({ ...form, contact: e.target.value })} /></label>
        <label>When they pay<input value={form.remittance_terms} onChange={e => setForm({ ...form, remittance_terms: e.target.value })} /></label>
        <div className="toolbar"><button className="primary" disabled={busy !== ''}>{busy === 'register' ? 'Registering…' : 'Register employer'}</button></div>
      </form>

      {onb && (
        <div className="panel">
          <h3 style={{ marginTop: 0 }}>{onb.employer.name} <Badge label={plainState(onb.employer.compliance_state)} tone={statusTone(onb.employer.compliance_state)} /></h3>
          <p className="muted">RC {onb.employer.rc_number} · registered by {onb.case.submitted_by}{onb.case.approved_by ? ` · approved by ${onb.case.approved_by}` : ''}</p>
          <ul className="checklist">
            {steps.filter(s => s.required).map(s => (
              <li key={s.name}>
                <span>{s.done ? '✓ ' : ''}{STEP_LABEL[s.name] ?? s.name}{s.done && s.at ? <span className="muted"> · {fmtDate(s.at)}</span> : null}</span>
                {!s.done && s.name === nextStep && s.name !== 'glip_evidence' && (
                  <button disabled={busy !== ''} onClick={() => void step(s.name)}>{busy === s.name ? 'Saving…' : 'Mark as checked'}</button>
                )}
                {!s.done && s.name === nextStep && s.name === 'glip_evidence' && (
                  <form className="form-grid" style={{ flex: '1 1 100%' }} onSubmit={e => {
                    e.preventDefault();
                    void step('glip_evidence', {
                      insurer: gl.insurer.trim(), policy_no: gl.policy_no.trim(), cover_multiple_x100: 300,
                      expiry: new Date(gl.expiry + 'T00:00:00Z').toISOString(),
                      annual_emolument_kobo: kobo(gl.pay), cover_amount_kobo: kobo(gl.cover),
                    });
                  }}>
                    <label>Insurer<input required value={gl.insurer} onChange={e => setGl({ ...gl, insurer: e.target.value })} /></label>
                    <label>Policy number<input required value={gl.policy_no} onChange={e => setGl({ ...gl, policy_no: e.target.value })} /></label>
                    <label>Total yearly pay (₦)<input required inputMode="numeric" value={gl.pay} onChange={e => setGl({ ...gl, pay: e.target.value })} /></label>
                    <label>Life cover (₦)<input required inputMode="numeric" value={gl.cover} onChange={e => setGl({ ...gl, cover: e.target.value })} /></label>
                    <label>Policy ends<input required type="date" value={gl.expiry} onChange={e => setGl({ ...gl, expiry: e.target.value })} /></label>
                    <div className="toolbar"><button disabled={busy !== ''}>{busy === 'glip_evidence' ? 'Checking…' : 'Check cover'}</button></div>
                  </form>
                )}
              </li>
            ))}
          </ul>
          {!approved && (
            <div className="toolbar">
              <button className="primary" disabled={busy !== '' || !allDone} onClick={() => void approve()}>{busy === 'approve' ? 'Approving…' : 'Approve employer'}</button>
              {!allDone && <span className="muted">Finish every check first.</span>}
            </div>
          )}
        </div>
      )}

      <h3>Employers, newest first</h3>
      {list === undefined ? <Loading /> : list.length === 0 ? <Empty title="No employers yet" /> : (
        <table className="table">
          <thead><tr><Th>Employer</Th><Th>RC</Th><Th>Registered</Th><Th>Status</Th></tr></thead>
          <tbody>
            {list.map(e => (
              <tr key={e.id} className={e.id === selId ? 'selected' : undefined}>
                <Td><button className="link" onClick={() => void open(e.id)}>{e.name}</button></Td>
                <Td>{e.rc_number}</Td><Td>{fmtDate(e.registered_at)}</Td>
                <Td><Badge label={plainState(e.compliance_state)} tone={statusTone(e.compliance_state)} /></Td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}
