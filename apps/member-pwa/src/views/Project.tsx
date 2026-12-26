import { useEffect, useMemo, useState } from 'react'
import { formatNaira } from '../api'
import type { Api, RetirementProjection } from '../api'
import type { Session } from '../session'
import type { Locale } from '../i18n'
import { t } from '../i18n'
import { Skeleton } from '../ui'

interface Props { api: Api; session: Session; locale: Locale }

// Presets keep the flow tappable on low-end phones: quick chips plus a
// slider, no typing required unless the member wants a custom amount.
const CONTRIB_PRESETS = [5000, 10000, 25000, 50000, 100000, 250000]
const YEAR_PRESETS = [5, 10, 15, 20, 25, 30]
const MIN_CONTRIB = 5000
const MAX_CONTRIB = 500000

// Project: "Wetin my pension go be?" — interactive retirement projection.
// Sliders/chips → sustainable monthly pension card + a hand-rolled SVG bar
// chart (no chart library: the PWA must stay light for low-bandwidth use).
export default function Project({ api, session, locale }: Props) {
  const [monthly, setMonthly] = useState(25000)
  const [years, setYears] = useState(20)
  const [result, setResult] = useState<RetirementProjection | null>(null)
  const [err, setErr] = useState('')
  const [busy, setBusy] = useState(false)

  // Debounce the projection call so slider drags don't hammer the service
  // on slow networks.
  useEffect(() => {
    setBusy(true)
    setErr('')
    const timer = setTimeout(() => {
      api.retirementProjection(session.memberId, monthly * 100, years)
        .then((r) => setResult(r.data))
        .catch(() => setErr(t(locale, 'error.load')))
        .finally(() => setBusy(false))
    }, 350)
    return () => clearTimeout(timer)
  }, [api, session.memberId, monthly, years, locale])

  return (
    <main className="view">
      <h2 className="page-title">{t(locale, 'project.title')}</h2>

      <section className="card">
        <h3>{t(locale, 'project.monthly')}</h3>
        <p className="amount-line"><strong>{formatNaira(monthly * 100)}</strong> {t(locale, 'project.per_month')}</p>
        <div className="chip-row" role="group" aria-label={t(locale, 'project.monthly')}>
          {CONTRIB_PRESETS.map((p) => (
            <button
              key={p}
              type="button"
              className={p === monthly ? 'chip active' : 'chip'}
              onClick={() => setMonthly(p)}
            >
              ₦{(p / 1000).toLocaleString('en-NG')}k
            </button>
          ))}
        </div>
        <label>
          {t(locale, 'project.slide')}
          <input
            type="range"
            min={MIN_CONTRIB}
            max={MAX_CONTRIB}
            step={1000}
            value={monthly}
            onChange={(e) => setMonthly(Number(e.target.value))}
          />
        </label>

        <h3>{t(locale, 'project.years')}</h3>
        <div className="chip-row" role="group" aria-label={t(locale, 'project.years')}>
          {YEAR_PRESETS.map((y) => (
            <button
              key={y}
              type="button"
              className={y === years ? 'chip active' : 'chip'}
              onClick={() => setYears(y)}
            >
              {y}
            </button>
          ))}
        </div>
      </section>

      {err && <p className="banner" role="alert">{err}</p>}
      {busy && !result && (
        <section className="card balance-card" aria-busy="true" aria-label={t(locale, 'common.loading')}>
          <Skeleton className="skel-line short" />
          <Skeleton className="skel-amount" />
        </section>
      )}

      {result && !busy && (
        <section className="card balance-card" aria-live="polite">
          <span className="label">{t(locale, 'project.result_label')}</span>
          <span className="amount">{formatNaira(result.sustainable_monthly_kobo)}</span>
          <span className="sub">
            {t(locale, 'project.depletion')}: {result.depletion_age}
          </span>
          <ProjectionChart result={result} locale={locale} />
          <p className="muted">
            {t(locale, 'project.assumptions')}: {(result.assumptions.inflation_bps / 100).toLocaleString('en-NG')}% {t(locale, 'project.inflation')},{' '}
            {(result.assumptions.real_return_bps / 100).toLocaleString('en-NG')}% {t(locale, 'project.real_return')} ·{' '}
            {t(locale, 'project.disclaimer')}
          </p>
        </section>
      )}
    </main>
  )
}

// ProjectionChart renders the year-by-year balance glide path as accessible
// inline SVG bars with a <table> fallback for screen readers.
function ProjectionChart({ result, locale }: { result: RetirementProjection; locale: Locale }) {
  const rows = useMemo(
    () => (result.projection ?? []).filter((p) => p.balance_kobo >= 0),
    [result],
  )
  if (rows.length === 0) return null
  const max = Math.max(...rows.map((r) => r.balance_kobo), 1)
  const W = 280
  const H = 120
  const barW = W / rows.length

  return (
    <figure className="chart">
      <svg
        viewBox={`0 0 ${W} ${H}`}
        role="img"
        aria-label={t(locale, 'project.chart_label')}
        width="100%"
        height="auto"
      >
        <title>{t(locale, 'project.chart_label')}</title>
        {rows.map((r, i) => {
          const h = Math.max(2, Math.round((r.balance_kobo / max) * (H - 16)))
          return (
            <rect
              key={r.year}
              x={i * barW + 1}
              y={H - h}
              width={Math.max(1, barW - 2)}
              height={h}
              rx={2}
              fill="var(--accent)"
              opacity={0.35 + 0.65 * (i / Math.max(1, rows.length - 1))}
            >
              <title>{`${t(locale, 'project.age')} ${r.age} (${r.year}): ${formatNaira(r.balance_kobo)} · ${t(locale, 'project.draw')} ${formatNaira(r.annual_draw_kobo)}/${t(locale, 'project.year_word')}`}</title>
            </rect>
          )
        })}
      </svg>
      <figcaption className="muted">
        {t(locale, 'project.age')} {rows[0].age} → {rows[rows.length - 1].age}
      </figcaption>
      <details>
        <summary className="muted">{t(locale, 'project.table_toggle')}</summary>
        <table className="chart-table">
          <thead>
            <tr>
              <th>{t(locale, 'project.age')}</th>
              <th>{t(locale, 'project.table_balance')}</th>
              <th>{t(locale, 'project.table_draw')}</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={r.year}>
                <td>{r.age}</td>
                <td>{formatNaira(r.balance_kobo)}</td>
                <td>{formatNaira(r.annual_draw_kobo)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </details>
    </figure>
  )
}
