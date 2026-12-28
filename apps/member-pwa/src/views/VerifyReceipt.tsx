import { useEffect, useState } from 'react'
import { formatNaira } from '../api'
import type { Api } from '../api'
import type { Session } from '../session'
import type { Locale } from '../i18n'
import { t } from '../i18n'
import { ErrorState } from '../ui'

interface Props { api: Api; session: Session; locale: Locale }

// PROOF OF PENSION (Wave 33): member-verifiable receipts. Every posted
// contribution mints a SHA-256 hash-chained receipt; the member can paste
// an entry ID + receipt hash here to re-verify it against the chain, copy
// their own receipt hashes (to recompute independently — the recipe is
// public), and read a plain-language monthly allocation breakdown.

export interface ProofReceipt {
  id: number
  tenant_id: string
  entry_id: string
  reference: string
  amount_kobo: number
  currency: string
  posted_at: string
  receipt_hash: string
  prev_hash: string
  created_at: string
}

export interface Verification {
  entry_id: string
  status: 'VALID' | 'INVALID'
  valid: boolean
  position: number
  computed_hash: string
  receipt?: ProofReceipt
}

interface ReceiptsResponse {
  member_id: string
  receipts: ProofReceipt[] | null
  chain: { tenant_id: string; length: number; valid: boolean; head_hash: string }
}

export interface AllocationLine {
  entry_id: string
  posted_at: string
  description: string
  amount_kobo: number
  source: 'recorded' | 'derived'
}

export interface AllocationReport {
  rsa_account_id: string
  month: string
  lines: AllocationLine[] | null
  total_in_kobo: number
  total_out_kobo: number
  net_kobo: number
  entries: number
}

function currentMonth(): string {
  return new Date().toISOString().slice(0, 7) // YYYY-MM (UTC)
}

