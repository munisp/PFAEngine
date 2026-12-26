// Shared UX primitives for the member PWA: skeleton loaders, designed
// empty/error/offline states, haptics and motion helpers. Every view leans
// on these so loading and failure always look intentional, never raw.
import { useEffect, useState, type ReactNode } from 'react'
import type { Locale } from './i18n'
import { t } from './i18n'

/** haptic fires a short vibration where the platform supports it (Android
    Chrome). It is a no-op everywhere else — never throws. */
export function haptic(pattern: number | number[] = 10): void {
  try {
    if (typeof navigator !== 'undefined' && 'vibrate' in navigator) {
      navigator.vibrate(pattern)
    }
  } catch {
    // vibration not permitted — fine
  }
}

/** prefersReducedMotion reads the OS accessibility setting once. */
export function prefersReducedMotion(): boolean {
  return typeof window !== 'undefined'
    && typeof window.matchMedia === 'function'
    && window.matchMedia('(prefers-reduced-motion: reduce)').matches
}

/** useReducedMotion tracks the OS setting live (test seam: jsdom can stub
    matchMedia before render). */
export function useReducedMotion(): boolean {
  const [reduced, setReduced] = useState(prefersReducedMotion)
  useEffect(() => {
    if (typeof window.matchMedia !== 'function') return
    const mq = window.matchMedia('(prefers-reduced-motion: reduce)')
    const onChange = () => setReduced(mq.matches)
    onChange()
    mq.addEventListener?.('change', onChange)
    return () => mq.removeEventListener?.('change', onChange)
  }, [])
  return reduced
}

/** useOnline tracks connectivity so views can swap live fetches for cached
    data and show the offline banner proactively. */
export function useOnline(): boolean {
  const [online, setOnline] = useState(
    () => typeof navigator === 'undefined' || navigator.onLine !== false,
  )
  useEffect(() => {
    const on = () => setOnline(true)
    const off = () => setOnline(false)
    window.addEventListener('online', on)
    window.addEventListener('offline', off)
    return () => {
      window.removeEventListener('online', on)
      window.removeEventListener('offline', off)
    }
  }, [])
  return online
}

/** Skeleton renders a shimmering placeholder block. Always aria-hidden —
    the parent marks its region aria-busy instead. */
export function Skeleton({ className = '', width, height }: {
  className?: string;
  width?: string | number;
  height?: string | number;
}) {
  return (
    <span
      aria-hidden="true"
      className={`skel ${className}`}
      style={{ width, height }}
    />
  )
}

/** SkeletonBalance is the hero placeholder while the balance loads. */
export function SkeletonBalance() {
  return (
    <>
      <Skeleton className="skel-badge" />
      <Skeleton className="skel-line short" />
      <Skeleton className="skel-amount" />
      <Skeleton className="skel-line short" />
    </>
  )
}

/** SkeletonLines — generic paragraph placeholder. */
export function SkeletonLines({ lines = 3 }: { lines?: number }) {
  return (
    <>
      {Array.from({ length: lines }, (_, i) => (
        <Skeleton key={i} className={`skel-line${i === lines - 1 ? ' short' : ''}`} />
      ))}
    </>
  )
}

interface StateProps {
  locale: Locale;
  icon?: string;
  title: string;
  body?: string;
  actionLabel?: string;
  onAction?: () => void;
}

/** EmptyState: a friendly "nothing here yet" with an optional next step. */
export function EmptyState({ locale, icon = '○', title, body, actionLabel, onAction }: StateProps) {
  return (
    <div className="state" role="status">
      <span className="state-icon" aria-hidden="true">{icon}</span>
      <p className="state-title">{title}</p>
      {body && <p className="state-body">{body}</p>}
      {actionLabel && onAction && (
        <button type="button" className="secondary" onClick={() => { haptic(); onAction() }}>
          {actionLabel}
        </button>
      )}
    </div>
  )
}

/** ErrorState: human copy, never a raw exception, always a way forward. */
export function ErrorState({ locale, body, onRetry }: {
  locale: Locale;
  body?: string;
  onRetry?: () => void;
}) {
  return (
    <div className="state" role="alert">
      <span className="state-icon" aria-hidden="true">!</span>
      <p className="state-title">{t(locale, 'state.error.title')}</p>
      <p className="state-body">{body ?? t(locale, 'state.error.body')}</p>
      {onRetry && (
        <button type="button" className="secondary" onClick={() => { haptic(); onRetry() }}>
          {t(locale, 'state.retry')}
        </button>
      )}
    </div>
  )
}

/** OfflineBanner: calm notice that cached data is being shown. */
export function OfflineBanner({ locale, children }: { locale: Locale; children?: ReactNode }) {
  return (
    <div className="offline-banner" role="status">
      <span aria-hidden="true">⌁</span>
      <span>{children ?? t(locale, 'state.offline')}</span>
    </div>
  )
}

/** Celebrate: spring-pop wrapper for success moments (contribution
    received, claim complete). Pure CSS; reduced-motion collapses it. */
export function Celebrate({ children }: { children: ReactNode }) {
  return <div className="celebrate">{children}</div>
}
