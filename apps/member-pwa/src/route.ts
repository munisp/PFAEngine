// Tiny path router for the member PWA: each view has a real URL so the
// browser/Android back button, refresh and shared links all behave. No
// dependency — history.pushState + popstate. nginx already serves
// index.html for every path (try_files … /index.html).

export const VIEWS = [
  'dashboard', 'grow', 'funds', 'family', 'more',
  'statement', 'alive', 'claims', 'home', 'learn', 'support',
  'kyc', 'forms', 'news', 'bookings', 'performance',
  'project', 'topup', 'transfers', 'advisor', 'proof',
] as const

export type View = typeof VIEWS[number]

/** pathFor maps a view to its URL; the dashboard lives at "/". */
export function pathFor(view: View): string {
  return view === 'dashboard' ? '/' : `/${view}`
}

/** viewFromPath reads the current URL; unknown paths fall back to home. */
export function viewFromPath(pathname: string): View {
  const seg = pathname.replace(/^\/+|\/+$/g, '').split('/')[0]
  return (VIEWS as readonly string[]).includes(seg) ? (seg as View) : 'dashboard'
}
