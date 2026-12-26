import { useCallback, useEffect, useState } from 'react';
import { Api, naira } from '../api';
import type { ReconException } from '../api';
import { Empty, ErrMsg, Loading, humanApiErr } from '../ui';

// Reconciliation exception queue with aging buckets (FR-303, §4).
export default function ReconQueue({ api }: { api: Api }) {
  const [data, setData] = useState<{ exceptions: ReconException[]; aged_buckets: Record<string, number> }>();
  const [msg, setMsg] = useState('');
  const [loading, setLoading] = useState(true);
  const [pendingId, setPendingId] = useState('');

  const load = useCallback(() => {
    setLoading(true);
    api.exceptions()
      .then(setData)
      .catch(e => setMsg(humanApiErr(e)))
      .finally(() => setLoading(false));
  }, [api]);
  useEffect(() => { load(); }, [load]);

  async function resolve(id: string, resolution: string) {
    setPendingId(id); setMsg('');
    try {
      await api.resolveException(id, resolution, 'ops-staff');
      load();
    } catch (e) {
      setMsg(humanApiErr(e));
      setPendingId('');
    }
  }

  return (
    <section>
      <h2>Exceptions ({data?.exceptions?.length ?? 0})</h2>
      <p className="muted">
        Aging: {data ? Object.entries(data.aged_buckets).map(([k, v]) => `${k}d: ${v}`).join(' · ') : '…'}
      </p>
      <ErrMsg msg={msg} />
      {loading && <Loading label="Loading exceptions…" />}
      {!loading && data && data.exceptions.length === 0 && (
        <Empty title="No open exceptions" hint="Recon breaks will appear here as they are raised." />
      )}
      {!loading && data && data.exceptions.length > 0 && (
        <table className="table">
          <thead><tr><th>PIN</th><th>Reason</th><th className="num">Expected</th><th className="num">Received</th><th>Resolve</th></tr></thead>
          <tbody>
            {data.exceptions.map(e => (
              <tr key={e.id}>
                <td>{e.rsa_pin}</td><td>{e.reason}</td>
                <td className="num">{naira(e.expected_kobo)}</td><td className="num">{naira(e.received_kobo)}</td>
                <td>
                  <span className="row-actions">
                    <button disabled={!!pendingId} onClick={() => void resolve(e.id, 'RECLASSIFY')}>
                      {pendingId === e.id ? 'Working…' : 'Reclassify'}
                    </button>
                    <button disabled={!!pendingId} onClick={() => void resolve(e.id, 'REFUND')}>
                      {pendingId === e.id ? 'Working…' : 'Refund'}
                    </button>
                  </span>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}
