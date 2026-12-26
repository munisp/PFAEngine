import { useState } from 'react'
import type { Api, ClaimsPack } from '../api'
import type { Session } from '../session'
import type { Locale } from '../i18n'
import { t } from '../i18n'
import { Celebrate, haptic } from '../ui'

interface Props { api: Api; session: Session; locale: Locale }

// Claims: fast-track retirement claim pack — checklist progress to
// straight-through processing (score 100).
export default function Claims({ api, session, locale }: Props) {
  const [pack, setPack] = useState<ClaimsPack | null>(null)
  const [err, setErr] = useState('')
  const [busy, setBusy] = useState(false)

  async function open(): Promise<void> {
    setBusy(true); setErr('')
    try {
      const r = await api.claimsOpen(session.memberId)
      setPack(r.data)
      if (r.data.stp) haptic([10, 40, 10])
    } catch {
      setErr(t(locale, 'state.error.body'))
    } finally { setBusy(false) }
  }

  async function complete(item: string): Promise<void> {
    setBusy(true); setErr('')
    try {
      const r = await api.claimsComplete(session.memberId, item)
      setPack(r.data)
      haptic(r.data.stp ? [10, 40, 10] : 10)
    } catch {
      setErr(t(locale, 'state.error.body'))
    } finally { setBusy(false) }
  }

  return (
    <main className="view">
      <h2 className="page-title">{t(locale, 'claims.title')}</h2>
      {!pack ? (
        <section className="card">
          <p>{t(locale, 'claims.blurb')}</p>
          <button type="button" className="primary" disabled={busy} onClick={() => { haptic(); void open() }}>
            {busy ? t(locale, 'common.loading') : t(locale, 'claims.open_cta')}
          </button>
        </section>
      ) : (
        <section className="card" aria-busy={busy}>
          {pack.stp && (
            <Celebrate>
              <span className="celebrate-badge">✓ {t(locale, 'claims.celebrate')}</span>
            </Celebrate>
          )}
          <p><strong>{t(locale, 'claims.score')}: {pack.score}/100</strong></p>
          <div
            className="progress"
            role="progressbar"
            aria-valuenow={pack.score}
            aria-valuemin={0}
            aria-valuemax={100}
            aria-label={t(locale, 'claims.score')}
          >
            <div style={{ width: `${pack.score}%` }} />
          </div>
          <ul>
            {pack.items.map((it) => (
              <li key={it.label} className="row">
                <input
                  type="checkbox"
                  checked={it.done}
                  disabled={it.done || busy}
                  aria-label={it.label}
                  onChange={() => void complete(it.label)}
                />
                <span className={it.done ? 'done' : ''}>{it.label}</span>
              </li>
            ))}
          </ul>
          {pack.stp
            ? <p className="ok">{t(locale, 'claims.stp')}</p>
            : pack.missing.length > 0 && <p className="warn">{t(locale, 'claims.missing')}: {pack.missing.join(', ')}</p>}
        </section>
      )}
      {err && <p className="error" role="alert">{err}</p>}
    </main>
  )
}
