import { useCallback, useEffect, useState } from 'react';
import { Api } from '../api';
import type { CaseRow, CaseStats } from '../api';
import { Badge, Empty, ErrMsg, Loading, Notice, Td, Th, humanApiErr, plainLabel, plainText } from '../ui';

// Cases workbench — the unified operational queue (Tranche 20). Filters by
// queue/type/status, SLA breach sweep, and a detail panel with comments,
// tasks, assignment, escalation and task-gated resolution.
export default function Cases({ api }: { api: Api }) {
  const [cases, setCases] = useState<CaseRow[]>([]);
  const [stats, setStats] = useState<CaseStats | null>(null);
  const [queue, setQueue] = useState('');
  const [type, setType] = useState('');
  const [openOnly, setOpenOnly] = useState(true);
  const [breached, setBreached] = useState(false);
  const [sel, setSel] = useState<CaseRow | null>(null);
  const [err, setErr] = useState('');
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);

  const refresh = useCallback(async () => {
    try {
      const [l, s] = await Promise.all([
        api.casesList({ queue: queue || undefined, type: type || undefined, open: openOnly, breached }),
        api.caseStats(),
      ]);
      setCases(l.cases);
      setStats(s);
      setErr('');
    } catch (e) { setErr(humanApiErr(e)); } finally {
      setLoading(false);
    }
  }, [api, queue, type, openOnly, breached]);

  useEffect(() => { refresh(); }, [refresh]);

  // act guards every mutating action: one at a time (double-click safe),
  // with human error copy and a fresh detail panel afterwards.
  const act = async (fn: () => Promise<any>) => {
    setBusy(true);
    try { await fn(); setErr(''); await refresh(); if (sel) setSel(await api.caseGet(sel.id)); }
    catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(false); }
  };

  return (
    <section>
      <h2>Case workbench</h2>
      {stats && (
        <div className="stat-grid">
          <Stat label="Open" v={stats.open} />
          <Stat label="SLA breached" v={stats.breached} warn={stats.breached > 0} />
          <Stat label="Avg resolve (h)" v={stats.avg_resolve_hours.toFixed(1)} />
          <Stat label="CSAT" v={stats.csat_count ? stats.csat_avg.toFixed(1) + '/5' : '—'} />
          <Stat label="Aged 7d+" v={stats.open_by_age_days['7+'] ?? 0} warn={(stats.open_by_age_days['7+'] ?? 0) > 0} />
        </div>
      )}
      <div className="toolbar">
        <select value={queue} onChange={e => setQueue(e.target.value)} aria-label="Filter by queue">
          <option value="">All queues</option>
          {['FRAUD_OPS', 'MEMBER_SERVICES', 'BENEFITS', 'COMPLIANCE', 'OPERATIONS'].map(q => <option key={q}>{q}</option>)}
        </select>
        <select value={type} onChange={e => setType(e.target.value)} aria-label="Filter by type">
          <option value="">All types</option>
          {['FRAUD', 'COMPLAINT', 'CLAIM', 'DEATH_CLAIM', 'SERVICE_REQUEST', 'KYC_REVIEW', 'RECON_BREAK', 'AML_ALERT', 'GENERAL'].map(t => <option key={t}>{t}</option>)}
        </select>
        <label><input type="checkbox" checked={openOnly} onChange={e => setOpenOnly(e.target.checked)} /> Open only</label>
        <label><input type="checkbox" checked={breached} onChange={e => setBreached(e.target.checked)} /> SLA breached</label>
        <button onClick={() => void act(() => api.caseSweep())} disabled={busy}>
          {busy ? 'Working…' : 'Run SLA sweep'}
        </button>
      </div>
      <ErrMsg msg={err} />
      {loading && <Loading label="Loading cases…" />}
      {!loading && (
        <div style={{ display: 'flex', gap: 16, alignItems: 'flex-start' }}>
          <table className="table" style={{ flex: 1 }}>
            <thead><tr>
              <Th>ID</Th><Th>Type</Th><Th>Subject</Th><Th>Pri</Th><Th>Status</Th><Th>Assignee</Th><Th>Due</Th>
            </tr></thead>
            <tbody>
              {cases.map(c => (
                <tr
                  key={c.id}
                  onClick={() => api.caseGet(c.id).then(setSel).catch(e => setErr(humanApiErr(e)))}
                  className={sel?.id === c.id ? 'selected' : c.sla_breached ? 'flag' : undefined}
                  style={{ cursor: 'pointer' }}
                >
                  <Td>{c.id}</Td><Td>{plainLabel(c.type)}</Td><Td>{plainText(c.subject)}</Td>
                  <Td>{c.priority}</Td><Td><Badge label={c.status} /></Td><Td>{c.assignee || '—'}</Td>
                  <Td>{new Date(c.due_at).toLocaleDateString()}</Td>
                </tr>
              ))}
            </tbody>
          </table>
          {cases.length === 0 && (
            <Empty title="No cases match" hint="Try widening the filters or run the SLA sweep." />
          )}
          {sel && <CaseDetail api={api} c={sel} busy={busy} onAct={act} onClose={() => setSel(null)} />}
        </div>
      )}
    </section>
  );
}

