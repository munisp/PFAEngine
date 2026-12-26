import { useCallback, useEffect, useState } from 'react';
import { Api } from '../api';
import type { Appt, Branch, BranchInput } from '../api';
import { Badge, Empty, ErrMsg, Loading, Td, Th, humanApiErr } from '../ui';

// Branches & appointments — branch directory management plus the per-day
// appointment board with status transitions (check-in → done / no-show / cancel).
export default function Branches({ api }: { api: Api }) {
  const [branches, setBranches] = useState<Branch[]>([]);
  const [sel, setSel] = useState('');
  const [date, setDate] = useState(new Date().toISOString().slice(0, 10));
  const [appts, setAppts] = useState<Appt[]>([]);
  const [showForm, setShowForm] = useState(false);
  const [form, setForm] = useState<BranchInput>({
    name: '', address: '', city: '', state: '', phone: '', email: '', open_hours: 'Mon–Fri 9:00–16:00',
  });
  const [err, setErr] = useState('');
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState('');

  const refresh = useCallback(async () => {
    try {
      const r = await api.branchesList();
      setBranches(r.branches);
      if (!sel && r.branches.length > 0) setSel(r.branches[0].id);
      setErr('');
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setLoading(false); }
  }, [api, sel]);

  useEffect(() => { void refresh(); }, [refresh]);

  const loadAppts = useCallback(async () => {
    if (!sel) { setAppts([]); return; }
    try { setAppts((await api.appointmentsList(sel, date)).appointments); setErr(''); }
    catch (e) { setErr(humanApiErr(e)); }
  }, [api, sel, date]);

  useEffect(() => { void loadAppts(); }, [loadAppts]);

  const addBranch = async () => {
    setBusy('add');
    try {
      await api.branchAdd({
        ...form,
        slot_minutes: form.slot_minutes || undefined,
        slots_per_day: form.slots_per_day || undefined,
      });
      setForm({ name: '', address: '', city: '', state: '', phone: '', email: '', open_hours: 'Mon–Fri 9:00–16:00' });
      setShowForm(false);
      setErr('');
      await refresh();
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(''); }
  };

  // Appointment transitions are one-at-a-time — the board disables while a
  // transition is in flight so the front desk cannot double-fire check-in.
  const transition = async (id: string, to: string) => {
    setBusy(id);
    try { await api.apptTransition(id, to); setErr(''); await loadAppts(); }
    catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(''); }
  };

  return (
    <section>
      <h2>Branches &amp; appointments</h2>
      <ErrMsg msg={err} />

      <div className="toolbar" style={{ justifyContent: 'space-between' }}>
        <h3 style={{ margin: 0 }}>Branches</h3>
        <button onClick={() => setShowForm(!showForm)}>{showForm ? 'Hide form' : 'Add branch'}</button>
      </div>
      {showForm && (
        <div className="panel" style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
          <input placeholder="Name" value={form.name} onChange={e => setForm({ ...form, name: e.target.value })} />
          <input placeholder="Address" value={form.address} onChange={e => setForm({ ...form, address: e.target.value })} />
          <input placeholder="City" value={form.city} onChange={e => setForm({ ...form, city: e.target.value })} />
          <input placeholder="State" value={form.state} onChange={e => setForm({ ...form, state: e.target.value })} />
          <input placeholder="Phone" value={form.phone} onChange={e => setForm({ ...form, phone: e.target.value })} />
          <input placeholder="Email" value={form.email} onChange={e => setForm({ ...form, email: e.target.value })} />
          <input placeholder="Open hours" value={form.open_hours} onChange={e => setForm({ ...form, open_hours: e.target.value })} />
          <input placeholder="Slot minutes" type="number" value={form.slot_minutes ?? ''} onChange={e => setForm({ ...form, slot_minutes: e.target.value ? Number(e.target.value) : undefined })} style={{ width: 100 }} />
          <input placeholder="Slots/day" type="number" value={form.slots_per_day ?? ''} onChange={e => setForm({ ...form, slots_per_day: e.target.value ? Number(e.target.value) : undefined })} style={{ width: 90 }} />
          <button className="primary" onClick={() => void addBranch()} disabled={busy !== '' || !form.name || !form.city}>
            {busy === 'add' ? 'Saving…' : 'Save'}
          </button>
        </div>
      )}
      {loading && <Loading label="Loading branches…" />}
      {!loading && (
        <>
          <table className="table">
            <thead><tr><Th>Name</Th><Th>City</Th><Th>State</Th><Th>Phone</Th><Th>Hours</Th><Th>Slot</Th></tr></thead>
            <tbody>
              {branches.map(b => (
                <tr key={b.id} onClick={() => setSel(b.id)}
                  className={sel === b.id ? 'selected' : undefined}
                  style={{ cursor: 'pointer' }}>
                  <Td>{b.name}</Td><Td>{b.city}</Td><Td>{b.state}</Td><Td>{b.phone}</Td><Td>{b.open_hours}</Td>
                  <Td>{b.slot_minutes}min × {b.slots_per_day}</Td>
                </tr>
              ))}
            </tbody>
          </table>
          {branches.length === 0 && <Empty title="No branches configured." />}
        </>
      )}

      <h3>Appointments</h3>
      <div className="toolbar">
        <select value={sel} onChange={e => setSel(e.target.value)} aria-label="Branch">
          {branches.length === 0 && <option value="">No branches</option>}
          {branches.map(b => <option key={b.id} value={b.id}>{b.name}</option>)}
        </select>
        <input type="date" value={date} onChange={e => setDate(e.target.value)} aria-label="Date" />
      </div>
      <table className="table">
        <thead><tr><Th>ID</Th><Th>Member</Th><Th>Slot</Th><Th>Purpose</Th><Th>Status</Th><Th>Actions</Th></tr></thead>
        <tbody>
          {appts.map(a => (
            <tr key={a.id}>
              <Td>{a.id}</Td><Td>{a.member_id}</Td><Td>{a.slot}</Td><Td>{a.purpose}</Td>
              <Td><Badge label={a.status} /></Td>
              <Td>
                <span className="row-actions">
                  {(a.status === 'BOOKED' || a.status === 'CONFIRMED') && (
                    <>
                      <button className="primary" disabled={busy !== ''} onClick={() => void transition(a.id, 'CHECKED_IN')}>
                        {busy === a.id ? 'Working…' : 'Check in'}
                      </button>
                      <button disabled={busy !== ''} onClick={() => void transition(a.id, 'NO_SHOW')}>No-show</button>
                      <button className="danger" disabled={busy !== ''} onClick={() => void transition(a.id, 'CANCELLED')}>Cancel</button>
                    </>
                  )}
                  {a.status === 'CHECKED_IN' && (
                    <>
                      <button className="primary" disabled={busy !== ''} onClick={() => void transition(a.id, 'DONE')}>Done</button>
                      <button className="danger" disabled={busy !== ''} onClick={() => void transition(a.id, 'CANCELLED')}>Cancel</button>
                    </>
                  )}
                </span>
              </Td>
            </tr>
          ))}
        </tbody>
      </table>
      {appts.length === 0 && <Empty title="No appointments for this branch/date." />}
    </section>
  );
}
