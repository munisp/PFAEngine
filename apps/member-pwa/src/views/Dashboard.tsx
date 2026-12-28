import { useCallback, useEffect, useState } from 'react'
import { fundName } from '../fund'
import { formatNaira, formatUsd } from '../api'
import type { Api, BalanceResponse, FcyBalance, RetirementView, StatementPayload } from '../api'
import type { Session } from '../session'
import type { Locale } from '../i18n'
import { t } from '../i18n'
import { ErrorState, OfflineBanner, SkeletonBalance, SkeletonLines, haptic, useOnline } from '../ui'

interface Props {
  api: Api;
  session: Session;
  locale: Locale;
  onNavigate?: (view: string) => void;
}

interface CachedDashboard {
  balance: BalanceResponse;
  statement: StatementPayload | null;
  oneview?: RetirementView | null;
}

const cacheKey = (memberId: string) => `pfa.dashboard.${memberId}`;

function saveCache(memberId: string, data: CachedDashboard): void {
  try {
    localStorage.setItem(cacheKey(memberId), JSON.stringify(data));
  } catch {
    // storage full / unavailable — non-fatal
  }
}

function loadCache(memberId: string): CachedDashboard | null {
  try {
    const raw = localStorage.getItem(cacheKey(memberId));
    return raw ? (JSON.parse(raw) as CachedDashboard) : null;
  } catch {
    return null;
  }
}