function Stat({ label, v, warn }: { label: string; v: React.ReactNode; warn?: boolean }) {
  return (
    <div className={`stat${warn ? ' warn' : ''}`}>
      <div className="stat-label">{label}</div>
      <div className="stat-value">{v}</div>
    </div>
  );
}

function CaseDetail({ api, c, busy, onAct, onClose }: { api: Api; c: CaseRow; busy: boolean; onAct: (fn: () => Promise<any>) => Promise<void>; onClose: () => void }) {
  const [comment, setComment] = useState('');
  const [task, setTask] = useState('');
  const [assignee, setAssignee] = useState(c.assignee || '');
  const [resolution, setResolution] = useState('');
  const [code, setCode] = useState('UPHELD');
  const terminal = c.status === 'RESOLVED' || c.status === 'CLOSED';

  return (
    <aside className="panel" style={{ width: 380, flex: 'none' }}>
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'baseline' }}>
        <h3 style={{ margin: 0 }}>{c.id}</h3>
        <button className="ghost" onClick={onClose} aria-label="Close detail">×</button>
      </div>
      <p><b>{plainText(c.subject)}</b></p>
      <p className="muted">{c.description}</p>
      <p>
        <Badge label={c.type} tone="info" /> <Badge label={c.priority} tone="muted" />{' '}
        <Badge label={c.queue} tone="muted" /> <Badge label={c.status} />
        {c.sla_breached && <> <Badge label="SLA BREACHED" tone="err" /></>}
      </p>
      {c.member_id && <p className="muted">Member: {c.member_id}</p>}
      {c.linked_id && <p className="muted">Linked: {c.linked_kind}/{c.linked_id}</p>}

      <h4>Tasks</h4>
      <ul style={{ paddingLeft: 16, margin: '4px 0' }}>
        {(c.tasks || []).map(t => (
          <li key={t.id} style={{ fontSize: 13 }}>
            {t.done ? '✅' : '⬜'} {t.title}
            {!t.done && <button disabled={busy} style={{ marginLeft: 6 }} onClick={() => void onAct(() => api.caseCompleteTask(c.id, t.id))}>done</button>}
          </li>
        ))}
      </ul>
      {!terminal && (
        <div style={{ display: 'flex', gap: 4 }}>
          <input placeholder="New task" value={task} onChange={e => setTask(e.target.value)} style={{ flex: 1 }} />
          <button disabled={busy || !task} onClick={() => { void onAct(() => api.caseAddTask(c.id, task)).then(() => setTask('')); }}>Add</button>
        </div>
      )}

      <h4>Comments</h4>
      <ul style={{ paddingLeft: 16, margin: '4px 0', maxHeight: 120, overflow: 'auto' }}>
        {(c.comments || []).map((cm, i) => (
          <li key={i} style={{ fontSize: 13 }}><b>{cm.author}</b>: {cm.body}</li>
        ))}
        {(c.comments || []).length === 0 && <li className="muted" style={{ fontSize: 13 }}>No comments yet.</li>}
      </ul>
      <div style={{ display: 'flex', gap: 4 }}>
        <input placeholder="Comment" value={comment} onChange={e => setComment(e.target.value)} style={{ flex: 1 }} />
        <button disabled={busy || !comment} onClick={() => { void onAct(() => api.caseComment(c.id, comment)).then(() => setComment('')); }}>Post</button>
      </div>

      {!terminal && (
        <>
          <h4>Actions</h4>
          <div style={{ display: 'flex', gap: 4, marginBottom: 6 }}>
            <input placeholder="Assignee" value={assignee} onChange={e => setAssignee(e.target.value)} style={{ flex: 1 }} />
            <button disabled={busy || !assignee.trim()} onClick={() => void onAct(() => api.caseAssign(c.id, assignee))}>Assign</button>
          </div>
          <div style={{ display: 'flex', gap: 4, flexWrap: 'wrap' }}>
            <button disabled={busy} onClick={() => void onAct(() => api.caseTransition(c.id, 'IN_PROGRESS', ''))}>Start work</button>
            <button disabled={busy} onClick={() => void onAct(() => api.caseTransition(c.id, 'PENDING_MEMBER', ''))}>Pending member</button>
            <button className="danger" disabled={busy} onClick={() => void onAct(() => api.caseEscalate(c.id, 'manual escalation'))}>Escalate</button>
          </div>
          <h4>Resolve</h4>
          <div style={{ display: 'flex', gap: 4 }}>
            <select value={code} onChange={e => setCode(e.target.value)} aria-label="Resolution code">
              {['UPHELD', 'REJECTED', 'WITHDRAWN', 'CONFIRMED_FRAUD', 'CLEARED', 'FIXED', 'DUPLICATE'].map(x => <option key={x}>{x}</option>)}
            </select>
            <input placeholder="Resolution" value={resolution} onChange={e => setResolution(e.target.value)} style={{ flex: 1 }} />
            <button className="primary" disabled={busy || !resolution} onClick={() => void onAct(() => api.caseResolve(c.id, resolution, code))}>
              {busy ? 'Working…' : 'Resolve'}
            </button>
          </div>
        </>
      )}
      {terminal && c.resolution && (
        <Notice tone="ok">
          {c.resolution_code}: {c.resolution}{c.csat ? ` · CSAT ${c.csat}/5` : ''}
        </Notice>
      )}
    </aside>
  );
}
