import { useState } from 'react'
import { formatNaira } from '../api'
import type { Api, InstantContributionResult, InstantRail } from '../api'
import type { Session } from '../session'
import type { Locale } from '../i18n'
import { t } from '../i18n'
import { Celebrate, haptic } from '../ui'

interface Props { api: Api; session: Session; locale: Locale }

const AMOUNT_CHIPS = [1000, 5000, 10000, 50000] // naira quick chips
const EFCC_THRESHOLD_KOBO = 500_000_000 // ₦5,000,000

// TopUp: instant PPP (personal pension plan / voluntary) top-up via
// Paystack card, OPay USSD or NIP bank transfer. Quick chips keep it
// tappable; result states show the rail-specific instruction.
export default function TopUp({ api, session, locale }: Props) {
  const [amount, setAmount] = useState<number | ''>(5000)
  const [rail, setRail] = useState<InstantRail>('paystack')
  const [result, setResult] = useState<InstantContributionResult | null>(null)
  const [err, setErr] = useState('')
  const [busy, setBusy] = useState(false)

  const amountKobo = Math.round(Number(amount || 0) * 100)
  const valid = amountKobo >= 100_00 // at least ₦100
  const efcc = amountKobo >= EFCC_THRESHOLD_KOBO

  async function submit(): Promise<void> {
    setBusy(true); setErr(''); setResult(null)
    try {
      const r = await api.instantContribution({
        member_id: session.memberId,
        amount_kobo: amountKobo,
        rail,
      })
      haptic([10, 40, 10]) // contribution received — celebrate quietly
      setResult(r.data)
    } catch {
      setErr(t(locale, 'state.error.body'))
    } finally { setBusy(false) }
  }

  return (
    <main className="view">
      <h2 className="page-title">{t(locale, 'topup.title')}</h2>

      {!result && (
        <section className="card">
          <h3>{t(locale, 'topup.amount')}</h3>
          <div className="chip-row" role="group" aria-label={t(locale, 'topup.amount')}>
            {AMOUNT_CHIPS.map((a) => (
              <button
                key={a}
                type="button"
                className={a === amount ? 'chip active' : 'chip'}
                onClick={() => { haptic(); setAmount(a) }}
              >
                ₦{(a / 1000).toLocaleString('en-NG')}k
              </button>
            ))}
          </div>
          <label>
            {t(locale, 'topup.custom')}
            <input
              inputMode="numeric"
              value={amount}
              onChange={(e) => setAmount(e.target.value === '' ? '' : Number(e.target.value))}
            />
          </label>

          <h3>{t(locale, 'topup.rail')}</h3>
          <div className="rail-list" role="radiogroup" aria-label={t(locale, 'topup.rail')}>
            {(['paystack', 'opay', 'nip'] as InstantRail[]).map((r) => (
              <button
                key={r}
                type="button"
                role="radio"
                aria-checked={rail === r}
                className={rail === r ? 'rail active' : 'rail'}
                onClick={() => { haptic(); setRail(r) }}
              >
                <strong>{t(locale, `topup.rail.${r}`)}</strong>
                <span className="muted">{t(locale, `topup.rail.${r}.hint`)}</span>
              </button>
            ))}
          </div>

          {efcc && <p className="banner">{t(locale, 'topup.efcc_note')}</p>}

          <button type="button" className="primary" disabled={busy || !valid} onClick={() => void submit()}>
            {busy ? t(locale, 'common.loading') : `${t(locale, 'topup.cta')} ${valid ? formatNaira(amountKobo) : ''}`}
          </button>
          {err && <p className="banner">{err}</p>}
        </section>
      )}

      {result && (
        <section className="card" aria-live="polite">
          <Celebrate>
            <span className="celebrate-badge">✓ {t(locale, 'topup.success')}</span>
          </Celebrate>
          <p className="muted">{t(locale, 'topup.success_body')}</p>
          <span className="badge">{result.status}</span>
          <h3>{t(locale, `topup.rail.${result.rail}`)}</h3>
          <p className="amount-line"><strong>{formatNaira(amountKobo)}</strong></p>
          {result.authorization_url && (
            <>
              <p>{t(locale, 'topup.paystack.instruction')}</p>
              <a className="code-text" href={result.authorization_url}>{result.authorization_url}</a>
            </>
          )}
          {result.ussd_code && (
            <>
              <p>{t(locale, 'topup.opay.instruction')}</p>
              <p className="code-text">{result.ussd_code}</p>
            </>
          )}
          {result.nip_instruction && (
            <>
              <p>{t(locale, 'topup.nip.instruction')}</p>
              {typeof result.nip_instruction === 'string' ? (
                <p className="code-text">{result.nip_instruction}</p>
              ) : (
                <div className="code-text">
                  <p>{result.nip_instruction.account_name} — {result.nip_instruction.account_number}</p>
                  <p>{result.nip_instruction.bank_name}</p>
                  {result.nip_instruction.session_id && <p>{t(locale, 'topup.reference')}: {result.nip_instruction.session_id}</p>}
                </div>
              )}
            </>
          )}
          <p className="muted">{t(locale, 'topup.reference')}: {result.reference}</p>
          {(result.efcc_reportable || efcc) && <p className="banner">{t(locale, 'topup.efcc_note')}</p>}
          <button type="button" className="ghost" onClick={() => setResult(null)}>
            {t(locale, 'topup.again')}
          </button>
        </section>
      )}
    </main>
  )
}
