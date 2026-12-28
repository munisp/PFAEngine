import { useState } from 'react'
import { Api, ApiError } from '../api'
import type { Session } from '../session'
import type { Locale } from '../i18n'
import { t } from '../i18n'

interface Props {
  locale: Locale;
  onSession: (session: Session) => void;
  /** Shown above the form, e.g. "your session has ended". */
  notice?: string;
}

// Member sign-in: RSA PIN + password through identity-svc (POST /v1/login),
// then a balance read with the issued token confirms the RSA exists under
// this administrator. Every later API call carries the token (strict auth).
//
// Opening a new RSA is not self-service in this deployment: onboarding
// (POST /api/v1/members) needs a signed-in staff member, so the screen says
// how to open one instead of offering a form that would be refused.
export default function Login({ locale, onSession, notice }: Props) {
  const [mode, setMode] = useState<'login' | 'new'>('login')
  const [tenantId, setTenantId] = useState('demo-pfa')
  const [editTenant, setEditTenant] = useState(false)
  const [pin, setPin] = useState('')
  const [password, setPassword] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  async function signIn(ev: React.FormEvent) {
    ev.preventDefault()
    setBusy(true)
    setError('')
    const tenant = tenantId.trim()
    const rsaPin = pin.trim().toUpperCase()
    try {
      const anon = new Api('', tenant)
      const token = await anon.signIn(rsaPin, password)
      const api = new Api('', tenant, token)
      const { data } = await api.balance(rsaPin)
      setPassword('')
      onSession({ memberId: data.member_id, name: '', phone: '', tenantId: tenant, token })
    } catch (e) {
      const status = e instanceof ApiError ? e.status : 0
      setError(t(locale, status === 401 || status === 403 ? 'login.failed' : status === 404 ? 'login.no_rsa' : 'error.load'))
    } finally {
      setBusy(false)
    }
  }

  const tenantField = editTenant || !tenantId.trim() ? (
    <label>
      {t(locale, 'login.tenant')}
      <input value={tenantId} onChange={(e) => setTenantId(e.target.value)} required
        autoComplete="organization" aria-describedby="tenant-help" />
      <span className="field-help" id="tenant-help">{t(locale, 'login.tenant_help')}</span>
    </label>
  ) : (
    <p className="tenant-line">
      <span>{t(locale, 'login.tenant_short')}: <strong>{tenantId}</strong></span>
      <button type="button" className="ghost" onClick={() => setEditTenant(true)}>
        {t(locale, 'login.tenant_change')}
      </button>
    </p>
  )

  return (
    <div className="card view-enter">
      <h2 className="page-title">{mode === 'login' ? t(locale, 'login.title') : t(locale, 'onboard.title')}</h2>
      {mode === 'login' && <p className="muted">{t(locale, 'app.tagline')}</p>}
      {notice && !error && <div className="banner" role="status">{notice}</div>}
      {error && <div className="banner" role="alert" aria-live="assertive">{error}</div>}
      {mode === 'login' ? (
        <form onSubmit={signIn}>
          {tenantField}
          <label>
            {t(locale, 'login.rsa_pin')}
            <input value={pin} onChange={(e) => setPin(e.target.value)} autoComplete="username"
              autoCapitalize="characters" spellCheck={false} required />
          </label>
          <label>
            {t(locale, 'login.password')}
            <input value={password} onChange={(e) => setPassword(e.target.value)} type="password"
              autoComplete="current-password" required />
          </label>
          <button className="primary" type="submit" disabled={busy || !pin.trim() || !password}>
            {busy ? t(locale, 'common.loading') : t(locale, 'login.submit')}
          </button>
          <button className="ghost" type="button" onClick={() => setMode('new')}>
            {t(locale, 'login.onboard_cta')}
          </button>
        </form>
      ) : (
        <>
          <p>{t(locale, 'onboard.how')}</p>
          <ul className="plain-list">
            <li>{t(locale, 'onboard.how_employer')}</li>
            <li>{t(locale, 'onboard.how_branch')}</li>
          </ul>
          <p className="muted">{t(locale, 'onboard.how_after')}</p>
          <button className="ghost" type="button" onClick={() => setMode('login')}>
            {t(locale, 'onboard.login_cta')}
          </button>
        </>
      )}
    </div>
  )
}
