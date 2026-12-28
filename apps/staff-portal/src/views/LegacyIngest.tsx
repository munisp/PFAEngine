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
        Bring in balances from the old schemes (AES, CPFA, ABS) and pension credits from before 2004,
        so each member sees everything they are owed in one place. Paste the file exported from the old
        system. If any record has a problem, nothing is added until the whole file is right, and a
        record that was already brought in is skipped, so nobody is credited twice.
      </p>
      <div className="toolbar">
        <label>
          File type:{' '}
          <select value={format} onChange={e => setFormat(e.target.value as Format)}>
            <option value="text/csv">Spreadsheet export (CSV)</option>
            <option value="application/x-ndjson">One record per line</option>
            <option value="application/json">Single file of records</option>
          </select>
        </label>
      </div>
      <textarea
        value={payload}
        onChange={e => setPayload(e.target.value)}
        rows={12}
        aria-label="Records from the old system"
        placeholder="Paste the records exported from the old system here"
      />
      <p>
        <button className="primary" disabled={busy || !payload.trim()} onClick={() => void submit()}>
          {busy ? 'Adding…' : 'Add these records'}
        </button>
      </p>
      {result && (
        <p className="ok" role="status">
          Added {result.applied} record(s); {result.duplicates} already brought in, skipped.
        </p>
      )}
      <ErrMsg msg={msg} />
    </section>
  );
}
