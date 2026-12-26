import { useCallback, useEffect, useState } from 'react';
import { Api, naira } from '../api';
import type { FundPerf, NavPoint } from '../api';
import { Empty, ErrMsg, Loading, Td, Th, humanApiErr } from '../ui';

// Fund NAV & performance — daily NAV publication (₦ naira in → kobo out),
// performance summary across funds, and a NAV series sparkline per fund.
const FUNDS: { id: string; name: string }[] = [
  { id: 'FUND_I', name: 'Fund I — Retiree' },
  { id: 'FUND_II', name: 'Fund II — Conservative' },
  { id: 'FUND_III', name: 'Fund III — Balanced' },
  { id: 'FUND_IV', name: 'Fund IV — Growth' },
  { id: 'FUND_V', name: 'Fund V — Micro Pension' },
  { id: 'FUND_VI', name: 'Fund VI — Non-Interest' },
];

export default function Funds({ api }: { api: Api }) {
  const [perf, setPerf] = useState<Record<string, FundPerf>>({});
  const [pubFund, setPubFund] = useState('FUND_II');
  const [pubDate, setPubDate] = useState(new Date().toISOString().slice(0, 10));
  const [pubPrice, setPubPrice] = useState('');
  const [seriesFund, setSeriesFund] = useState('FUND_II');
  const [series, setSeries] = useState<NavPoint[]>([]);
  const [err, setErr] = useState('');
  const [toast, setToast] = useState('');
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);

  const loadPerf = useCallback(async () => {
    try { setPerf((await api.fundPerformance()).performance); setErr(''); }
    catch (e) { setErr(humanApiErr(e)); }
    finally { setLoading(false); }
  }, [api]);

  useEffect(() => { void loadPerf(); }, [loadPerf]);

  useEffect(() => {
    api.fundSeries(seriesFund).then(r => setSeries(r.series)).catch(e => { setSeries([]); setErr(humanApiErr(e)); });
  }, [api, seriesFund]);

  // NAV publication is a money-write: the button shows its pending state
  // and disables until the publish lands — no double-publish by double-click.
  const publish = async () => {
    const nairaValue = Number(pubPrice);
    if (!pubDate || !Number.isFinite(nairaValue) || nairaValue <= 0) { setErr('Enter a valid date and positive price.'); return; }
    const kobo = Math.round(nairaValue * 100); // money must be integers
    setBusy(true);
    try {
      await api.fundNavPublish(pubFund, pubDate, kobo);
      setToast(`Published NAV for ${pubFund} on ${pubDate}: ${naira(kobo)}`);
      setPubPrice('');
      setErr('');
      api.fundSeries(seriesFund).then(r => setSeries(r.series)).catch(() => {});
    } catch (e) { setErr(humanApiErr(e)); }
    finally { setBusy(false); }
  };

  return (
    <section>
      <h2>Fund NAV &amp; performance</h2>
      <ErrMsg msg={err} />
      {toast && <p className="ok" role="status">{toast}</p>}

      <h3>Publish NAV</h3>
      <div className="toolbar">
        <select value={pubFund} onChange={e => setPubFund(e.target.value)} aria-label="Fund">
          {FUNDS.map(f => <option key={f.id} value={f.id}>{f.name}</option>)}
        </select>
        <input type="date" value={pubDate} onChange={e => setPubDate(e.target.value)} aria-label="NAV date" />
        <input placeholder="Price (₦)" value={pubPrice} onChange={e => setPubPrice(e.target.value)} inputMode="decimal" />
        <button className="primary" onClick={() => void publish()} disabled={busy || !pubPrice}>
          {busy ? 'Publishing…' : 'Publish'}
        </button>
      </div>

      <h3>Performance</h3>
      {loading ? <Loading rows={6} label="Loading performance…" /> : (
        <table className="table">
          <thead><tr>
            <Th>Fund</Th><Th num>NAV</Th><Th>As of</Th><Th num>MTD</Th><Th num>QTD</Th><Th num>YTD</Th><Th num>1Y</Th><Th num>Since inception</Th>
          </tr></thead>
          <tbody>
            {FUNDS.map(f => {
              const p = perf[f.id];
              return (
                <tr key={f.id}>
                  <Td>{f.name}</Td>
                  <Td num>{p?.nav_kobo != null ? naira(p.nav_kobo) : '—'}</Td>
                  <Td>{p?.as_of ? new Date(p.as_of).toLocaleDateString() : '—'}</Td>
                  <Td num>{pct(p?.mtd_bps)}</Td><Td num>{pct(p?.qtd_bps)}</Td><Td num>{pct(p?.ytd_bps)}</Td>
                  <Td num>{pct(p?.one_year_bps)}</Td><Td num>{pct(p?.inception_bps)}</Td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}

      <h3>NAV series</h3>
      <div className="toolbar">
        <select value={seriesFund} onChange={e => setSeriesFund(e.target.value)} aria-label="Series fund">
          {FUNDS.map(f => <option key={f.id} value={f.id}>{f.name}</option>)}
        </select>
      </div>
      {series.length > 0 ? <Sparkline points={series} /> : <Empty title="No NAV series available." />}
      {series.length > 0 && (
        <table className="table" style={{ maxWidth: 420 }}>
          <thead><tr><Th>Date</Th><Th num>NAV</Th></tr></thead>
          <tbody>
            {series.slice(-12).map(p => (
              <tr key={p.date}>
                <Td>{p.date}</Td><Td num>{naira(p.price_kobo)}</Td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}

const pct = (bps?: number) => bps == null ? '—' : `${(bps / 100).toFixed(2)}%`;

// Simple inline SVG sparkline (no chart library): min/max scaled polyline.
function Sparkline({ points }: { points: NavPoint[] }) {
  const W = 640, H = 120, PAD = 8;
  const prices = points.map(p => p.price_kobo);
  const min = Math.min(...prices), max = Math.max(...prices);
  const span = max - min || 1;
  const step = points.length > 1 ? (W - 2 * PAD) / (points.length - 1) : 0;
  const coords = points.map((p, i) => {
    const x = PAD + i * step;
    const y = H - PAD - ((p.price_kobo - min) / span) * (H - 2 * PAD);
    return `${x.toFixed(1)},${y.toFixed(1)}`;
  }).join(' ');
  return (
    <svg width={W} height={H} style={{ border: '1px solid var(--border)', borderRadius: 8, background: 'var(--sand-50)' }}
      role="img" aria-label="NAV sparkline">
      <polyline points={coords} fill="none" stroke="var(--accent)" strokeWidth={2} />
      <text x={PAD} y={14} fontSize={10} fill="var(--muted)">high {naira(max)}</text>
      <text x={PAD} y={H - 4} fontSize={10} fill="var(--muted)">low {naira(min)}</text>
    </svg>
  );
}
