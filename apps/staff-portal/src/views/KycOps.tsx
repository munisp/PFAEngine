import { useCallback, useEffect, useState } from 'react';
import { Api } from '../api';
import type { EkycHealth, EkycSession, EmployerRow, KybBiz, KybInput } from '../api';
import { Badge, Empty, ErrMsg, Loading, Notice, Td, Th, humanApiErr, parseApiErr, plainLabel, statusTone } from '../ui';

// KYC / KYB ops — eKYC session monitoring with AI-sidecar health banner and
// manual-review overrides, plus KYB business verification submission, screening
// results and manual review decisions.
export default function KycOps({ api }: { api: Api }) {
  const [tab, setTab] = useState<'ekyc' | 'kyb'>('ekyc');
  return (
    <section>
      <h2>Identity checks</h2>
      <nav className="toolbar" aria-label="KYC ops tabs">
        <button onClick={() => setTab('ekyc')} className={tab === 'ekyc' ? 'primary' : undefined}>Members</button>
        <button onClick={() => setTab('kyb')} className={tab === 'kyb' ? 'primary' : undefined}>Businesses</button>
      </nav>
      {tab === 'ekyc' ? <EkycTab api={api} /> : <KybTab api={api} />}
    </section>
  );
}

const EKYC_FILTERS = ['DOCUMENT_CAPTURE', 'DECIDED', 'MANUAL_REVIEW', 'AUTO_APPROVE', 'REJECT'];

