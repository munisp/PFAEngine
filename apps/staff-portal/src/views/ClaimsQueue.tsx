import { useEffect, useState } from 'react';
import { naira } from '../api';
import type { Api, Claim } from '../api';
import { Badge, Empty, ErrMsg, Loading, Td, Th, humanApiErr, parseApiErr, statusTone } from '../ui';

const TYPE_LABEL: Record<string, string> = {
  PROGRAMMED_WITHDRAWAL: 'Monthly pension (programmed withdrawal)',
  ANNUITY_HANDOFF: 'Annuity (insurer hand-off)',
  LUMP_SUM: 'Lump sum',
  INVALIDITY: 'Ill-health retirement',
  DEATH: 'Death benefit',
  EARLY_ACCESS_25: '25% early access',
};
const STATE_LABEL: Record<string, string> = {
  SUBMITTED: 'Waiting for a decision',
  DOCS_VERIFIED: 'Documents checked',
  APPROVED: 'Approved',
  REJECTED: 'Rejected',
  PAYMENT_INSTRUCTED: 'Payment sent to custodian',
  PAID: 'Paid',
};
const plain = (m: Record<string, string>, v: string) =>
  m[v] ?? v.replace(/_/g, ' ').toLowerCase().replace(/^./, c => c.toUpperCase());
const canDecide = (c: Claim) => c.state === 'SUBMITTED' || c.state === 'DOCS_VERIFIED';

// Maker-checker claims decisions (FR-401). The API takes the approver
// from the signed-in officer and refuses a self-approval.
export default function ClaimsQueue({ api }: { api: Api }) {
  const [claims, setClaims] = useState<Claim[]>();
  const [sel, setSel] = useState<Claim>();
  const [reason, setReason] = useState('');
  const [msg, setMsg] = useState('');
  const [ok, setOk] = useState('');
  const [busy, setBusy] = useState<'approve' | 'reject' | ''>('');

  async function load() {
    try {
      const r = await api.claims();
      setClaims(r.claims ?? []);
    } catch (e) { setClaims([]); setMsg(humanApiErr(e)); }
  }
  useEffect(() => { void load(); }, []); // eslint-disable-line react-hooks/exhaustive-deps

  async function decide(approve: boolean) {
    if (!sel) return;
    setBusy(approve ? 'approve' : 'reject'); setMsg(''); setOk('');
    try {
      const c = await api.decideClaim(sel.id, '', approve,
        reason.trim() || (approve ? 'Documents checked' : 'Not enough evidence'));
      setOk(`Claim ${c.id}: ${plain(STATE_LABEL, c.state)} (${naira(c.amount_kobo)})`);
      setSel(undefined); setReason('');
      await load();
    } catch (e) {
      const err = parseApiErr(e);
      setMsg(/dual|approver|submitter/i.test(err.detail)
        ? 'You submitted this claim, so another officer has to decide it.'
        : humanApiErr(e));
    } finally { setBusy(''); }
  }

  const waiting = (claims ?? []).filter(canDecide).length;
  return (
    <section>
      <h2>Benefit claims</h2>
      <p className="muted">
        Pick a claim to approve or reject. The officer who submitted a claim cannot decide it.
      </p>
      {ok && <p className="ok" role="status">{ok}</p>}
      <ErrMsg msg={msg} />
      {claims === undefined ? <Loading /> : claims.length === 0 ? (
        <Empty title="No claims yet" hint="Claims members submit appear here." />
      ) : (
        <>
          <p className="muted">{waiting} waiting for a decision · {claims.length} in total</p>
          <table className="table">
            <thead><tr><Th>Claim</Th><Th>Member account</Th><Th>Type</Th><Th num>Amount</Th><Th>Submitted</Th><Th>Status</Th></tr></thead>
            <tbody>
              {claims.map(c => (
                <tr key={c.id} className={sel?.id === c.id ? 'selected' : undefined}
                  onClick={() => canDecide(c) && setSel(c)} style={{ cursor: canDecide(c) ? 'pointer' : undefined }}>
                  <Td>{canDecide(c)
                    ? <button className="link" onClick={() => setSel(c)}>{c.id}</button>
                    : c.id}</Td>
                  <Td>{c.rsa_id}</Td>
                  <Td>{plain(TYPE_LABEL, c.type)}</Td>
                  <Td num>{naira(c.amount_kobo)}</Td>
                  <Td>{c.submitted_at ? new Date(c.submitted_at).toLocaleDateString('en-NG', { day: 'numeric', month: 'short', year: 'numeric' }) : '—'}</Td>
                  <Td><Badge label={plain(STATE_LABEL, c.state)} tone={statusTone(c.state)} /></Td>
                </tr>
              ))}
            </tbody>
          </table>
        </>
      )}
      {sel && (
        <div className="panel">
          <h3>Decide {sel.id}</h3>
          <p>{plain(TYPE_LABEL, sel.type)} of {naira(sel.amount_kobo)} for {sel.rsa_id}, submitted by {sel.submitted_by.replace(/^acct-[a-z]+-/, "")}.</p>
          <div className="toolbar">
            <input aria-label="Reason" placeholder="Reason (optional)" value={reason} onChange={e => setReason(e.target.value)} />
            <button className="primary" disabled={busy !== ''} onClick={() => void decide(true)}>
              {busy === 'approve' ? 'Approving…' : 'Approve'}
            </button>
            <button className="danger" disabled={busy !== ''} onClick={() => void decide(false)}>
              {busy === 'reject' ? 'Rejecting…' : 'Reject'}
            </button>
            <button disabled={busy !== ''} onClick={() => setSel(undefined)}>Cancel</button>
          </div>
        </div>
      )}
    </section>
  );
}
