import { useEffect, useState } from 'react';
import { Api, naira } from '../api';
import type { Campaign, Member360 } from '../api';
import { Badge, Empty, ErrMsg, Td, Th, humanApiErr, plainLabel } from '../ui';

// CRM — member 360 single-pane view, segment explorer, campaign manager
// and the PenCom quarterly complaints register (Tranche 20).
export default function CRM({ api }: { api: Api }) {
  const [memberId, setMemberId] = useState('');
  const [v, setV] = useState<Member360 | null>(null);
  const [err, setErr] = useState('');
  const [busy, setBusy] = useState('');
  const [campaigns, setCampaigns] = useState<Campaign[]>([]);
  const [cmp, setCmp] = useState({ name: '', segment: 'DORMANT', channel: 'SMS', message: '' });
  const [register, setRegister] = useState<any[] | null>(null);

  useEffect(() => { api.crmCampaigns().then(r => setCampaigns(r.campaigns)).catch(() => {}); }, [api]);

  const load360 = async () => {
    setBusy('360'); setErr('');
    try { setV(await api.crmMember360(memberId.trim())); }
    catch (e) { setV(null); setErr(humanApiErr(e)); }
    finally { setBusy(''); }
  };
  const createCampaign = async () => {
    setBusy('create'); setErr('');
    try {
      await api.crmCreateCampaign(cmp.name, cmp.segment, cmp.channel, cmp.message);
      setCampaigns((await api.crmCampaigns()).campaigns);
      setCmp({ name: '', segment: 'DORMANT', channel: 'SMS', message: '' });
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(''); }
  };
  const launch = async (id: string) => {
    setBusy(id); setErr('');
    try {
      await api.crmLaunchCampaign(id);
      setCampaigns((await api.crmCampaigns()).campaigns);
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(''); }
  };
  const loadRegister = async () => {
    setBusy('register'); setErr('');
    try {
      const to = new Date().toISOString().slice(0, 10);
      const from = new Date(Date.now() - 90 * 86400_000).toISOString().slice(0, 10);
      setRegister((await api.crmComplaintsRegister(from, to)).register);
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(''); }
  };

  return (
    <section>
      <h2>Member overview</h2>
      <div className="toolbar">
        <input placeholder="Member ID" value={memberId} onChange={e => setMemberId(e.target.value)} style={{ width: 220 }} />
        <button className="primary" onClick={() => void load360()} disabled={busy !== '' || !memberId.trim()}>
          {busy === '360' ? 'Loading…' : 'Show member'}
        </button>
      </div>
      <ErrMsg msg={err} />
      {v && (
        <div className="panel">
          <h3 style={{ marginTop: 0 }}>{v.member_id}</h3>
          <p className="muted">
            Age {v.facts.age_years} · Balance {naira(v.facts.balance_kobo)} · Joined {new Date(v.facts.joined_at).toLocaleDateString()}
            {v.facts.micro_pension && ' · Micro-pension'}{v.facts.diaspora && ' · Diaspora'}
          </p>
          <p>
            Segments: {v.segments.map(s => <Badge key={s} label={s} tone="info" />)}
          </p>
          <p className="muted">
            CSAT {v.csat_avg ? v.csat_avg.toFixed(1) + '/5' : '—'} · Complaints {v.complaints_total} (upheld {v.complaints_upheld}) · Open cases {v.open_cases?.length ?? 0}
          </p>
          <h4>Timeline</h4>
          <ul style={{ paddingLeft: 16, maxHeight: 180, overflow: 'auto' }}>
            {(v.timeline || []).map(ix => (
              <li key={ix.id} style={{ fontSize: 13 }}>
                {new Date(ix.at).toLocaleString()} — <b>{plainLabel(ix.channel)}</b> {ix.direction === 'OUTBOUND' ? '→' : '←'} {ix.summary}
                {ix.case_id && <span className="muted"> ({ix.case_id})</span>}
              </li>
            ))}
            {(v.timeline || []).length === 0 && <li className="muted" style={{ fontSize: 13 }}>No interactions recorded yet.</li>}
          </ul>
        </div>
      )}

      <h2>Campaigns</h2>
      <div className="toolbar">
        <input placeholder="Campaign name" value={cmp.name} onChange={e => setCmp({ ...cmp, name: e.target.value })} />
        <select value={cmp.segment} onChange={e => setCmp({ ...cmp, segment: e.target.value })} aria-label="Segment">
          {['DORMANT', 'HIGH_VALUE', 'MICRO_PENSION', 'DIASPORA', 'PRE_RETIREMENT', 'NEW_MEMBER', 'AT_RISK', 'ACTIVE'].map(s => <option key={s} value={s}>{plainLabel(s)}</option>)}
        </select>
        <select value={cmp.channel} onChange={e => setCmp({ ...cmp, channel: e.target.value })} aria-label="Channel">
          {['SMS', 'WHATSAPP', 'EMAIL', 'USSD'].map(c => <option key={c} value={c}>{plainLabel(c)}</option>)}
        </select>
        <input placeholder="Message" value={cmp.message} onChange={e => setCmp({ ...cmp, message: e.target.value })} style={{ width: 260 }} />
        <button onClick={() => void createCampaign()} disabled={busy !== '' || !cmp.name || !cmp.message}>
          {busy === 'create' ? 'Drafting…' : 'Draft'}
        </button>
      </div>
      <table className="table">
        <thead><tr><Th>Name</Th><Th>Segment</Th><Th>Channel</Th><Th>Status</Th><Th num>Recipients</Th><Th>{''}</Th></tr></thead>
        <tbody>
          {campaigns.map(c => (
            <tr key={c.id}>
              <Td>{c.name}</Td><Td>{plainLabel(c.segment)}</Td><Td>{plainLabel(c.channel)}</Td>
              <Td><Badge label={c.status} /></Td><Td num>{c.recipients}</Td>
              <Td>{c.status === 'DRAFT' && (
                <button className="primary" onClick={() => void launch(c.id)} disabled={busy !== ''}>
                  {busy === c.id ? 'Launching…' : 'Launch'}
                </button>
              )}</Td>
            </tr>
          ))}
        </tbody>
      </table>
      {campaigns.length === 0 && <Empty title="No campaigns yet" hint="Draft a segment campaign above." />}

      <h2>PenCom complaints register (last quarter)</h2>
      <div className="toolbar">
        <button onClick={() => void loadRegister()} disabled={busy !== ''}>
          {busy === 'register' ? 'Generating…' : 'Generate register'}
        </button>
      </div>
      {register && (
        <table className="table">
          <thead><tr><Th>Case</Th><Th>Member</Th><Th>Subject</Th><Th>Received</Th><Th>Status</Th><Th>Outcome</Th><Th num>Days</Th></tr></thead>
          <tbody>
            {register.map(r => (
              <tr key={r.case_id}>
                <Td>{r.case_id}</Td><Td>{r.member_id}</Td><Td>{r.subject}</Td>
                <Td>{new Date(r.received_at).toLocaleDateString()}</Td>
                <Td><Badge label={r.status} /></Td><Td>{r.outcome || '—'}</Td><Td num>{r.days_to_resolve}</Td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {register && register.length === 0 && <Empty title="No complaints in period." />}
    </section>
  );
}
