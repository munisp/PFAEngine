import { useCallback, useEffect, useState } from 'react';
import { Api, naira } from '../api';
import { Badge, Empty, ErrMsg, Loading, humanApiErr, plainLabel } from '../ui';

// Compliance cockpit: regulatory filings (regfile lifecycle with late
// penalties) + employer retirement-readiness index (readiness engine).
export default function Compliance({ api }: { api: Api }) {
  const [filings, setFilings] = useState<any[]>([]);
  const [msg, setMsg] = useState('');
  const [ok, setOk] = useState('');
  const [loading, setLoading] = useState(true);
  const [pendingId, setPendingId] = useState('');
  const [readiness, setReadiness] = useState<any>(null);
  const [readinessBusy, setReadinessBusy] = useState(false);
  const [employerId, setEmployerId] = useState('');
  const [onTime, setOnTime] = useState('18');
  const [total, setTotal] = useState('20');
  const [covered, setCovered] = useState('45');
  const [employees, setEmployees] = useState('50');
  const [avgBps, setAvgBps] = useState('1800');

  const loadFilings = useCallback(() => {
    setLoading(true); setMsg('');
    api.regfileList()
      .then(r => setFilings(r.filings ?? []))
      .catch(e => setMsg(humanApiErr(e)))
      .finally(() => setLoading(false));
  }, [api]);
  useEffect(() => { loadFilings(); }, [loadFilings]);

  async function genFiling(id: string) {
    setPendingId(id); setMsg(''); setOk('');
    try {
      await api.regfileGenerate(id, '{}');
      setOk(`Filing ${id} generated.`);
      loadFilings();
    } catch (e) {
      setMsg(humanApiErr(e));
      setPendingId('');
    }
  }

  async function readinessReport() {
    setReadinessBusy(true); setMsg('');
    try {
      const r = await api.readinessReport(employerId.trim(), {
        remittances_on_time: Number(onTime),
        remittances_total: Number(total),
        employees_covered: Number(covered),
        employees_total: Number(employees),
        avg_contrib_bps: Number(avgBps),
      });
      setReadiness(r);
    } catch (e) {
      setMsg(humanApiErr(e));
    } finally {
      setReadinessBusy(false);
    }
  }

  return (
    <section>
      <h2>Compliance</h2>
      <h3>Regulatory filings</h3>
      <div className="toolbar">
        <button onClick={loadFilings} disabled={loading}>{loading ? 'Refreshing…' : 'Refresh list'}</button>
      </div>
      {ok && <p className="ok" role="status">{ok}</p>}
      <ErrMsg msg={msg} />
      {loading && <Loading label="Loading filings…" />}
      {!loading && filings.length === 0 && !msg && (
        <Empty title="No filings on record" hint="Regulatory filings appear here across their lifecycle." />
      )}
      {!loading && filings.length > 0 && (
        <table className="table">
          <thead><tr><th>ID</th><th>Kind</th><th>Period</th><th>Status</th><th className="num">Penalty</th><th></th></tr></thead>
          <tbody>
            {filings.map((f: any) => (
              <tr key={f.id} className={f.status === 'LATE' ? 'flag' : undefined}>
                <td>{f.id}</td><td>{plainLabel(f.kind)}</td><td>{f.period}</td>
                <td><Badge label={f.status} /></td>
                <td className="num">{f.penalty_kobo ? naira(f.penalty_kobo) : '—'}</td>
                <td>{f.status === 'PENDING' || f.status === 'LATE'
                  ? (
                    <button disabled={!!pendingId} onClick={() => void genFiling(f.id)}>
                      {pendingId === f.id ? 'Generating…' : 'Generate'}
                    </button>
                  )
                  : null}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}

      <h3>Employer readiness index</h3>
      <div className="toolbar">
        <input placeholder="Employer ID" value={employerId} onChange={e => setEmployerId(e.target.value)} />
        <label className="muted" style={{ fontSize: 12 }}>Months paid on time <input placeholder="Months paid on time" aria-label="Months paid on time" value={onTime} onChange={e => setOnTime(e.target.value)} style={{ width: 80 }} inputMode="numeric" /></label>
        <label className="muted" style={{ fontSize: 12 }}>Months due <input placeholder="Months due" aria-label="Months due" value={total} onChange={e => setTotal(e.target.value)} style={{ width: 70 }} inputMode="numeric" /></label>
        <label className="muted" style={{ fontSize: 12 }}>Staff with cover <input placeholder="Staff with cover" aria-label="Staff with cover" value={covered} onChange={e => setCovered(e.target.value)} style={{ width: 80 }} inputMode="numeric" /></label>
        <label className="muted" style={{ fontSize: 12 }}>All staff <input placeholder="All staff" aria-label="All staff" value={employees} onChange={e => setEmployees(e.target.value)} style={{ width: 90 }} inputMode="numeric" /></label>
        <label className="muted" style={{ fontSize: 12 }}>Average contribution rate <input placeholder="Average contribution rate" aria-label="Average contribution rate" value={avgBps} onChange={e => setAvgBps(e.target.value)} style={{ width: 80 }} inputMode="numeric" /></label>
        <button className="primary" disabled={readinessBusy || !employerId.trim()} onClick={() => void readinessReport()}>
          {readinessBusy ? 'Working it out…' : 'Show readiness'}
        </button>
      </div>
      {readiness && (
        <p>Index: <strong>{readiness.index}</strong>/100 — grade <strong>{readiness.grade}</strong>{' '}
          <span className="muted">(timeliness {readiness.timeliness}, coverage {readiness.coverage}, adequacy {readiness.adequacy})</span>
        </p>
      )}
    </section>
  );
}
