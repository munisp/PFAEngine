import { useEffect, useState } from 'react'
import type { Api, TransferTracking } from '../api'
import type { Session } from '../session'
import type { Locale } from '../i18n'
import { t } from '../i18n'

interface Props { api: Api; session: Session; locale: Locale }

const cacheKey = (memberId: string) => `pfa.transfer.${memberId}`;

// Transfers: milestone timeline for an RSA transfer (GET /transfers/{id}/
// tracking) with the current quarter and an ETD countdown. The last
// looked-up transfer id is remembered so returning members land straight
// on their timeline.
export default function Transfers({ api, session, locale }: Props) {
  const [transferId, setTransferId] = useState(
    () => localStorage.getItem(cacheKey(session.memberId)) ?? '',
  )
  const [tracking, setTracking] = useState<TransferTracking | null>(null)
  const [err, setErr] = useState('')
  const [busy, setBusy] = useState(false)

  async function load(id: string): Promise<void> {
    if (!id) return
    setBusy(true); setErr('')
    try {
      const r = await api.transferTracking(id)
      setTracking(r.data)
      localStorage.setItem(cacheKey(session.memberId), id)
    } catch {
      setErr(t(locale, 'transfers.not_found'))
      setTracking(null)
    } finally { setBusy(false) }
  }

  // Auto-load the remembered transfer on mount.
  useEffect(() => {
    if (transferId) void load(transferId)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const daysToEtd = tracking?.etd
    ? Math.ceil((new Date(tracking.etd).getTime() - Date.now()) / 86_400_000)
    : null

  return (
    <main className="view">
      <h2>{t(locale, 'transfers.title')}</h2>

      <section className="card">
        <label>
          {t(locale, 'transfers.id_label')}
          <input
            value={transferId}
            onChange={(e) => setTransferId(e.target.value)}
            placeholder="tr-…"
          />
        </label>
        <button type="button" className="primary" disabled={busy || !transferId} onClick={() => void load(transferId)}>
          {busy ? t(locale, 'common.loading') : t(locale, 'transfers.track_cta')}
        </button>
        {err && <p className="banner">{err}</p>}
      </section>

      {tracking && (
        <section className="card" aria-live="polite">
          <span className="badge">{tracking.status}</span>
          <p>
            <strong>{t(locale, 'transfers.quarter')}:</strong> {tracking.quarter}
          </p>
          {daysToEtd !== null && (
            <p className={daysToEtd >= 0 ? 'muted' : 'banner ok'}>
              {daysToEtd >= 0
                ? `${t(locale, 'transfers.etd')}: ${new Date(tracking.etd).toLocaleDateString()} · ${t(locale, 'transfers.days_left')} ${daysToEtd}`
                : t(locale, 'transfers.etd_passed')}
            </p>
          )}
          <ol className="timeline">
            {(tracking.milestones ?? []).map((m, i) => {
              // Go zero-time ("0001-01-01…") and empty both mean pending.
              const done = Boolean(m.at) && !m.at.startsWith('0001')
              return (
                <li key={`${m.at}-${i}`} className={done ? 'done' : 'pending'}>
                  <span className="dot" aria-hidden="true" />
                  <div>
                    <strong>{m.status}</strong>
                    <p className="muted">
                      {done ? new Date(m.at).toLocaleString() : t(locale, 'transfers.pending')}
                      {m.note ? ` · ${m.note}` : ''}
                    </p>
                  </div>
                </li>
              )
            })}
          </ol>
        </section>
      )}
    </main>
  )
}
