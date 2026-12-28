import { useState } from 'react';
import { Api } from '../api';
import { ErrMsg, humanApiErr, parseApiErr } from '../ui';

// PenCom inspection export under dual control (SC-02, §6.3).
export default function AuditExport({ api }: { api: Api }) {
  const [a1, setA1] = useState('');
  const [a2, setA2] = useState('');
  const [msg, setMsg] = useState('');
  const [ok, setOk] = useState('');
  const [busy, setBusy] = useState(false);

  async function doExport() {
    setBusy(true); setMsg(''); setOk('');
    try {
      const r = await api.auditExport(a1.trim(), a2.trim());
      setOk(`Exported ${r.count} recorded actions for the PenCom inspection.`);
    } catch (e) {
      const err = parseApiErr(e);
      setMsg(/dual|approver|distinct/i.test(err.detail)
        ? `Dual control: ${err.detail} — the two approvers must be different officers.`
        : humanApiErr(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <section>
      <h2>Audit export (dual control)</h2>
      <p className="muted">
        Export the tamper-proof record of every action for a PenCom inspection. Two different officers must
        approve the export — the button stays pending until the export lands, so it cannot be
        requested twice.
      </p>
      <div className="toolbar">
        <input placeholder="Approver 1" value={a1} onChange={e => setA1(e.target.value)} />
        <input placeholder="Approver 2" value={a2} onChange={e => setA2(e.target.value)} />
        <button className="primary" disabled={busy || !a1.trim() || !a2.trim()} onClick={() => void doExport()}>
          {busy ? 'Exporting…' : 'Export for PenCom'}
        </button>
      </div>
      {ok && <p className="ok" role="status">{ok}</p>}
      <ErrMsg msg={msg} />
    </section>
  );
}
