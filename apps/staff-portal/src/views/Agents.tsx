import { useCallback, useEffect, useState } from 'react';
import { Api } from '../api';
import { Empty, ErrMsg, Loading, humanApiErr } from '../ui';

// Agent network oversight: accreditation status, enrolment counts,
// commission leaderboard (agents engine).
export default function Agents({ api }: { api: Api }) {
  const [board, setBoard] = useState<{ agent: string; name: string; count: number }[]>([]);
  const [msg, setMsg] = useState('');
  const [loading, setLoading] = useState(true);

  const load = useCallback(() => {
    setLoading(true); setMsg('');
    api.agentsLeaderboard().then(r => {
      const rows = Object.entries(r.leaderboard ?? {}).map(([agent, count]) => ({ agent, name: r.names?.[agent] || agent, count }));
      rows.sort((a, b) => b.count - a.count);
      setBoard(rows);
    }).catch(e => setMsg(humanApiErr(e)))
      .finally(() => setLoading(false));
  }, [api]);
  useEffect(() => { load(); }, [load]);

  return (
    <section>
      <h2>Agent network</h2>
      <div className="toolbar">
        <button onClick={load} disabled={loading}>{loading ? 'Refreshing…' : 'Refresh'}</button>
      </div>
      <ErrMsg msg={msg} />
      {loading && <Loading label="Loading the leaderboard…" />}
      {!loading && board.length === 0 && !msg && (
        <Empty title="No agents yet" hint="Accredited agents appear here once they start enrolling members." />
      )}
      {!loading && board.length > 0 && (
        <table className="table">
          <thead><tr><th>#</th><th>Agent</th><th className="num">Enrolments</th></tr></thead>
          <tbody>
            {board.map((a, i) => (
              <tr key={a.agent}>
                <td>{i + 1}</td>
                <td>{a.name}</td>
                <td className="num">{a.count}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}
