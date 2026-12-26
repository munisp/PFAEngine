// Install UX: capture the browser's beforeinstallprompt, hold it, and ask
// the member at a calm moment with a human explainer. Dismissal is
// remembered for 30 days; installed apps never see the banner.
import { useEffect, useState } from 'react'
import type { Locale } from './i18n'
import { t } from './i18n'
import { haptic } from './ui'

/** Minimal shape of the non-standard BeforeInstallPromptEvent. */
export interface BeforeInstallPromptEvent extends Event {
  prompt: () => Promise<void>;
  userChoice: Promise<{ outcome: 'accepted' | 'dismissed' }>;
}

const DISMISS_KEY = 'pfa.install.dismissed'
const DISMISS_TTL_MS = 30 * 86_400_000 // 30 days

/** isInstalled detects standalone display (installed PWA / iOS homescreen). */
export function isInstalled(): boolean {
  if (typeof window === 'undefined') return false
  const standalone = typeof window.matchMedia === 'function'
    && window.matchMedia('(display-mode: standalone)').matches
  const ios = (navigator as unknown as { standalone?: boolean }).standalone === true
  return standalone || ios
}

/** isDismissed: the member said "not now" within the last 30 days. */
export function isDismissed(now = Date.now()): boolean {
  try {
    const raw = localStorage.getItem(DISMISS_KEY)
    return raw !== null && now - Number(raw) < DISMISS_TTL_MS
  } catch {
    return false
  }
}

export function dismissInstall(): void {
  try {
    localStorage.setItem(DISMISS_KEY, String(Date.now()))
  } catch {
    // storage unavailable — the banner simply reappears next session
  }
}

interface InstallState {
  event: BeforeInstallPromptEvent | null;
  visible: boolean;
}

/** useInstallPrompt owns the deferred-prompt lifecycle. */
export function useInstallPrompt(): InstallState & { accept: () => void; dismiss: () => void } {
  const [state, setState] = useState<InstallState>({ event: null, visible: false })

  useEffect(() => {
    if (isInstalled() || isDismissed()) return
    const onPrompt = (ev: Event) => {
      ev.preventDefault() // hold the mini-infobar; we ask with context
      // Respect a dismissal even if the browser re-fires the event later
      // in the same session.
      if (isDismissed()) return
      setState({ event: ev as BeforeInstallPromptEvent, visible: true })
    }
    const onInstalled = () => setState({ event: null, visible: false })
    window.addEventListener('beforeinstallprompt', onPrompt)
    window.addEventListener('appinstalled', onInstalled)
    return () => {
      window.removeEventListener('beforeinstallprompt', onPrompt)
      window.removeEventListener('appinstalled', onInstalled)
    }
  }, [])

  function accept(): void {
    const ev = state.event
    if (!ev) return
    haptic(15)
    void ev.prompt().then(() => ev.userChoice).then((choice) => {
      if (choice.outcome !== 'accepted') dismissInstall()
      setState({ event: null, visible: false })
    }).catch(() => setState({ event: null, visible: false }))
  }

  function dismiss(): void {
    dismissInstall()
    setState((s) => ({ ...s, visible: false }))
  }

  return { ...state, accept, dismiss }
}

/** InstallPrompt banner — a human explainer, not the browser mini-infobar. */
export default function InstallPrompt({ locale }: { locale: Locale }) {
  const { visible, accept, dismiss } = useInstallPrompt()
  if (!visible) return null
  return (
    <section className="install-banner" role="dialog" aria-label={t(locale, 'install.title')}>
      <h2>{t(locale, 'install.title')}</h2>
      <p className="muted">{t(locale, 'install.body')}</p>
      <div className="row">
        <button type="button" className="ghost" onClick={dismiss}>
          {t(locale, 'install.dismiss')}
        </button>
        <button type="button" className="primary" onClick={accept}>
          {t(locale, 'install.cta')}
        </button>
      </div>
    </section>
  )
}
