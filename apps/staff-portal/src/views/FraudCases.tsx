import { useCallback, useEffect, useState } from 'react';
import { Api } from '../api';
import { Empty, ErrMsg, Loading, humanApiErr, plainLabel } from '../ui';

// Fraud case workbench: ML + rules flagged transactions queue for
// investigators (fraud engine, internal/fraud; served by member-svc).
export default function FraudCases({ api }: { api: Api }) {
  const [cases, setCases] = useState<any[]>([]);
  const [msg, setMsg] = useState('');
  const [ok, setOk] = useState('');
  const [loading, setLoading] = useState(true);
  const [pendingId, setPendingId] = useState('');

  const load = useCallback(() => {
    setLoading(true); setMsg('');
    api.fraudCases(true)
      .then(r => setCases([...(r.cases ?? [])].sort((a, b) => b.id.localeCompare(a.id))))
      .catch(e => setMsg(humanApiErr(e)))
      .finally(() => setLoading(false));
  }, [api]);
  useEffect(() => { load(); }, [load]);

  async function resolve(id: string, status: 'CONFIRMED_FRAUD' | 'CLEARED') {
    setPendingId(id); setMsg(''); setOk('');
    try {
      await api.fraudResolve(id, status);
      setOk(`Case ${id} marked: ${plainLabel(status).toLowerCase()}.`);
      load();
    } catch (e) {
      setMsg(humanApiErr(e));
      setPendingId('');
    }
  }

  return (
    <section>
      <h2>Fraud cases</h2>
      <div className="toolbar">
        <button onClick={load} disabled={loading}>{loading ? 'Refreshing…' : 'Refresh'}</button>
      </div>
      {ok && <p className="ok" role="status">{ok}</p>}
      <ErrMsg msg={msg} />
      {loading && <Loading label="Loading fraud cases…" />}
      {!loading && cases.length === 0 && !msg && (
        <Empty title="No open cases" hint="Transactions the checks stop appear here for review." />
      )}
      {!loading && cases.length > 0 && (
        <table className="table">
          <thead><tr><th>Case</th><th>Member account</th><th className="num">Risk score</th><th>Why it was stopped</th><th>Resolve</th></tr></thead>
          <tbody>
            {cases.map((c: any) => (
              <tr key={c.id}>
                <td>{c.id}</td>
                <td>{c.member_id}</td>
                <td className="num"><strong>{c.score}</strong></td>
                <td>{(c.signals ?? []).map(plainLabel).join(' · ')}</td>
                <td>
                  <span className="row-actions">
                    <button className="danger" disabled={!!pendingId} onClick={() => void resolve(c.id, 'CONFIRMED_FRAUD')}>
                      {pendingId === c.id ? 'Working…' : 'Confirm fraud'}
                    </button>
                    <button disabled={!!pendingId} onClick={() => void resolve(c.id, 'CLEARED')}>
                      {pendingId === c.id ? 'Working…' : 'Clear'}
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
