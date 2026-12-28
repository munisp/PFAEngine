import { useEffect, useState } from 'react';
import type { Api, MemberRow, NewMemberResult } from '../api';
import { Empty, ErrMsg, Loading, Td, Th, humanApiErr, parseApiErr } from '../ui';

const FUNDS: { id: string; label: string }[] = [
  { id: 'FUND_II', label: 'Fund II (default, age 49 and under)' },
  { id: 'FUND_III', label: 'Fund III (default, age 50 and over)' },
  { id: 'FUND_I', label: 'Fund I (higher growth, by choice)' },
  { id: 'FUND_VI', label: 'Fund VI (non-interest)' },
];

function ageFrom(dob: string): number | undefined {
  const t = new Date(dob);
  if (Number.isNaN(t.getTime())) return undefined;
  const now = new Date();
  let a = now.getFullYear() - t.getFullYear();
  const m = now.getMonth() - t.getMonth();
  if (m < 0 || (m === 0 && now.getDate() < t.getDate())) a--;
  return a;
}
const fundForAge = (dob: string) => ((ageFrom(dob) ?? 0) >= 50 ? 'FUND_III' : 'FUND_II');
const fmtDate = (s: string) => new Date(s).toLocaleString('en-NG', { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });

type Stage = 'details' | 'account' | 'signin' | 'done';
const empty = { full_name: '', dob: '', phone: '', email: '', nin: '', bvn: '' };

