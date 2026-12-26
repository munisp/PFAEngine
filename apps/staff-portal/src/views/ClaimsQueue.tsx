import { useState } from 'react';
import { Api, naira } from '../api';
import { ErrMsg, humanApiErr, parseApiErr } from '../ui';

// Maker-checker claims decisions (FR-401). The API enforces
// approver ≠ submitter; this view is the checker's workbench.
export default function ClaimsQueue({ api }: { api: Api }) {
  const [claimId, setClaimId] = useState('');
  const [approver, setApprover] = useState('');
  const [msg, setMsg] = useState('');
  const [ok, setOk] = useState('');
  const [busy, setBusy] = useState<'approve' | 'reject' | ''>('');

  async function decide(approve: boolean) {
    setBusy(approve ? 'approve' : 'reject'); setMsg(''); setOk('');
    try {
      const c = await api.decideClaim(claimId.trim(), approver.trim(), approve, approve ? 'docs verified' : 'insufficient evidence');
      setOk(`Claim ${c.id} decided: ${c.state} (${naira(c.amount_kobo)})`);
    } catch (e) {
      // Dual control: approver must differ from the submitter — name it.
      const err = parseApiErr(e);
      setMsg(/dual|approver/i.test(err.detail)
        ? `Dual control: ${err.detail} — the approver must be a different officer from the submitter.`
        : humanApiErr(e));
    } finally {
      setBusy('');
    }
  }

  const ready = claimId.trim() && approver.trim();
  return (
    <section>
      <h2>Claims maker-checker</h2>
      <p className="muted">
        Decide a submitted claim. The approver must differ from the officer who submitted it —
        the engine rejects a self-approval.
      </p>
      <div className="toolbar">
        <input placeholder="Claim ID" value={claimId} onChange={e => setClaimId(e.target.value)} />
        <input placeholder="Approver (≠ submitter)" value={approver} onChange={e => setApprover(e.target.value)} />
        <button className="primary" disabled={busy !== '' || !ready} onClick={() => void decide(true)}>
          {busy === 'approve' ? 'Approving…' : 'Approve'}
        </button>
        <button className="danger" disabled={busy !== '' || !ready} onClick={() => void decide(false)}>
          {busy === 'reject' ? 'Rejecting…' : 'Reject'}
        </button>
      </div>
      {ok && <p className="ok" role="status">{ok}</p>}
      <ErrMsg msg={msg} />
    </section>
  );
}