function EkycTab({ api }: { api: Api }) {
  const [health, setHealth] = useState<EkycHealth | null>(null);
  const [sessions, setSessions] = useState<EkycSession[]>([]);
  const [filter, setFilter] = useState('');
  const [sel, setSel] = useState<EkycSession | null>(null);
  const [note, setNote] = useState('');
  const [err, setErr] = useState('');
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState<'approve' | 'reject' | ''>('');

  const refresh = useCallback(async () => {
    try {
      const [h, s] = await Promise.all([
        api.ekycHealth().catch(() => ({ ok: false, error: 'unreachable' }) as EkycHealth),
        api.ekycSessions(),
      ]);
      setHealth(h);
      setSessions(s.sessions);
      setErr('');
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setLoading(false); }
  }, [api]);

  useEffect(() => { void refresh(); }, [refresh]);

  // Manual-review override: one decision at a time, pending state on the
  // pressed button — a double-click can never file two overrides.
  const override = async (approve: boolean) => {
    if (!sel) return;
    setBusy(approve ? 'approve' : 'reject');
    try {
      await api.ekycOverride(sel.id, approve, note);
      setSel(null); setNote(''); setErr('');
      await refresh();
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(''); }
  };

  const visible = sessions.filter(s =>
    !filter || s.state === filter || s.decision === filter);

  return (
    <>
      {health && (
        <Notice tone={health.ok ? 'ok' : 'warn'}>
          {health.ok
            ? <>Automatic document and face checks are running.</>
            : <>Automatic document and face checks are off, so every new session goes to a person for review.</>}
        </Notice>
      )}

      <div className="toolbar" role="group" aria-label="Filter sessions">
        <button onClick={() => setFilter('')} className={filter === '' ? 'primary' : undefined}>All</button>
        {EKYC_FILTERS.map(f => (
          <button key={f} onClick={() => setFilter(filter === f ? '' : f)}
            className={filter === f ? 'primary' : undefined}>{plainLabel(f)}</button>
        ))}
      </div>
      <ErrMsg msg={err} />

      {loading && <Loading label="Loading identity checks…" />}
      {!loading && (
        <div style={{ display: 'flex', gap: 16, alignItems: 'flex-start' }}>
          <table className="table" style={{ flex: 1 }}>
            <thead><tr>
              <Th>Started</Th><Th>Member</Th><Th>Progress</Th><Th>Result</Th><Th>Reasons</Th>
            </tr></thead>
            <tbody>
              {visible.map(s => (
                <tr key={s.id} onClick={() => { setSel(s); setNote(''); }}
                  className={sel?.id === s.id ? 'selected' : undefined}
                  style={{ cursor: 'pointer' }}>
                  <Td>{new Date(s.created_at).toLocaleString('en-NG', { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' })}</Td>
                  <Td>{s.member_id}</Td><Td><Badge label={plainLabel(s.state)} /></Td>
                  <Td><Badge label={resultLabel(s)} tone={s.decision ? statusTone(s.decision) : 'muted'} /></Td>
                  <Td>{(s.risk_flags || []).map(f => <Badge key={f} label={plainLabel(f)} tone="warn" />)}</Td>
                </tr>
              ))}
            </tbody>
          </table>
          {visible.length === 0 && <Empty title="No sessions match" hint="Try a different filter." />}

          {sel && (
            <aside className="panel" style={{ width: 380, flex: 'none' }}>
              <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'baseline' }}>
                <h3 style={{ margin: 0 }}>Identity check for {sel.member_id}</h3>
                <button className="ghost" onClick={() => setSel(null)} aria-label="Close detail">×</button>
              </div>
              <p>
                <Badge label={plainLabel(sel.state)} /> <Badge label={resultLabel(sel)} tone={sel.decision ? statusTone(sel.decision) : 'muted'} />
              </p>
              <p className="muted">
                Started {new Date(sel.created_at).toLocaleString('en-NG')}
              </p>
              <h4>What was checked</h4>
              <ul className="plain-list" style={{ flexDirection: 'column', gap: 4 }}>
                <li>NIN: {sel.nin_verified ? 'confirmed with the national identity records' : 'not confirmed'}</li>
                <li>BVN: {sel.bvn_verified ? 'confirmed' : 'not given'}</li>
                <li>Live person in front of the camera: {sel.liveness_score ? `${Math.round(sel.liveness_score * 100)}% sure` : 'not checked automatically, so a person decides'}</li>
                <li>Selfie matches the ID photo: {sel.face_score > 0 ? `${Math.round(sel.face_score * 100)}% similar` : 'not checked automatically, so a person decides'}</li>
              </ul>
              {(sel.risk_flags || []).length > 0 && (
                <p>
                  {(sel.risk_flags || []).map(f => <Badge key={f} label={plainLabel(f)} tone="warn" />)}
                </p>
              )}
              <h4>History</h4>
              <ul style={{ paddingLeft: 16, margin: '4px 0', maxHeight: 160, overflow: 'auto' }}>
                {(sel.history || []).map((h, i) => (
                  <li key={i} style={{ fontSize: 12 }}>
                    {new Date(h.at).toLocaleString('en-NG', { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' })} — {plainLabel(h.action)}
                    {h.actor && !/^(member-svc|system|ekyc)/.test(h.actor) && <span className="muted"> by {h.actor}</span>}
                  </li>
                ))}
              </ul>
              {sel.decision === 'MANUAL_REVIEW' && (
                <>
                  <h4>Your decision</h4>
                  <input
                    placeholder="Decision note"
                    value={note}
                    onChange={e => setNote(e.target.value)}
                    style={{ width: '100%', marginBottom: 8 }}
                    aria-label="Decision note"
                  />
                  <div style={{ display: 'flex', gap: 8 }}>
                    <button className="primary" disabled={busy !== ''} onClick={() => void override(true)}>
                      {busy === 'approve' ? 'Approving…' : 'Approve'}
                    </button>
                    <button className="danger" disabled={busy !== ''} onClick={() => void override(false)}>
                      {busy === 'reject' ? 'Rejecting…' : 'Reject'}
                    </button>
                  </div>
                </>
              )}
            </aside>
          )}
        </div>
      )}
    </>
  );
}

type DirectorRow = { name: string; dob: string; role: string };
type UboRow = { name: string; dob: string; ownership_pct: string };

const KYB_STATUS: Record<string, string> = {
  PENDING: 'Checking', VERIFIED: 'Verified', MANUAL_REVIEW: 'Needs a second officer', REJECTED: 'Rejected',
};
const KYB_TONE: Record<string, 'ok' | 'warn' | 'err' | undefined> = { VERIFIED: 'ok', MANUAL_REVIEW: 'warn', REJECTED: 'err' };
const DOCS = ['Certificate of incorporation', 'Memorandum and articles of association', "Directors' ID cards", 'Proof of business address'];
function flagText(f: string): string {
  const [k, who] = f.split(':');
  switch (k) {
    case 'no_ubo_25pct': return 'No single owner holds 25% or more';
    case 'ownership_exceeds_100pct': return 'Ownership adds up to more than 100%';
    case 'no_directors': return 'No directors listed';
    case 'missing_corporate_docs': return 'No company documents received';
    case 'pep': return `Holds or held public office: ${who}`;
    case 'sanction_hit': return `On a sanctions list: ${who}`;
    default: return f.replace(/_/g, ' ');
  }
}
const fmtWhen = (s?: string) => (s ? new Date(s).toLocaleString('en-NG', { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' }) : '');

function KybTab({ api }: { api: Api }) {
  const [biz, setBiz] = useState<KybBiz[]>([]);
  const [employers, setEmployers] = useState<EmployerRow[]>([]);
  const [showForm, setShowForm] = useState(false);
  const [sel, setSel] = useState<KybBiz | null>(null);
  const [note, setNote] = useState('');
  const [err, setErr] = useState('');
  const [ok, setOk] = useState('');
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState('');
  const [form, setForm] = useState({ employer_id: '', name: '', rc_number: '', tin: '' });
  const [docs, setDocs] = useState<string[]>([]);
  const [directors, setDirectors] = useState<DirectorRow[]>([{ name: '', dob: '', role: 'Director' }]);
  const [ubos, setUbos] = useState<UboRow[]>([{ name: '', dob: '', ownership_pct: '' }]);

  const refresh = useCallback(async () => {
    try { setBiz((await api.kybList()).businesses ?? []); setErr(''); }
    catch (e) { setErr(humanApiErr(e)); }
    finally { setLoading(false); }
  }, [api]);

  useEffect(() => { void refresh(); }, [refresh]);
  useEffect(() => { if (showForm) void api.employers().then(r => setEmployers(r.employers ?? []), () => setEmployers([])); }, [showForm, api]);

  const pickEmployer = (id: string) => {
    const e = employers.find(x => x.id === id);
    setForm({ ...form, employer_id: id, name: e?.name ?? form.name, rc_number: e?.rc_number ?? form.rc_number });
  };

  const submit = async () => {
    const body: KybInput = {
      employer_id: form.employer_id,
      name: form.name.trim(),
      rc_number: form.rc_number.trim(),
      tin: form.tin.trim(),
      directors: directors.filter(d => d.name).map(d => ({ name: d.name.trim(), dob: d.dob, role: d.role })),
      ubos: ubos.filter(u => u.name).map(u => ({ name: u.name.trim(), dob: u.dob, ownership_pct: Number(u.ownership_pct) || 0 })),
      doc_refs: docs,
    };
    setBusy('submit'); setOk('');
    try {
      const b = await api.kybSubmit(body);
      setForm({ employer_id: '', name: '', rc_number: '', tin: '' });
      setDocs([]);
      setDirectors([{ name: '', dob: '', role: 'Director' }]);
      setUbos([{ name: '', dob: '', ownership_pct: '' }]);
      setShowForm(false);
      setErr('');
      setOk(b.status === 'MANUAL_REVIEW' ? `${b.name} needs a second officer to review it.` : `${b.name}: ${KYB_STATUS[b.status] ?? b.status}.`);
      await refresh();
      setSel(b);
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(''); }
  };

  const review = async (id: string, approve: boolean) => {
    setBusy(id); setOk('');
    try {
      const b = await api.kybReview(id, approve, note);
      setNote(''); setErr('');
      setOk(`${b.name}: ${KYB_STATUS[b.status] ?? b.status}.`);
      await refresh();
      setSel(b);
    } catch (e) {
      const x = parseApiErr(e);
      setErr(x.code === 'SELF_REVIEW' ? 'You submitted this business, so another officer has to review it.' : humanApiErr(e));
    }
    finally { setBusy(''); }
  };

  return (
    <>
      <div className="toolbar" style={{ justifyContent: 'space-between' }}>
        <h3 style={{ margin: 0 }}>Businesses</h3>
        <button onClick={() => setShowForm(!showForm)}>{showForm ? 'Close' : 'Check a business'}</button>
      </div>
      <p className="muted">We check the company, its directors and its owners against sanctions and public-office lists. Anything unusual goes to a second officer.</p>
      {ok && <p className="ok" role="status">{ok}</p>}
      {showForm && (
        <div className="panel">
          <div className="form-grid">
            <label>Employer
              <select value={form.employer_id} onChange={e => pickEmployer(e.target.value)}>
                <option value="">Choose an employer</option>
                {employers.map(e => <option key={e.id} value={e.id}>{e.name}</option>)}
              </select>
            </label>
            <label>Business name<input value={form.name} onChange={e => setForm({ ...form, name: e.target.value })} /></label>
            <label>Company registration number (RC)<input value={form.rc_number} onChange={e => setForm({ ...form, rc_number: e.target.value })} /></label>
            <label>Tax ID (TIN)<input inputMode="numeric" value={form.tin} onChange={e => setForm({ ...form, tin: e.target.value })} /></label>
          </div>
          <h4>Directors</h4>
          {directors.map((d, i) => (
            <div key={i} className="form-grid" style={{ marginBottom: 6 }}>
              <label>Full name<input value={d.name} onChange={e => setDirectors(directors.map((x, j) => j === i ? { ...x, name: e.target.value } : x))} /></label>
              <label>Date of birth<input type="date" value={d.dob} onChange={e => setDirectors(directors.map((x, j) => j === i ? { ...x, dob: e.target.value } : x))} /></label>
              <label>Position<input value={d.role} onChange={e => setDirectors(directors.map((x, j) => j === i ? { ...x, role: e.target.value } : x))} /></label>
              <div className="toolbar"><button onClick={() => setDirectors(directors.filter((_, j) => j !== i))} disabled={directors.length === 1}>Remove</button></div>
            </div>
          ))}
          <button onClick={() => setDirectors([...directors, { name: '', dob: '', role: 'Director' }])}>Add a director</button>
          <h4>Owners</h4>
          <p className="muted">List everyone who owns part of the business and their share.</p>
          {ubos.map((u, i) => (
            <div key={i} className="form-grid" style={{ marginBottom: 6 }}>
              <label>Full name<input value={u.name} onChange={e => setUbos(ubos.map((x, j) => j === i ? { ...x, name: e.target.value } : x))} /></label>
              <label>Date of birth<input type="date" value={u.dob} onChange={e => setUbos(ubos.map((x, j) => j === i ? { ...x, dob: e.target.value } : x))} /></label>
              <label>Share owned (%)<input type="number" min={0} max={100} value={u.ownership_pct} onChange={e => setUbos(ubos.map((x, j) => j === i ? { ...x, ownership_pct: e.target.value } : x))} /></label>
              <div className="toolbar"><button onClick={() => setUbos(ubos.filter((_, j) => j !== i))} disabled={ubos.length === 1}>Remove</button></div>
            </div>
          ))}
          <button onClick={() => setUbos([...ubos, { name: '', dob: '', ownership_pct: '' }])}>Add an owner</button>
          <h4>Documents received</h4>
          <div className="form-grid">
            {DOCS.map(d => (
              <label key={d} className="check-row">
                <input type="checkbox" checked={docs.includes(d)} onChange={e => setDocs(e.target.checked ? [...docs, d] : docs.filter(x => x !== d))} />
                {d}
              </label>
            ))}
          </div>
          <div style={{ marginTop: 12 }}>
            <button className="primary" onClick={() => void submit()} disabled={busy !== '' || !form.employer_id || !form.name}>
              {busy === 'submit' ? 'Checking…' : 'Run the checks'}
            </button>
          </div>
        </div>
      )}
      <ErrMsg msg={err} />
      {loading && <Loading label="Loading businesses…" />}
      {!loading && (
        <>
          <p className="muted">Newest first.</p>
          <table className="table">
            <thead><tr><Th>Business</Th><Th>RC</Th><Th>Submitted</Th><Th>Status</Th><Th>Actions</Th></tr></thead>
            <tbody>
              {biz.map(b => (
                <tr key={b.id} onClick={() => { setSel(sel?.id === b.id ? null : b); setNote(''); }}
                  className={sel?.id === b.id ? 'selected' : undefined}
                  style={{ cursor: 'pointer' }}>
                  <Td>{b.name}</Td><Td>{b.rc_number}</Td><Td>{fmtWhen(b.created_at)}</Td>
                  <Td><Badge label={KYB_STATUS[b.status] ?? b.status} tone={KYB_TONE[b.status]} /></Td>
                  <td onClick={e => e.stopPropagation()}>
                    {b.status === 'MANUAL_REVIEW' && (
                      <span className="row-actions">
                        <input placeholder="Note" value={note} onChange={e => setNote(e.target.value)} style={{ width: 140 }} aria-label="Review note" />
                        <button className="primary" disabled={busy !== ''} onClick={() => void review(b.id, true)}>
                          {busy === b.id ? 'Working…' : 'Approve'}
                        </button>
                        <button className="danger" disabled={busy !== ''} onClick={() => void review(b.id, false)}>
                          {busy === b.id ? 'Working…' : 'Reject'}
                        </button>
                      </span>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
          {biz.length === 0 && <Empty title="No businesses checked yet" hint="Press Check a business to start." />}

          {sel && (
            <div className="panel">
              <h3 style={{ marginTop: 0 }}>{sel.name} <Badge label={KYB_STATUS[sel.status] ?? sel.status} tone={KYB_TONE[sel.status]} /></h3>
              <p className="muted">
                RC {sel.rc_number}{sel.tin ? ` · TIN ${sel.tin}` : ''}
                {sel.submitted_by ? ` · submitted by ${sel.submitted_by}` : ''}
                {sel.reviewed_by ? ` · reviewed by ${sel.reviewed_by}` : ''}
              </p>
              {(sel.risk_flags || []).length > 0 && (
                <ul className="plain-list">
                  {(sel.risk_flags || []).map(f => <li key={f}><Badge label={flagText(f)} tone="warn" /></li>)}
                </ul>
              )}
              <h4>Directors and owners</h4>
              <table className="table">
                <thead><tr><Th>Name</Th><Th>Date of birth</Th><Th>Position or share</Th><Th>List checks</Th></tr></thead>
                <tbody>
                  {(sel.directors || []).map((d, i) => (
                    <tr key={`d-${i}`}>
                      <Td>{d.name}</Td><Td>{d.dob}</Td><Td>{d.role ?? 'Director'}</Td>
                      <Td><ScreeningBadges screening={sel.screening} name={d.name} /></Td>
                    </tr>
                  ))}
                  {(sel.ubos || []).map((u, i) => (
                    <tr key={`u-${i}`}>
                      <Td>{u.name}</Td><Td>{u.dob}</Td><Td>Owns {u.ownership_pct}%</Td>
                      <Td><ScreeningBadges screening={sel.screening} name={u.name} /></Td>
                    </tr>
                  ))}
                </tbody>
              </table>
              {(sel.doc_refs || []).length > 0 && (
                <p className="muted">Documents received: {(sel.doc_refs || []).join(', ')}</p>
              )}
            </div>
          )}
        </>
      )}
    </>
  );
}

function ScreeningBadges({ screening, name }: { screening: KybBiz['screening']; name: string }) {
  // Screening entries are keyed by person_id; match by name where possible,
  // otherwise show nothing (screening may still be pending).
  const s = (screening || []).find(x => x.person_id === name);
  if (!s) return <span className="muted" style={{ fontSize: 12 }}>—</span>;
  return (
    <span style={{ fontSize: 12 }}>
      {s.pep && <Badge label="Public office" tone="warn" />}
      {s.sanction_hit && <> <Badge label="Sanctions list" tone="err" /></>}
      {!s.pep && !s.sanction_hit && <Badge label="Clear" tone="ok" />}
    </span>
  );
}

/** resultLabel says who decided: an officer's approval is not automatic. */
function resultLabel(s: EkycSession): string {
  if (!s.decision) return 'In progress';
  const byPerson = (s.history || []).some(h => h.action === 'OVERRIDE');
  if (byPerson && s.decision === 'AUTO_APPROVE') return 'Approved by a reviewer';
  if (byPerson && s.decision === 'REJECT') return 'Rejected by a reviewer';
  return plainLabel(s.decision);
}
