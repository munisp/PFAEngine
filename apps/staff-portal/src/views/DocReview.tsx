import { useCallback, useEffect, useState } from 'react';
import { Api } from '../api';
import type { StaffDoc } from '../api';
import { Badge, Empty, ErrMsg, Loading, Td, Th, humanApiErr } from '../ui';

// Document review — maker-checker queue for member-uploaded KYC/claim
// documents. Review decision posts back and removes the item from the queue.
export default function DocReview({ api }: { api: Api }) {
  const [docs, setDocs] = useState<StaffDoc[]>([]);
  const [sel, setSel] = useState<StaffDoc | null>(null);
  const [note, setNote] = useState('');
  const [err, setErr] = useState('');
  const [toast, setToast] = useState('');
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState<'approve' | 'reject' | ''>('');

  const refresh = useCallback(async () => {
    try { setDocs((await api.docsPending()).documents); setErr(''); }
    catch (e) { setErr(humanApiErr(e)); }
    finally { setLoading(false); }
  }, [api]);

  useEffect(() => { void refresh(); }, [refresh]);

  // One decision at a time: the buttons disable and show their pending
  // state so a double-click can never file two conflicting reviews.
  const review = async (approve: boolean) => {
    if (!sel) return;
    setBusy(approve ? 'approve' : 'reject');
    try {
      await api.docReview(sel.id, approve, note);
      setToast(`Document ${sel.filename} ${approve ? 'approved' : 'rejected'}.`);
      setSel(null);
      setNote('');
      setErr('');
      await refresh();
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(''); }
  };

  return (
    <section>
      <h2>Document review</h2>
      <ErrMsg msg={err} />
      {toast && <p className="ok" role="status">{toast}</p>}
      {loading && <Loading label="Loading the review queue…" />}
      {!loading && docs.length === 0 && !err && (
        <Empty title="Queue clear" hint="Member-uploaded documents will appear here for review." />
      )}
      {!loading && docs.length > 0 && (
        <div style={{ display: 'flex', gap: 16, alignItems: 'flex-start' }}>
          <table className="table" style={{ flex: 1 }}>
            <thead><tr>
              <Th>Member</Th><Th>Kind</Th><Th>Filename</Th><Th num>Size</Th><Th>Submitted</Th>
            </tr></thead>
            <tbody>
              {docs.map(d => (
                <tr
                  key={d.id}
                  onClick={() => { setSel(d); setNote(''); setToast(''); }}
                  className={sel?.id === d.id ? 'selected' : undefined}
                  style={{ cursor: 'pointer' }}
                >
                  <Td>{d.member_id}</Td>
                  <Td><Badge label={d.kind} tone="info" /></Td>
                  <Td>{d.filename}</Td>
                  <Td num>{(d.size_bytes / 1024).toFixed(1)} KB</Td>
                  <Td>{new Date(d.uploaded_at).toLocaleString()}</Td>
                </tr>
              ))}
            </tbody>
          </table>
          {sel && (
            <aside className="panel" style={{ width: 380, flex: 'none' }}>
              <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'baseline' }}>
                <h3 style={{ margin: 0 }}>{sel.filename}</h3>
                <button className="ghost" onClick={() => setSel(null)} aria-label="Close detail">×</button>
              </div>
              <p className="muted">
                {sel.id} · {sel.kind} · {sel.mime} · {(sel.size_bytes / 1024).toFixed(1)} KB
              </p>
              <p className="muted">Member: {sel.member_id}</p>
              <p className="muted">Submitted: {new Date(sel.uploaded_at).toLocaleString()}</p>
              <p className="muted">
                Ref: <a href={sel.ref} target="_blank" rel="noreferrer">{sel.ref}</a>
              </p>
              <p className="mono" style={{ fontSize: 12, wordBreak: 'break-all' }}>SHA-256: {sel.sha256}</p>
              <h4>Decision</h4>
              <input
                placeholder="Review note"
                value={note}
                onChange={e => setNote(e.target.value)}
                style={{ width: '100%', marginBottom: 8 }}
                aria-label="Review note"
              />
              <div style={{ display: 'flex', gap: 8 }}>
                <button className="primary" disabled={busy !== ''} onClick={() => void review(true)}>
                  {busy === 'approve' ? 'Approving…' : 'Approve'}
                </button>
                <button className="danger" disabled={busy !== ''} onClick={() => void review(false)}>
                  {busy === 'reject' ? 'Rejecting…' : 'Reject'}
                </button>
              </div>
            </aside>
          )}
        </div>
      )}
    </section>
  );
}
