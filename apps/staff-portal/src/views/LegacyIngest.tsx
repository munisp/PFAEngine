import { useState } from 'react';
import type { Api } from '../api';
import { ErrMsg, humanApiErr } from '../ui';

type Format = 'application/json' | 'application/x-ndjson' | 'text/csv';

interface IngestResult {
  tenant: string;
  applied: number;
  duplicates: number;
}

// LegacyIngest: staff ops tool for batch-ingesting legacy AES/CPFA/ABS
// entitlements and pre-2004 NSITF credits into the G10 consolidated
// retirement view (Wave 10 Track C; POST /api/v1/ops/legacy-ingest).
// Batches are all-or-nothing and idempotent per tenant by source_ref —
// a replay is a duplicate no-op, never a double-credit.
export default function LegacyIngest({ api }: { api: Api }) {
  const [format, setFormat] = useState<Format>('application/x-ndjson');
  const [payload, setPayload] = useState('');
  const [result, setResult] = useState<IngestResult>();
  const [msg, setMsg] = useState('');
  const [busy, setBusy] = useState(false);

  // The button disables and shows its pending state while ingesting —
  // a replay is idempotent server-side, but the operator should never be
  // able to fire two concurrent batches by double-clicking.
  async function submit() {
    setBusy(true); setMsg(''); setResult(undefined);
    try {
      setResult(await api.legacyIngest(payload, format));
    } catch (e) {
      setMsg(humanApiErr(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <section>
      <h2>Bring in old pension records</h2>
      <p className="muted">
        Paste a batch of legacy rows (source_ref is the idempotency anchor per tenant).
        Row kinds: <code>entitlement</code> (scheme AES|CPFA|ABS) and{' '}
        <code>nsitf_credit</code> (period_end YYYY-MM-DD). Amounts are integer kobo.
        Invalid rows reject the whole batch — nothing is applied until the batch is clean.
      </p>
      <div className="toolbar">
        <label>
          Format:{' '}
          <select value={format} onChange={e => setFormat(e.target.value as Format)}>
            <option value="application/x-ndjson">JSONL (one row object per line)</option>
            <option value="text/csv">CSV (header: source_ref,member_id,kind,scheme,amount_kobo,note,period_end)</option>
            <option value="application/json">JSON envelope ({'{"rows":[...]}'})</option>
          </select>
        </label>
      </div>
      <textarea
        value={payload}
        onChange={e => setPayload(e.target.value)}
        rows={12}
        aria-label="Legacy batch payload"
        placeholder={'{"source_ref":"AES-2024-0001","member_id":"prs-1","kind":"entitlement","scheme":"AES","amount_kobo":25000000,"note":"AES balance confirmed by custodian 2024-12"}'}
      />
      <p>
        <button className="primary" disabled={busy || !payload.trim()} onClick={() => void submit()}>
          {busy ? 'Ingesting…' : 'Ingest batch'}
        </button>
      </p>
      {result && (
        <p className="ok" role="status">
          Applied {result.applied} row(s); {result.duplicates} duplicate(s) skipped (tenant {result.tenant}).
        </p>
      )}
      <ErrMsg msg={msg} />
    </section>
  );
}