export default function VerifyReceipt({ api, session, locale }: Props) {
  const [entryId, setEntryId] = useState('')
  const [hash, setHash] = useState('')
  const [result, setResult] = useState<Verification | null>(null)
  const [verifyErr, setVerifyErr] = useState('')
  const [busy, setBusy] = useState(false)

  const [receipts, setReceipts] = useState<ProofReceipt[]>([])
  const [chainOk, setChainOk] = useState<boolean | null>(null)
  const [listErr, setListErr] = useState('')
  const [copied, setCopied] = useState('')

  const [month, setMonth] = useState(currentMonth())
  const [alloc, setAlloc] = useState<AllocationReport | null>(null)
  const [allocErr, setAllocErr] = useState('')

  useEffect(() => {
    let cancelled = false
    setListErr('')
    api.req<ReceiptsResponse>('GET', `/api/v1/proof/receipts?member_id=${encodeURIComponent(session.memberId)}`)
      .then(({ data }) => {
        if (cancelled) return
        setReceipts(data.receipts ?? [])
        setChainOk(data.chain?.valid ?? null)
      })
      .catch(() => { if (!cancelled) setListErr(t(locale, 'proof.error')) })
    return () => { cancelled = true }
  }, [api, session.memberId, locale])

  async function verify(): Promise<void> {
    setBusy(true); setVerifyErr(''); setResult(null)
    try {
      const { data } = await api.req<Verification>('POST', '/api/v1/proof/verify', {
        entry_id: entryId.trim(),
        receipt_hash: hash.trim(),
      })
      setResult(data)
    } catch (e) {
      const msg = e instanceof Error && /404/.test(e.message)
        ? t(locale, 'proof.verify.not_found')
        : t(locale, 'proof.error')
      setVerifyErr(msg)
    } finally { setBusy(false) }
  }

  async function copyHash(r: ProofReceipt): Promise<void> {
    try {
      await navigator.clipboard.writeText(r.receipt_hash)
      setCopied(r.entry_id)
      setTimeout(() => setCopied(''), 2000)
    } catch {
      // clipboard unavailable (insecure context) — the hash is selectable
    }
  }

  async function loadAllocation(): Promise<void> {
    setAllocErr(''); setAlloc(null)
    try {
      const { data } = await api.req<AllocationReport>(
        'GET',
        `/api/v1/proof/allocation?member_id=${encodeURIComponent(session.memberId)}&month=${encodeURIComponent(month)}`,
      )
      setAlloc(data)
    } catch {
      setAllocErr(t(locale, 'proof.error'))
    }
  }

  return (
    <main className="view">
      <h2 className="page-title">{t(locale, 'proof.title')}</h2>

      <section className="card" aria-label={t(locale, 'proof.verify.title')}>
        <h3>{t(locale, 'proof.verify.title')}</h3>
        <label>
          {t(locale, 'proof.verify.entry_id')}
          <input
            value={entryId}
            onChange={(e) => setEntryId(e.target.value)}
            placeholder="le-123"
          />
        </label>
        <label>
          {t(locale, 'proof.verify.hash')}
          <input
            value={hash}
            onChange={(e) => setHash(e.target.value)}
            placeholder="4938e516…"
          />
        </label>
        <button
          type="button"
          className="cta"
          disabled={busy || !entryId.trim() || !hash.trim()}
          onClick={() => { void verify() }}
        >
          {t(locale, 'proof.verify.cta')}
        </button>
        {verifyErr && <p role="alert">{verifyErr}</p>}
        {result && (
          <div className={result.valid ? 'card proof-valid' : 'card proof-invalid'}
               role="status" aria-live="polite">
            <strong>{result.valid
              ? t(locale, 'proof.verify.valid')
              : t(locale, 'proof.verify.invalid')}</strong>
            <p>{result.status}</p>
            {result.receipt && (
              <dl>
                <dt>{t(locale, 'proof.verify.amount')}</dt>
                <dd>{formatNaira(result.receipt.amount_kobo)}</dd>
                <dt>{t(locale, 'proof.verify.posted')}</dt>
                <dd>{new Date(result.receipt.posted_at).toLocaleString()}</dd>
                <dt>{t(locale, 'proof.verify.reference')}</dt>
                <dd>{result.receipt.reference}</dd>
                <dt>{t(locale, 'proof.verify.position')}</dt>
                <dd>{result.position}</dd>
              </dl>
            )}
          </div>
        )}
      </section>

      <section className="card" aria-label={t(locale, 'proof.receipts.title')}>
        <h3>{t(locale, 'proof.receipts.title')}</h3>
        {chainOk !== null && (
          <p role="note">{chainOk
            ? t(locale, 'proof.receipts.chain_ok')
            : t(locale, 'proof.receipts.chain_bad')}</p>
        )}
        {listErr
          ? <ErrorState locale={locale} body={listErr} onRetry={() => setReceipts([])} />
          : receipts.length === 0
            ? <p>{t(locale, 'proof.receipts.empty')}</p>
            : (
              <ul className="receipt-list">
                {receipts.map((r) => (
                  <li key={r.entry_id}>
                    <div><strong>{formatNaira(r.amount_kobo)}</strong> — {r.reference}</div>
                    <div>
                      <small>{r.entry_id} · {new Date(r.posted_at).toLocaleDateString()}</small>
                    </div>
                    <div>
                      <code className="receipt-hash">{r.receipt_hash}</code>
                    </div>
                    <button type="button" onClick={() => { void copyHash(r) }}>
                      {copied === r.entry_id
                        ? t(locale, 'proof.receipts.copied')
                        : t(locale, 'proof.receipts.copy')}
                    </button>
                  </li>
                ))}
              </ul>
            )}
      </section>

      <section className="card" aria-label={t(locale, 'proof.alloc.title')}>
        <h3>{t(locale, 'proof.alloc.title')}</h3>
        <label>
          {t(locale, 'proof.alloc.month')}
          <input
            type="month"
            value={month}
            onChange={(e) => setMonth(e.target.value)}
          />
        </label>
        <button type="button" onClick={() => { void loadAllocation() }}>
          {t(locale, 'proof.alloc.load')}
        </button>
        {allocErr && <p role="alert">{allocErr}</p>}
        {alloc && (
          <div>
            {(alloc.lines ?? []).length === 0
              ? <p>{t(locale, 'proof.alloc.empty')}</p>
              : (
                <ul className="alloc-lines">
                  {(alloc.lines ?? []).map((ln, i) => (
                    <li key={`${ln.entry_id}-${i}`}>
                      <span>{ln.description}</span>
                      <span>{formatNaira(ln.amount_kobo)}</span>
                    </li>
                  ))}
                </ul>
              )}
            <dl className="alloc-totals">
              <dt>{t(locale, 'proof.alloc.in')}</dt>
              <dd>{formatNaira(alloc.total_in_kobo)}</dd>
              <dt>{t(locale, 'proof.alloc.out')}</dt>
              <dd>{formatNaira(alloc.total_out_kobo)}</dd>
              <dt>{t(locale, 'proof.alloc.net')}</dt>
              <dd>{formatNaira(alloc.net_kobo)}</dd>
            </dl>
          </div>
        )}
      </section>
    </main>
  )
}
