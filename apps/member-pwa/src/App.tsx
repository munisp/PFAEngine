import { useEffect, useMemo, useRef, useState } from 'react'
import { Api } from './api'
import type { Locale } from './i18n'
import { LOCALES, t } from './i18n'
import InstallPrompt from './install'
import SectionBoundary from './SectionBoundary'
import type { View } from './route'
import { pathFor, viewFromPath } from './route'
import type { Session } from './session'
import { clearSession, loadSession, saveSession } from './session'
import { applyTheme, DEFAULT_THEME, loadTheme } from './theme'
import Alive from './views/Alive'
import Bookings from './views/Bookings'
import Claims from './views/Claims'
import Dashboard from './views/Dashboard'
import Family from './views/Family'
import Forms from './views/Forms'
import Funds from './views/Funds'
import Grow from './views/Grow'
import Home from './views/Home'
import Kyc from './views/Kyc'
import Learn from './views/Learn'
import Login from './views/Login'
import News from './views/News'
import Performance from './views/Performance'
import Advisor from './views/Advisor'
import VerifyReceipt from './views/VerifyReceipt'
import Project from './views/Project'
import Statement from './views/Statement'
import Support from './views/Support'
import TopUp from './views/TopUp'
import Transfers from './views/Transfers'

const LOCALE_KEY = 'pfa.locale'

function initialLocale(): Locale {
  return localStorage.getItem(LOCALE_KEY) === 'pcm' ? 'pcm' : 'en'
}

