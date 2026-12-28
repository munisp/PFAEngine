// Session persistence for the member PWA (localStorage-backed).

export interface Session {
  memberId: string;
  name: string;
  phone: string;
  tenantId: string;
  /** Bearer token from identity-svc POST /v1/login (8-hour lifetime). */
  token?: string;
}

const SESSION_KEY = 'pfa.session';

export function loadSession(): Session | null {
  try {
    const raw = localStorage.getItem(SESSION_KEY);
    if (!raw) return null;
    const s = JSON.parse(raw) as Session;
    // Sessions saved before member sign-in existed carry no token: treat
    // them as signed out rather than failing every request.
    return s.token ? s : null;
  } catch {
    return null;
  }
}

export function saveSession(session: Session): void {
  localStorage.setItem(SESSION_KEY, JSON.stringify(session));
}

export function clearSession(): void {
  localStorage.removeItem(SESSION_KEY);
}
