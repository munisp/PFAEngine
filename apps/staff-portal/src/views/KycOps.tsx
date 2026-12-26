import { useCallback, useEffect, useState } from 'react';
import { Api } from '../api';
import type { EkycHealth, EkycSession, KybBiz, KybInput } from '../api';
import { Badge, Empty, ErrMsg, Loading, Notice, Td, Th, humanApiErr } from '../ui';

// KYC / KYB ops — eKYC session monitoring with AI-sidecar health banner and
// manual-review overrides, plus KYB business verification submission, screening
// results and manual review decisions.
export default function KycOps({ api }: { api: Api }) {
  const [tab, setTab] = useState<'ekyc' | 'kyb'>('ekyc');
  return (
    <section>
      <h2>KYC / KYB ops</h2>
      <nav className="toolbar" aria-label="KYC ops tabs">
        <button onClick={() => setTab('ekyc')} className={tab === 'ekyc' ? 'primary' : undefined}>eKYC sessions</button>
        <button onClick={() => setTab('kyb')} className={tab === 'kyb' ? 'primary' : undefined}>KYB businesses</button>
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
          {health.ok ? (
            <>
              AI sidecar online
              {health.models_present && (
                <span style={{ marginLeft: 8 }}>
                  {Object.entries(health.models_present).map(([m, present]) => (
                    <Badge key={m} label={present ? m : `${m} (missing)`} tone={present ? 'ok' : 'err'} />
                  ))}
                </span>
              )}
            </>
          ) : (
            <>Sidecar offline — sessions route to manual review{health.error ? ` (${health.error})` : ''}</>
          )}
        </Notice>
      )}

      <div className="toolbar" role="group" aria-label="Filter sessions">
        <button onClick={() => setFilter('')} className={filter === '' ? 'primary' : undefined}>All</button>
        {EKYC_FILTERS.map(f => (
          <button key={f} onClick={() => setFilter(filter === f ? '' : f)}
            className={filter === f ? 'primary' : undefined}>{f}</button>
        ))}
      </div>
      <ErrMsg msg={err} />

      {loading && <Loading label="Loading eKYC sessions…" />}
      {!loading && (
        <div style={{ display: 'flex', gap: 16, alignItems: 'flex-start' }}>
          <table className="table" style={{ flex: 1 }}>
            <thead><tr>
              <Th>ID</Th><Th>Member</Th><Th>State</Th><Th>Decision</Th><Th num>Risk</Th><Th>Flags</Th>
            </tr></thead>
            <tbody>
              {visible.map(s => (
                <tr key={s.id} onClick={() => { setSel(s); setNote(''); }}
                  className={sel?.id === s.id ? 'selected' : undefined}
                  style={{ cursor: 'pointer' }}>
                  <Td>{s.id}</Td><Td>{s.member_id}</Td><Td><Badge label={s.state} /></Td>
                  <Td><Badge label={s.decision || 'PENDING'} /></Td>
                  <Td num>{s.risk_score}</Td>
                  <Td>{(s.risk_flags || []).map(f => <Badge key={f} label={f} tone="err" />)}</Td>
                </tr>
              ))}
            </tbody>
          </table>
          {visible.length === 0 && <Empty title="No sessions match" hint="Try a different filter." />}

          {sel && (
            <aside className="panel" style={{ width: 380, flex: 'none' }}>
              <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'baseline' }}>
                <h3 style={{ margin: 0 }}>{sel.id}</h3>
                <button className="ghost" onClick={() => setSel(null)} aria-label="Close detail">×</button>
              </div>
              <p>
                {sel.member_id} · <Badge label={sel.state} /> <Badge label={sel.decision || 'PENDING'} />
                {sel.case_id && <span className="muted"> · case {sel.case_id}</span>}
              </p>
              <p className="muted">
                Started {new Date(sel.created_at).toLocaleString()}
              </p>
              <h4>Verification scores</h4>
              <p className="muted">
                NIN {sel.nin_verified ? '✅' : '❌'} · BVN {sel.bvn_verified ? '✅' : '❌'} ·
                Liveness {(sel.liveness_score * 100).toFixed(1)}% · Face cosine {sel.face_score.toFixed(3)} ·
                Risk {sel.risk_score}
              </p>
              {(sel.risk_flags || []).length > 0 && (
                <p>
                  {(sel.risk_flags || []).map(f => <Badge key={f} label={f} tone="err" />)}
                </p>
              )}
              <h4>History</h4>
              <ul style={{ paddingLeft: 16, margin: '4px 0', maxHeight: 160, overflow: 'auto' }}>
                {(sel.history || []).map((h, i) => (
                  <li key={i} style={{ fontSize: 12 }}>
                    {new Date(h.at).toLocaleString()} — <b>{h.actor}</b> {h.action}
                    {h.detail && <span className="muted"> ({h.detail})</span>}
                  </li>
                ))}
              </ul>
              {sel.decision === 'MANUAL_REVIEW' && (
                <>
                  <h4>Override decision</h4>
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

function KybTab({ api }: { api: Api }) {
  const [biz, setBiz] = useState<KybBiz[]>([]);
  const [showForm, setShowForm] = useState(false);
  const [sel, setSel] = useState<KybBiz | null>(null);
  const [note, setNote] = useState('');
  const [err, setErr] = useState('');
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState('');
  const [form, setForm] = useState({ employer_id: '', name: '', rc_number: '', tin: '', doc_refs: '' });
  const [directors, setDirectors] = useState<DirectorRow[]>([{ name: '', dob: '', role: 'Director' }]);
  const [ubos, setUbos] = useState<UboRow[]>([{ name: '', dob: '', ownership_pct: '' }]);

  const refresh = useCallback(async () => {
    try { setBiz((await api.kybList()).businesses); setErr(''); }
    catch (e) { setErr(humanApiErr(e)); }
    finally { setLoading(false); }
  }, [api]);

  useEffect(() => { void refresh(); }, [refresh]);

  const submit = async () => {
    const body: KybInput = {
      employer_id: form.employer_id,
      name: form.name,
      rc_number: form.rc_number,
      tin: form.tin,
      directors: directors.filter(d => d.name).map(d => ({ name: d.name, dob: d.dob, role: d.role })),
      ubos: ubos.filter(u => u.name).map(u => ({ name: u.name, dob: u.dob, ownership_pct: Number(u.ownership_pct) || 0 })),
      doc_refs: form.doc_refs.split(',').map(s => s.trim()).filter(Boolean),
    };
    setBusy('submit');
    try {
      await api.kybSubmit(body);
      setForm({ employer_id: '', name: '', rc_number: '', tin: '', doc_refs: '' });
      setDirectors([{ name: '', dob: '', role: 'Director' }]);
      setUbos([{ name: '', dob: '', ownership_pct: '' }]);
      setShowForm(false);
      setErr('');
      await refresh();
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(''); }
  };

  const review = async (id: string, approve: boolean) => {
    setBusy(id);
    try {
      await api.kybReview(id, approve, note);
      setNote(''); setErr('');
      await refresh();
      if (sel?.id === id) setSel(null);
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(''); }
  };

  return (
    <>
      <div className="toolbar" style={{ justifyContent: 'space-between' }}>
        <h3 style={{ margin: 0 }}>Businesses</h3>
        <button onClick={() => setShowForm(!showForm)}>{showForm ? 'Hide form' : 'New verification'}</button>
      </div>
      {showForm && (
        <div className="panel">
          <div className="toolbar">
            <input placeholder="Employer ID" value={form.employer_id} onChange={e => setForm({ ...form, employer_id: e.target.value })} />
            <input placeholder="Business name" value={form.name} onChange={e => setForm({ ...form, name: e.target.value })} />
            <input placeholder="RC number" value={form.rc_number} onChange={e => setForm({ ...form, rc_number: e.target.value })} />
            <input placeholder="TIN" value={form.tin} onChange={e => setForm({ ...form, tin: e.target.value })} />
            <input placeholder="Doc refs (comma-separated)" value={form.doc_refs} onChange={e => setForm({ ...form, doc_refs: e.target.value })} style={{ width: 220 }} />
          </div>
          <h4>Directors</h4>
          {directors.map((d, i) => (
            <div key={i} style={{ display: 'flex', gap: 6, marginBottom: 4 }}>
              <input placeholder="Name" value={d.name} onChange={e => setDirectors(directors.map((x, j) => j === i ? { ...x, name: e.target.value } : x))} />
              <input placeholder="DOB (YYYY-MM-DD)" value={d.dob} onChange={e => setDirectors(directors.map((x, j) => j === i ? { ...x, dob: e.target.value } : x))} />
              <input placeholder="Role" value={d.role} onChange={e => setDirectors(directors.map((x, j) => j === i ? { ...x, role: e.target.value } : x))} />
              <button onClick={() => setDirectors(directors.filter((_, j) => j !== i))} disabled={directors.length === 1} aria-label="Remove director">×</button>
            </div>
          ))}
          <button onClick={() => setDirectors([...directors, { name: '', dob: '', role: 'Director' }])}>+ director</button>
          <h4>UBOs</h4>
          {ubos.map((u, i) => (
            <div key={i} style={{ display: 'flex', gap: 6, marginBottom: 4 }}>
              <input placeholder="Name" value={u.name} onChange={e => setUbos(ubos.map((x, j) => j === i ? { ...x, name: e.target.value } : x))} />
              <input placeholder="DOB (YYYY-MM-DD)" value={u.dob} onChange={e => setUbos(ubos.map((x, j) => j === i ? { ...x, dob: e.target.value } : x))} />
              <input placeholder="Ownership %" type="number" value={u.ownership_pct} onChange={e => setUbos(ubos.map((x, j) => j === i ? { ...x, ownership_pct: e.target.value } : x))} style={{ width: 110 }} />
              <button onClick={() => setUbos(ubos.filter((_, j) => j !== i))} disabled={ubos.length === 1} aria-label="Remove UBO">×</button>
            </div>
          ))}
          <button onClick={() => setUbos([...ubos, { name: '', dob: '', ownership_pct: '' }])}>+ UBO</button>
          <div style={{ marginTop: 8 }}>
            <button className="primary" onClick={() => void submit()} disabled={busy !== '' || !form.employer_id || !form.name}>
              {busy === 'submit' ? 'Submitting…' : 'Submit verification'}
            </button>
          </div>
        </div>
      )}
      <ErrMsg msg={err} />
      {loading && <Loading label="Loading businesses…" />}
      {!loading && (
        <>
          <table className="table">
            <thead><tr><Th>Business</Th><Th>RC</Th><Th>TIN</Th><Th num>Risk</Th><Th>Status</Th><Th>Actions</Th></tr></thead>
            <tbody>
              {biz.map(b => (
                <tr key={b.id} onClick={() => { setSel(sel?.id === b.id ? null : b); setNote(''); }}
                  className={sel?.id === b.id ? 'selected' : undefined}
                  style={{ cursor: 'pointer' }}>
                  <Td>{b.name}</Td><Td>{b.rc_number}</Td><Td>{b.tin}</Td><Td num>{b.risk_score}</Td>
                  <Td><Badge label={b.status} /></Td>
                  <td onClick={e => e.stopPropagation()}>
                    {b.status === 'MANUAL_REVIEW' && (
                      <span className="row-actions">
                        <input placeholder="Note" value={note} onChange={e => setNote(e.target.value)} style={{ width: 120 }} aria-label="Review note" />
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
          {biz.length === 0 && <Empty title="No businesses submitted" hint="Submit a KYB verification above." />}

          {sel && (
            <div className="panel">
              <h3 style={{ marginTop: 0 }}>{sel.name} <Badge label={sel.status} /></h3>
              <p className="muted">
                {sel.employer_id} · RC {sel.rc_number} · TIN {sel.tin} · Risk {sel.risk_score}
                {sel.case_id && <span> · case {sel.case_id}</span>}
              </p>
              {(sel.risk_flags || []).length > 0 && (
                <p>
                  {(sel.risk_flags || []).map(f => <Badge key={f} label={f} tone="err" />)}
                </p>
              )}
              <h4>Directors &amp; UBOs</h4>
              <table className="table">
                <thead><tr><Th>Name</Th><Th>DOB</Th><Th>Role / Ownership</Th><Th>Screening</Th></tr></thead>
                <tbody>
                  {(sel.directors || []).map((d, i) => (
                    <tr key={`d-${i}`}>
                      <Td>{d.name}</Td><Td>{d.dob}</Td><Td>{d.role ?? 'Director'}</Td>
                      <Td><ScreeningBadges screening={sel.screening} name={d.name} /></Td>
                    </tr>
                  ))}
                  {(sel.ubos || []).map((u, i) => (
                    <tr key={`u-${i}`}>
                      <Td>{u.name}</Td><Td>{u.dob}</Td><Td>UBO {u.ownership_pct}%</Td>
                      <Td><ScreeningBadges screening={sel.screening} name={u.name} /></Td>
                    </tr>
                  ))}
                </tbody>
              </table>
              {(sel.doc_refs || []).length > 0 && (
                <p className="muted" style={{ fontSize: 12 }}>Docs: {(sel.doc_refs || []).join(', ')}</p>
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
      {s.pep && <Badge label="PEP" tone="warn" />}
      {s.sanction_hit && <> <Badge label="SANCTION" tone="err" /></>}
      {!s.pep && !s.sanction_hit && <Badge label="clear" tone="ok" />}
    </span>
  );
}