export default function App() {
  const [session, setSession] = useState<Session | null>(() => loadSession())
  const [locale, setLocale] = useState<Locale>(() => initialLocale())
  const [view, setViewState] = useState<View>(() => viewFromPath(window.location.pathname))
  const stageRef = useRef<HTMLDivElement>(null)
  const firstRender = useRef(true)

  // Every view has a real URL: pushState on navigation, popstate for the
  // browser / Android back button.
  function setView(next: View): void {
    if (next !== view) window.history.pushState({ view: next }, '', pathFor(next))
    setViewState(next)
  }
  useEffect(() => {
    const onPop = () => setViewState(viewFromPath(window.location.pathname))
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [])

  // Default palette paints immediately; the tenant theme overrides on load.
  useEffect(() => {
    applyTheme(DEFAULT_THEME)
    void loadTheme(session?.tenantId ?? 'demo-pfa')
  }, [session?.tenantId])

  useEffect(() => {
    localStorage.setItem(LOCALE_KEY, locale)
  }, [locale])

  const api = useMemo(() => new Api('', session?.tenantId ?? 'demo-pfa', session?.token), [session?.tenantId, session?.token])

  function onSession(next: Session): void {
    saveSession(next)
    setSession(next)
    setNotice('')
    window.history.replaceState({ view: 'dashboard' }, '', '/')
    setViewState('dashboard')
  }

  const [notice, setNotice] = useState('')
  function signOut(message = ''): void {
    clearSession()
    setSession(null)
    setNotice(message)
    // Member data cached by the service worker must not outlive the session
    // on a shared phone.
    if (typeof caches !== 'undefined') {
      void caches.keys().then((keys) => keys.forEach((k) => void caches.delete(k))).catch(() => undefined)
    }
    window.history.replaceState({}, '', '/')
    setViewState('dashboard')
  }
  useEffect(() => {
    const onEnded = () => signOut(t(locale, 'session.ended'))
    window.addEventListener('pfa:session-ended', onEnded)
    return () => window.removeEventListener('pfa:session-ended', onEnded)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [locale])

  const navItems: { id: View; key: string }[] = [
    { id: 'dashboard', key: 'nav.dashboard' },
    { id: 'grow', key: 'nav.grow' },
    { id: 'funds', key: 'nav.funds' },
    { id: 'family', key: 'nav.family' },
    { id: 'more', key: 'nav.more' },
  ]

  // "More" is grouped by what the member is trying to do, each with a
  // one-line description, instead of a flat list of 14 links.
  const moreGroups: { key: string; items: View[] }[] = [
    { key: 'more.group.money', items: ['topup', 'statement', 'project', 'performance', 'transfers', 'advisor', 'proof'] },
    { key: 'more.group.retirement', items: ['claims', 'alive', 'home'] },
    { key: 'more.group.account', items: ['kyc', 'forms', 'bookings', 'support'] },
    { key: 'more.group.learn', items: ['learn', 'news'] },
  ]
  const moreItems = moreGroups.flatMap((g) => g.items)
  const navKey: Record<View, string> = {
    dashboard: 'nav.dashboard', grow: 'nav.grow', funds: 'nav.funds', family: 'nav.family', more: 'nav.more',
    statement: 'nav.statement', alive: 'nav.alive', claims: 'nav.claims', home: 'nav.home', learn: 'nav.learn',
    support: 'nav.support', kyc: 'nav.kyc', forms: 'nav.forms', news: 'nav.news', bookings: 'nav.bookings',
    performance: 'nav.performance', project: 'nav.project', topup: 'nav.topup', transfers: 'nav.transfers',
    advisor: 'nav.advisor', proof: 'nav.proof',
  }

  // Page title per view, and focus moves to the new page heading so
  // screen-reader and keyboard users land on the content (not the nav).
  useEffect(() => {
    document.title = session
      ? `${t(locale, navKey[view])} · ${t(locale, 'app.title')}`
      : t(locale, 'app.title')
    if (firstRender.current) { firstRender.current = false; return }
    const heading = stageRef.current?.querySelector<HTMLElement>('h1, h2')
    if (heading) {
      heading.setAttribute('tabindex', '-1')
      heading.focus({ preventScroll: true })
    }
    window.scrollTo({ top: 0 })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [view, session, locale])

  const navButtons = navItems.map((item) => {
    const active = item.id === view || (item.id === 'more' && moreItems.includes(view))
    return (
      <button
        key={item.id}
        type="button"
        className={active ? 'active' : ''}
        aria-current={active ? 'page' : undefined}
        onClick={() => setView(item.id)}
      >
        {t(locale, item.key)}
      </button>
    )
  })

  return (
    <div className={session ? 'shell signed-in' : 'shell'}>
      <header className="topbar">
        <div className="brand">
          <span className="brand-mark" aria-hidden="true" />
          <h1 className="brand-title">{t(locale, 'app.title')}</h1>
        </div>
        <div className="locale-switch" role="group" aria-label="Language">
          {LOCALES.map((l) => (
            <button
              key={l.id}
              type="button"
              className={l.id === locale ? 'active' : ''}
              aria-pressed={l.id === locale}
              onClick={() => setLocale(l.id)}
            >
              {l.label}
            </button>
          ))}
        </div>
      </header>
      {!session ? (
        <Login locale={locale} onSession={onSession} notice={notice} />
      ) : (
        <>
          <nav className="navbar" aria-label={t(locale, 'nav.primary')}>
            <div className="navbar-items">{navButtons}</div>
          </nav>
          <div className="content">
            <InstallPrompt locale={locale} />
            {/* key remounts the stage per view — the enter animation is the
                page transition; reduced-motion collapses it to instant. */}
            <div className="stage view-enter" key={view} ref={stageRef}>
            <SectionBoundary name={view} title={t(locale, 'state.error.title')} body={t(locale, 'state.error.body')} retry={t(locale, 'state.retry')}>
            {view === 'dashboard' && <Dashboard api={api} session={session} locale={locale} onNavigate={(v) => setView(v as View)} />}
            {view === 'project' && <Project api={api} session={session} locale={locale} />}
            {view === 'topup' && <TopUp api={api} session={session} locale={locale} />}
            {view === 'transfers' && <Transfers api={api} session={session} locale={locale} />}
            {view === 'grow' && <Grow api={api} session={session} locale={locale} onNavigate={(v) => setView(v as View)} />}
            {view === 'funds' && <Funds api={api} session={session} locale={locale} />}
            {view === 'family' && <Family api={api} session={session} locale={locale} />}
            {view === 'statement' && <Statement api={api} session={session} locale={locale} />}
            {view === 'alive' && <Alive api={api} session={session} locale={locale} />}
            {view === 'claims' && <Claims api={api} session={session} locale={locale} />}
            {view === 'home' && <Home api={api} session={session} locale={locale} />}
            {view === 'learn' && <Learn api={api} session={session} locale={locale} />}
            {view === 'support' && <Support api={api} session={session} locale={locale} />}
            {view === 'kyc' && <Kyc api={api} session={session} locale={locale} />}
            {view === 'forms' && <Forms api={api} session={session} locale={locale} />}
            {view === 'news' && <News api={api} session={session} locale={locale} />}
            {view === 'bookings' && <Bookings api={api} session={session} locale={locale} />}
            {view === 'performance' && <Performance api={api} session={session} locale={locale} />}
            {view === 'advisor' && <Advisor session={session} locale={locale} />}
            {view === 'proof' && <VerifyReceipt api={api} session={session} locale={locale} />}
            {view === 'more' && (
              <main className="view">
                <h2 className="page-title">{t(locale, 'nav.more')}</h2>
                {moreGroups.map((g) => (
                  <section key={g.key} className="more-group" aria-labelledby={`grp-${g.key}`}>
                    <h3 id={`grp-${g.key}`} className="group-title">{t(locale, g.key)}</h3>
                    <ul className="link-list">
                      {g.items.map((id) => (
                        <li key={id}>
                          <button type="button" className="link-row" onClick={() => setView(id)}>
                            <span className="link-row-text">
                              <span className="link-row-title">{t(locale, navKey[id])}</span>
                              <span className="link-row-desc">{t(locale, `more.desc.${id}`)}</span>
                            </span>
                            <span className="link-row-chev" aria-hidden="true">›</span>
                          </button>
                        </li>
                      ))}
                    </ul>
                  </section>
                ))}
                <section className="more-group account" aria-labelledby="grp-account">
                  <h3 id="grp-account" className="group-title">{t(locale, 'account.title')}</h3>
                  <div className="account-row">
                    <span className="link-row-text">
                      <span className="link-row-desc">{t(locale, 'account.member_id')}</span>
                      <span className="mono">{session.memberId}</span>
                    </span>
                    <button className="secondary" type="button" onClick={() => signOut()}>
                      {t(locale, 'session.sign_out')}
                    </button>
                  </div>
                </section>
              </main>
            )}
            </SectionBoundary>
            </div>
          </div>
        </>
      )}
    </div>
  )
}
