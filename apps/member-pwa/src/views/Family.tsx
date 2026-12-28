import { useEffect, useState } from 'react'
import type { Api, Beneficiary, Nomination } from '../api'
import type { Session } from '../session'
import type { Locale } from '../i18n'
import { t } from '../i18n'
import { SkeletonLines, haptic } from '../ui'

interface Props { api: Api; session: Session; locale: Locale }

const empty: Beneficiary = { name: '', relationship: '', phone: '', share_bps: 10000 }

// isStale flags nominations due for re-confirmation. The API exposes
// next_reconfirm_due (G13 reconfirmation cycle, ~12 months) but no
// updated_at timestamp, so staleness is derived from the due date being
// in the past — documented limitation, not a contract change.
export function isStale(n: Nomination): boolean {
  if (n.superseded) return false
  const due = Date.parse(n.next_reconfirm_due)
  return !Number.isNaN(due) && due < Date.now()
}

// Family: versioned next-of-kin nominations (WORM history; shares must total 100%).
export default function Family({ api, session, locale }: Props) {
  const [nomination, setNomination] = useState<Nomination | null>(null)
  const [rows, setRows] = useState<Beneficiary[]>([{ ...empty }])
  const [err, setErr] = useState('')
  const [ok, setOk] = useState('')
  const [busy, setBusy] = useState(false)
  const [loading, setLoading] = useState(true)

  useEffect(() => {
    api.successionGet(session.memberId)
      .then((r) => setNomination(r.data))
      .catch(() => {})
      .finally(() => setLoading(false))
  }, [api, session.memberId])

  const total = rows.reduce((s, r) => s + (r.share_bps || 0), 0)

  function setRow(i: number, patch: Partial<Beneficiary>): void {
    setRows(rows.map((r, j) => (j === i ? { ...r, ...patch } : r)))
  }

  async function save(): Promise<void> {
    setBusy(true); setErr(''); setOk('')
    try {
      const r = await api.successionNominate({ member_id: session.memberId, beneficiaries: rows })
      setNomination(r.data)
      setOk(t(locale, 'family.saved'))
      haptic([10, 40, 10])
    } catch {
      setErr(t(locale, 'state.error.body'))
    } finally { setBusy(false) }
  }

  return (
    <main className="view" aria-busy={loading}>
      <h2 className="page-title">{t(locale, 'family.title')}</h2>
      {loading && (
        <section className="card" aria-hidden="true">
          <SkeletonLines lines={3} />
        </section>
      )}
      {nomination && isStale(nomination) && (
        <p className="banner" role="alert">{t(locale, 'family.stale_nudge')}</p>
      )}
      {nomination && (
        <section className="card">
          <h3>{t(locale, 'family.current')} (v{nomination.version})</h3>
          <ul>
            {nomination.beneficiaries.map((b) => (
              <li key={b.name}>{b.name} ({b.relationship}) — {b.share_bps / 100}%</li>
            ))}
          </ul>
          <p className="muted">{t(locale, 'family.reconfirm')}: {new Date(nomination.next_reconfirm_due).toLocaleDateString()}</p>
        </section>
      )}
      <section className="card">
        <h3>{t(locale, 'family.new')}</h3>
        {rows.map((r, i) => (
          <fieldset key={i} className="nominee-row">
            {rows.length > 1 && <legend className="nominee-legend">{t(locale, 'family.new')} {i + 1}</legend>}
            <label>{t(locale, 'nominee.full_name')}
              <input value={r.name} autoComplete="off"
                onChange={(e) => setRow(i, { name: e.target.value })} />
            </label>
            <label>{t(locale, 'nominee.relationship')}
              <input value={r.relationship}
                onChange={(e) => setRow(i, { relationship: e.target.value })} />
            </label>
            <label>{t(locale, 'nominee.phone')}
              <input value={r.phone} type="tel" inputMode="tel"
                onChange={(e) => setRow(i, { phone: e.target.value })} />
            </label>
            <label>{t(locale, 'nominee.share')}
              <input inputMode="numeric" value={r.share_bps / 100 || ''}
                onChange={(e) => setRow(i, { share_bps: Math.round(Number(e.target.value) * 100) })} />
            </label>
          </fieldset>
        ))}
        <p className={total === 10000 ? 'ok' : 'warn'}>{t(locale, 'family.total')}: {total / 100}%</p>
        <div className="row">
          <button type="button" className="ghost" onClick={() => setRows([...rows, { ...empty, share_bps: 0 }])}>
            {t(locale, 'family.add')}
          </button>
          <button type="button" className="primary" disabled={busy || total !== 10000} onClick={() => void save()}>
            {t(locale, 'family.save')}
          </button>
        </div>
      </section>
      {ok && <p className="ok" role="status">{ok}</p>}
      {err && <p className="error" role="alert">{err}</p>}
    </main>
  )
}
