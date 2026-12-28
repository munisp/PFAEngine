import { useCallback, useEffect, useState } from 'react';
import { Api } from '../api';
import type { VerificationStatus, VerificationTrigger } from '../api';
import { Badge, Empty, ErrMsg, Loading, Td, Th, humanApiErr, plainLabel } from '../ui';

// Verification ops — the Wave 30 event-trigger queue. Officers see every
// open verification ask (re-verification due, new-device review, …), filter
// by state, acknowledge a trigger under a one-action-at-a-time pending
// state, and open a member verification summary drawer for context.
export default function VerificationOps({ api }: { api: Api }) {
  const [triggers, setTriggers] = useState<VerificationTrigger[]>([]);
  const [filter, setFilter] = useState('');
  const [err, setErr] = useState('');
  const [loading, setLoading] = useState(true);
  const [pending, setPending] = useState('');
  const [confirming, setConfirming] = useState<VerificationTrigger | null>(null);
  const [ackNote, setAckNote] = useState('');
  const [sel, setSel] = useState<VerificationTrigger | null>(null);

  const refresh = useCallback(async () => {
    try {
      const r = await api.verificationTriggers(filter || undefined);
      setTriggers(r.triggers ?? []);
      setErr('');
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setLoading(false); }
  }, [api, filter]);

  useEffect(() => { void refresh(); }, [refresh]);

  // One ack at a time: the confirm button disables and shows its pending
  // state, so a double-click can never file two acknowledgements.
  const ack = async () => {
    if (!confirming) return;
    setPending(`ack-${confirming.id}`);
    try {
      await api.verificationTriggerAck(confirming.id, ackNote.trim());
      setConfirming(null);
      setAckNote('');
      setErr('');
      if (sel?.id === confirming.id) setSel(null);
      await refresh();
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setPending(''); }
  };

  const beginAck = (t: VerificationTrigger) => {
    setConfirming(t);
    setAckNote('');
  };

  return (
    <section>
      <h2>Verification</h2>
      <div className="toolbar" role="group" aria-label="Filter by state">
        <button onClick={() => setFilter('')} className={filter === '' ? 'primary' : undefined}>All</button>
        {STATE_FILTERS.map(f => (
          <button key={f} onClick={() => setFilter(filter === f ? '' : f)}
            className={filter === f ? 'primary' : undefined}>{plainLabel(f)}</button>
        ))}
      </div>
      <ErrMsg msg={err} />

      {loading && <Loading label="Loading…" />}
      {!loading && (
        <div style={{ display: 'flex', gap: 16, alignItems: 'flex-start' }}>
          <table className="table" style={{ flex: 1 }}>
            <thead><tr>
              <Th>Member</Th><Th>What needs checking</Th><Th>State</Th><Th>Age</Th><Th>Opened</Th><Th>Actions</Th>
            </tr></thead>
            <tbody>
              {triggers.map(t => (
                <tr key={t.id} onClick={() => setSel(sel?.id === t.id ? null : t)}
                  className={sel?.id === t.id ? 'selected' : undefined}
                  style={{ cursor: 'pointer' }}>
                  <Td>{t.subject_id}</Td>
                  <Td>{humanise(t.action)}</Td>
                  <Td><Badge label={t.state} /></Td>
                  <Td>{ageLabel(t.created_at)}</Td>
                  <Td>{new Date(t.created_at).toLocaleString()}</Td>
                  <td onClick={e => e.stopPropagation()}>
                    {t.state === 'OPEN' && (
                      <span className="row-actions">
                        <button className="primary" disabled={pending !== ''}
                          onClick={() => beginAck(t)}>
                          {pending === `ack-${t.id}` ? 'Saving…' : 'Mark as seen'}
                        </button>
                      </span>
                    )}
                    {t.state === 'ACKED' && t.acked_by && (
                      <span className="muted" style={{ fontSize: 12 }}>by {t.acked_by}</span>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
          {triggers.length === 0 && <Empty title="Nothing to check here" hint="Try a different state filter." />}

          {confirming && (
            <div className="panel" role="alertdialog" aria-label="Mark as seen"
              style={{ width: 340, flex: 'none' }}>
              <h3 style={{ marginTop: 0 }}>Mark as seen: {humanise(confirming.action)}?</h3>
              <p className="muted">
                {confirming.subject_id} · opened {new Date(confirming.created_at).toLocaleString()}
                {confirming.detail && <span> — {confirming.detail}</span>}
              </p>
              <p className="muted">
                This records that you have seen it and acted, or planned to. The reminder in the
                member's app goes away once the check itself is finished.
              </p>
              <input
                placeholder="Note (optional)"
                value={ackNote}
                onChange={e => setAckNote(e.target.value)}
                style={{ width: '100%', marginBottom: 8 }}
                aria-label="Note"
              />
              <div style={{ display: 'flex', gap: 8 }}>
                <button className="primary" disabled={pending !== ''} onClick={() => void ack()}>
                  {pending === `ack-${confirming.id}` ? 'Saving…' : 'Confirm'}
                </button>
                <button className="ghost" disabled={pending !== ''}
                  onClick={() => { setConfirming(null); setAckNote(''); }}>
                  Cancel
                </button>
              </div>
            </div>
          )}

          {sel && (
            <MemberSummary api={api} memberId={sel.subject_id}
              trigger={sel}
              onAck={sel.state === 'OPEN' ? () => beginAck(sel) : undefined}
              onClose={() => setSel(null)} />
          )}
        </div>
      )}
    </section>
  );
}

const STATE_FILTERS = ['OPEN', 'ACKED', 'RESOLVED'];

// Plain words for each kind of check the system opens.
const ACTION_LABEL: Record<string, string> = {
  open_ekyc_session: 'Identity check started',
  open_kyb_review: 'Business check waiting for review',
  flag_device_review: 'Sign-in from a new device',
  flag_employment_change: 'Change of employer',
  flag_kyb_rescreen: 'Business needs checking again',
};

/** humanise turns a trigger action into plain words. */
function humanise(raw: string): string {
  return ACTION_LABEL[raw] ?? plainLabel(raw);
}

/** ageLabel renders how long a trigger has been open (recon-style aging). */
function ageLabel(openedAt: string): string {
  const ms = Date.now() - Date.parse(openedAt);
  if (Number.isNaN(ms) || ms < 0) return '—';
  const hours = Math.floor(ms / 3600000);
  if (hours < 24) return `${Math.max(1, hours)}h`;
  const days = Math.floor(hours / 24);
  return `${days}d`;
}

/** MemberSummary is the verification-summary drawer: the consolidated
    member status read (eKYC state, KYB businesses, open triggers, liveness
    pairing) next to the queue row. */
function MemberSummary({ api, memberId, trigger, onAck, onClose }: {
  api: Api;
  memberId: string;
  trigger: VerificationTrigger;
  onAck?: () => void;
  onClose: () => void;
}) {
  const [status, setStatus] = useState<VerificationStatus | null>(null);
  const [err, setErr] = useState('');
  const [loading, setLoading] = useState(true);

  const refresh = useCallback(async () => {
    setLoading(true);
    try {
      setStatus(await api.verificationMemberStatus(memberId));
      setErr('');
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setLoading(false); }
  }, [api, memberId]);

  useEffect(() => { void refresh(); }, [refresh]);

  return (
    <aside className="panel" style={{ width: 380, flex: 'none' }}
      aria-label={`Verification summary for ${memberId}`}>
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'baseline' }}>
        <h3 style={{ margin: 0 }}>{memberId}</h3>
        <button className="ghost" onClick={onClose} aria-label="Close summary">×</button>
      </div>
      <p className="muted">
        Selected: {humanise(trigger.action)} · <Badge label={trigger.state} />
      </p>
      {loading && <Loading rows={3} label="Loading member verification…" />}
      {!loading && err && <ErrMsg msg={err} />}
      {!loading && !err && status && (
        <>
          <h4>Identity check</h4>
          {status.kyc ? (
            <p className="muted">
              <Badge label={status.kyc.decision || status.kyc.state} />
              {status.kyc.case_id && <span> · case {status.kyc.case_id}</span>}
            </p>
          ) : (
            <p className="muted">No eKYC session on record.</p>
          )}
          <h4>Business checks</h4>
          {(status.kyb ?? []).length === 0 && <p className="muted">None on record.</p>}
          {(status.kyb ?? []).map(b => (
            <p key={b.employer_id || b.name} className="muted">
              {b.name} <Badge label={b.status} />
            </p>
          ))}
          <h4>Live selfie before sensitive changes</h4>
          <p className="muted">
            {status.liveness?.pairing_required
              ? `Required before: ${(status.liveness.actions ?? []).map(a => plainLabel(a).toLowerCase()).join(', ') || 'high-value actions'}`
              : 'Not required.'}
          </p>
          <h4>Open reasons to check again</h4>
          {(status.triggers ?? []).filter(t => t.state === 'OPEN').length === 0 && (
            <p className="muted">None open.</p>
          )}
          <ul style={{ paddingLeft: 16, margin: '4px 0' }}>
            {(status.triggers ?? []).filter(t => t.state === 'OPEN').map(t => (
              <li key={t.id} style={{ fontSize: 12 }}>
                {humanise(t.action)} — opened {ageLabel(t.created_at)} ago
              </li>
            ))}
          </ul>
          {onAck && (
            <button className="primary" onClick={onAck}>Ack this trigger</button>
          )}
        </>
      )}
    </aside>
  );
}