// Branch onboarding: an officer registers a walk-in member. The NIN (and
// BVN, if given) is checked on the spot, the pension account is opened in
// the fund for the member's age, and the member types the password they
// will sign in with. Newest members are listed first.
export default function NewMember({ api }: { api: Api }) {
  const [form, setForm] = useState(empty);
  const [stage, setStage] = useState<Stage>('details');
  const [member, setMember] = useState<NewMemberResult>();
  const [fund, setFund] = useState('FUND_II');
  const [pin, setPin] = useState('');
  const [pw, setPw] = useState('');
  const [pw2, setPw2] = useState('');
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState('');
  const [list, setList] = useState<MemberRow[]>();

  async function load() {
    try { setList((await api.members()).members ?? []); } catch (e) { setList([]); setMsg(humanApiErr(e)); }
  }
  useEffect(() => { void load(); }, []); // eslint-disable-line react-hooks/exhaustive-deps

  const set = (k: keyof typeof empty) => (e: React.ChangeEvent<HTMLInputElement>) => setForm({ ...form, [k]: e.target.value });

  async function register(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true); setMsg('');
    try {
      const r = await api.newMember({
        full_name: form.full_name.trim(), dob: form.dob, phone: form.phone.trim(),
        email: form.email.trim() || undefined, nin: form.nin.trim(), bvn: form.bvn.trim() || undefined,
      });
      if (r.duplicate_of) { setMsg(`This NIN is already registered to member ${r.duplicate_of}. Use that record instead.`); return; }
      setMember(r); setFund(fundForAge(form.dob)); setStage('account');
      await load();
    } catch (err) {
      const x = parseApiErr(err);
      setMsg(x.code === 'KYC_FAILED' ? 'The NIN or BVN did not match the name and date of birth. Check the details with the member.' : humanApiErr(err));
    } finally { setBusy(false); }
  }

  async function openAccount() {
    if (!member) return;
    setBusy(true); setMsg('');
    try {
      const rsa = await api.openRsa(member.member_id, fund, form.nin.trim());
      setPin(rsa.pin ?? ''); setStage('signin');
      await load();
    } catch (err) {
      const x = parseApiErr(err);
      setMsg(x.code === 'DUPLICATE_IDENTITY' ? 'This NIN belongs to another member.' : humanApiErr(err));
    } finally { setBusy(false); }
  }

  async function createSignIn(e: React.FormEvent) {
    e.preventDefault();
    if (!member) return;
    if (pw.length < 8) { setMsg('The password needs at least 8 characters.'); return; }
    if (pw !== pw2) { setMsg('The two passwords are not the same.'); return; }
    setBusy(true); setMsg('');
    try {
      await api.memberLogin(member.member_id, pw);
      setPw(''); setPw2(''); setStage('done');
    } catch (err) {
      const x = parseApiErr(err);
      setMsg(x.code === 'LOGIN_EXISTS' ? 'This member already has a sign-in.' : humanApiErr(err));
    } finally { setBusy(false); }
  }

  function restart() { setForm(empty); setMember(undefined); setPin(''); setStage('details'); setMsg(''); }

  const age = ageFrom(form.dob);
  return (
    <section>
      <h2>New member</h2>
      <p className="muted">Register a member at the branch. Their NIN is checked as you save, then their pension account is opened and they choose a password for the app.</p>
      <ol className="steps" aria-label="Progress">
        {(['details', 'account', 'signin', 'done'] as Stage[]).map((s, i) => (
          <li key={s} className={s === stage ? 'current' : undefined} aria-current={s === stage ? 'step' : undefined}>
            {i + 1}. {{ details: 'Personal details', account: 'Pension account', signin: 'App sign-in', done: 'Finished' }[s]}
          </li>
        ))}
      </ol>
      <ErrMsg msg={msg} />

      {stage === 'details' && (
        <form className="panel form-grid" onSubmit={e => void register(e)}>
          <label>Full name<input required value={form.full_name} onChange={set('full_name')} autoComplete="off" /></label>
          <label>Date of birth<input required type="date" value={form.dob} onChange={set('dob')} /></label>
          <label>Phone number<input required inputMode="tel" value={form.phone} onChange={set('phone')} autoComplete="off" /></label>
          <label>E-mail (optional)<input type="email" value={form.email} onChange={set('email')} autoComplete="off" /></label>
          <label>NIN<input required inputMode="numeric" pattern="[0-9]{11}" title="11 digits" value={form.nin} onChange={set('nin')} autoComplete="off" /></label>
          <label>BVN (optional)<input inputMode="numeric" pattern="[0-9]{11}" title="11 digits" value={form.bvn} onChange={set('bvn')} autoComplete="off" /></label>
          <div className="toolbar"><button className="primary" disabled={busy}>{busy ? 'Checking NIN…' : 'Check NIN and register'}</button></div>
        </form>
      )}

      {stage === 'account' && member && (
        <div className="panel">
          <p className="ok" role="status">NIN confirmed{member.bvn_verified ? ' and BVN confirmed' : ''}. {member.full_name} is registered as member {member.member_id}.</p>
          <label>Fund{age !== undefined ? ` (member is ${age})` : ''}
            <select value={fund} onChange={e => setFund(e.target.value)}>
              {FUNDS.map(f => <option key={f.id} value={f.id}>{f.label}</option>)}
            </select>
          </label>
          <div className="toolbar"><button className="primary" disabled={busy} onClick={() => void openAccount()}>{busy ? 'Opening…' : 'Open pension account'}</button></div>
        </div>
      )}

      {stage === 'signin' && member && (
        <form className="panel form-grid" onSubmit={e => void createSignIn(e)}>
          <p className="ok" role="status">Pension account opened{pin ? `, PIN ${pin}` : ''}.</p>
          <p className="muted">Hand the keyboard to the member. They type the password they will use in the app; staff never see it.</p>
          <label>Username<input readOnly value={member.member_id} /></label>
          <label>Password<input type="password" required minLength={8} value={pw} onChange={e => setPw(e.target.value)} autoComplete="new-password" /></label>
          <label>Type it again<input type="password" required minLength={8} value={pw2} onChange={e => setPw2(e.target.value)} autoComplete="new-password" /></label>
          <div className="toolbar"><button className="primary" disabled={busy}>{busy ? 'Saving…' : 'Create app sign-in'}</button></div>
        </form>
      )}

      {stage === 'done' && member && (
        <div className="panel">
          <p className="ok" role="status">{member.full_name} can now sign in to the app with username {member.member_id}.</p>
          <p className="muted">Their identity check (photo and selfie) opens in Identity checks.</p>
          <div className="toolbar"><button className="primary" onClick={restart}>Register another member</button></div>
        </div>
      )}

      <h3>Members, newest first</h3>
      {list === undefined ? <Loading /> : list.length === 0 ? <Empty title="No members yet" /> : (
        <table className="table">
          <thead><tr><Th>Member</Th><Th>Name</Th><Th>Fund</Th><Th>Registered</Th></tr></thead>
          <tbody>
            {list.slice(0, 15).map(m => (
              <tr key={m.id} className={m.id === member?.member_id ? 'selected' : undefined}>
                <Td>{m.id}</Td><Td>{m.full_name}</Td><Td>{m.fund_name ?? 'Account not opened yet'}</Td><Td>{fmtDate(m.created_at)}</Td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}