// Dashboard: balance card (naira formatting), fund code badge, last
// contribution, offline indicator when the service worker served the
// last-known balance from CacheStorage.
export default function Dashboard({ api, session, locale, onNavigate }: Props) {
  const [balance, setBalance] = useState<BalanceResponse | null>(null)
  const [statement, setStatement] = useState<StatementPayload | null>(null)
  const [oneview, setOneview] = useState<RetirementView | null>(null)
  const [fcy, setFcy] = useState<FcyBalance | null>(null)
  const [fromCache, setFromCache] = useState(false)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(true)

  const refresh = useCallback(async () => {
    setLoading(true)
    setError('')
    try {
      const bal = await api.balance(session.memberId)
      setBalance(bal.data)
      let stmt: StatementPayload | null = null
      let cached = bal.fromCache
      try {
        const s = await api.statement(session.memberId)
        stmt = s.data
        cached = cached || s.fromCache
      } catch {
        stmt = null
      }
      setStatement(stmt)
      // One retirement view ("All My Pension Money") — best-effort: hide
      // the card silently when the service has no data for this member.
      let ov: RetirementView | null = null
      try {
        ov = (await api.retirementView(session.memberId)).data
      } catch {
        ov = null
      }
      setOneview(ov)
      // FCY detail (source account type + NFIU threshold) only matters for
      // diaspora members with a dollar account — never convert to naira.
      if (ov?.fcy) {
        try {
          setFcy((await api.fcyBalance(session.memberId)).data)
        } catch {
          setFcy(null)
        }
      } else {
        setFcy(null)
      }
      setFromCache(cached)
      saveCache(session.memberId, { balance: bal.data, statement: stmt, oneview: ov })
    } catch {
      // Fully offline with no SW copy: fall back to the localStorage snapshot.
      const snap = loadCache(session.memberId)
      if (snap) {
        setBalance(snap.balance)
        setStatement(snap.statement)
        setOneview(snap.oneview ?? null)
        setFromCache(true)
      } else {
        setError(t(locale, 'error.load'))
      }
    } finally {
      setLoading(false)
    }
  }, [api, session.memberId, locale])

  useEffect(() => {
    void refresh()
  }, [refresh])

  const lastContribution = (statement?.transactions ?? [])
    .filter((txn) => txn.amount_kobo > 0)
    .at(-1)
  // Only show a fund when the statement names one — never a made-up default.
  const fundCode = statement?.holdings?.[0]?.fund_id
  const online = useOnline()

  return (
    <main className="view" aria-busy={loading && !balance}>
      {(fromCache || !online) && (
        <OfflineBanner locale={locale}>{t(locale, 'balance.offline')}</OfflineBanner>
      )}
      {error && (
        <ErrorState locale={locale} body={error} onRetry={() => void refresh()} />
      )}
      {!(error && !balance) && (
      <div className="card balance-card">
        {loading && !balance ? (
          <SkeletonBalance />
        ) : (
          <>
            {fundCode && <span className="badge">{fundName(fundCode)}</span>}
            <span className="label">{t(locale, 'balance')}</span>
            <span className="amount" aria-live="polite">
              {balance ? formatNaira(balance.balance_kobo) : '—'}
            </span>
            <span className="sub">
              {t(locale, 'dashboard.welcome')}{session.name ? `, ${session.name}` : ` · ${session.memberId}`}
            </span>
            <button
              className="ghost"
              type="button"
              onClick={() => { haptic(); void refresh() }}
              disabled={loading}
            >
              {loading ? t(locale, 'common.loading') : t(locale, 'balance.refresh')}
            </button>
          </>
        )}
      </div>
      )}
      {oneview && (
        <div className="card">
          <h2>{t(locale, 'oneview.title')}</h2>
          <div className="oneview-row">
            <span>{oneview.rsa.fund_name || t(locale, 'oneview.rsa')}</span>
            <strong>{formatNaira(oneview.rsa.balance_kobo)}</strong>
          </div>
          {oneview.fcy && (
            <div className="oneview-row">
              <span>{t(locale, 'oneview.fcy')}</span>
              <strong>{formatUsd(oneview.fcy.balance_cents)}</strong>
            </div>
          )}
          {(oneview.legacy ?? []).map((l) => (
            <div className="oneview-row" key={l.scheme}>
              <span>{l.scheme}{l.note ? ` · ${l.note}` : ''}</span>
              <strong>{formatNaira(l.entitlement_kobo)}</strong>
            </div>
          ))}
          {oneview.nsitf_credit_kobo > 0 && (
            <div className="oneview-row">
              <span>{t(locale, 'oneview.nsitf')}</span>
              <strong>{formatNaira(oneview.nsitf_credit_kobo)}</strong>
            </div>
          )}
          <div className="oneview-row total">
            <span>{t(locale, 'oneview.total')}</span>
            <strong>{formatNaira(oneview.total_kobo)}</strong>
          </div>
          {oneview.total_note && <p className="muted">{oneview.total_note}</p>}
          {oneview.fcy && <p className="muted">{t(locale, 'oneview.fcy_note')}</p>}
        </div>
      )}
      {fcy && (
        <div className="card balance-card">
          <span className="badge">USD · {fcy.account.source_type}</span>
          <span className="label">{t(locale, 'fcy.title')}</span>
          <span className="amount">{formatUsd(fcy.account.total_cents)}</span>
          <span className="sub">
            {t(locale, 'fcy.retirement')}: {formatUsd(fcy.account.retirement_cents)} · {t(locale, 'fcy.contingent')}: {formatUsd(fcy.account.contingent_cents)}
          </span>
          <p className="muted">{`${t(locale, 'fcy.nfiu_note')} ${formatUsd(fcy.account.nfiu_threshold_cents)}.`}</p>
        </div>
      )}
      {onNavigate && (
        <div className="card">
          <h2>{t(locale, 'quick.title')}</h2>
          <div className="chip-row">
            <button type="button" className="chip" onClick={() => onNavigate('topup')}>
              {t(locale, 'quick.topup')}
            </button>
            <button type="button" className="chip" onClick={() => onNavigate('project')}>
              {t(locale, 'quick.project')}
            </button>
            <button type="button" className="chip" onClick={() => onNavigate('transfers')}>
              {t(locale, 'quick.transfers')}
            </button>
          </div>
        </div>
      )}
      <div className="card">
        <h2>{t(locale, 'last_contribution')}</h2>
        {loading && !statement ? (
          <SkeletonLines lines={2} />
        ) : lastContribution ? (
          <>
            <p className="amount-line">{formatNaira(lastContribution.amount_kobo)}</p>
            <p className="muted">{lastContribution.date} · {lastContribution.description}</p>
          </>
        ) : (
          <p className="muted">{t(locale, 'last_contribution.none')}</p>
        )}
      </div>
    </main>
  )
}
